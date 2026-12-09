package l1sync

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
)

// WithSafePublications verifies the selected Accepted storage and publication
// chain under one common Ethereum Safe block. replay may stage the result in
// isolation. The returned hash authorizes a point-in-time report only, and
// only after the original block is reconfirmed in the common Safe prefix.
func WithSafePublications(ctx context.Context, image *genesis.Image, routeFile, references string, through uint64, id common.Hash, replay func([]BatchPublication) error) (common.Hash, error) {
	if through == 0 || id == (common.Hash{}) {
		return common.Hash{}, errors.New("specific Safe Accepted height and ID required")
	}
	r, err := readRoute(routeFile, image)
	if err != nil {
		return common.Hash{}, err
	}
	primary, independent, err := l1source.ReadReferences(references)
	if err != nil {
		return common.Hash{}, err
	}
	authority := image.SourceAuthority()
	_, finalized, err := referenceFinality(ctx, authority, primary, independent)
	if err != nil {
		return common.Hash{}, err
	}
	left, err := openExecution(ctx, primary)
	if err != nil {
		return common.Hash{}, err
	}
	defer left.Close()
	right, err := openExecution(ctx, independent)
	if err != nil {
		return common.Hash{}, err
	}
	defer right.Close()
	a, b := settlementReference{primary, left}, settlementReference{independent, right}
	header, err := commonSafeHead(ctx, authority, finalized, a, b)
	if err != nil {
		return common.Hash{}, err
	}
	at := point(header)
	if at.Number < r.FromBlock {
		return common.Hash{}, errors.New("common Safe execution predates settlement deployment")
	}
	// The independent reference also serves the historical receipt and state
	// openings, as in finalized publication collection.
	proxy, implementation, err := r.proofs(ctx, right, at.Hash, checkpoint.AcceptedProofSlots(through))
	if err != nil {
		return common.Hash{}, err
	}
	target, acceptedID, err := checkpoint.VerifyAcceptedAt(header.Root, r.AcceptedRoute, through, proxy, implementation)
	if err != nil {
		return common.Hash{}, err
	}
	if acceptedID != id {
		return common.Hash{}, errors.New("common Safe view authenticates a different AcceptedID")
	}
	contract, err := settlementABI()
	if err != nil {
		return common.Hash{}, err
	}
	event := contract.Events["RangeAccepted"]
	ranges, err := collectPublicationRanges(ctx, right, event, r, at.Number, through)
	if err != nil {
		return common.Hash{}, err
	}
	carriers, err := verifyPublicationChain(ctx, r, at, ranges,
		func(ctx context.Context, number uint64) (*types.Header, error) { return atNumber(ctx, right, number) },
		func(ctx context.Context, h *types.Header, logs []types.Log, carriers map[l1Event]publicationCarrier) error {
			opened, err := readExecutionBlock(ctx, right, h)
			if err != nil {
				return err
			}
			proxy, implementation, err := r.proofs(ctx, right, h.Hash(), checkpoint.AcceptedProofSlots(0))
			if err != nil {
				return err
			}
			return verifyPublicationBlock(r, h, opened, proxy, implementation, logs, carriers)
		},
	)
	if err != nil {
		return common.Hash{}, err
	}
	batches, err := verifyPublicationRanges(image, event, r, ranges, carriers, target, id)
	if err != nil {
		return common.Hash{}, err
	}
	if err := replay(batches); err != nil {
		return common.Hash{}, err
	}
	if err := confirmSafeView(ctx, authority, finalized, a, b, at); err != nil {
		return common.Hash{}, err
	}
	return at.Hash, nil
}
