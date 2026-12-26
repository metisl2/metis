package l1sync

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/l1source"
)

// WithSafePublications verifies the selected Accepted storage and publication
// chain under one common Ethereum Safe block. replay may stage the result in
// isolation. The returned hash authorizes a point-in-time report only, and
// only after the original block is reconfirmed in the common Safe prefix.
func WithSafePublications(ctx context.Context, image *genesis.Image, routeFile, references string, through uint64, id common.Hash, replay func([]publication.Settlement) error) (common.Hash, error) {
	if through == 0 || id == (common.Hash{}) {
		return common.Hash{}, errors.New("specific Safe Accepted height and ID required")
	}
	r, err := publication.ReadRoute(routeFile, image)
	if err != nil {
		return common.Hash{}, err
	}
	primary, independent, err := l1source.ReadReferences(references)
	if err != nil {
		return common.Hash{}, err
	}
	authority := image.SourceAuthority()
	_, finalized, err := publication.ReferenceFinality(ctx, authority, primary, independent)
	if err != nil {
		return common.Hash{}, err
	}
	left, err := primary.OpenExecution(ctx)
	if err != nil {
		return common.Hash{}, err
	}
	defer left.Close()
	right, err := independent.OpenExecution(ctx)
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
	settlements, err := publication.VerifySafe(ctx, image, r, right, header, through, id)
	if err != nil {
		return common.Hash{}, err
	}
	if err := replay(settlements); err != nil {
		return common.Hash{}, err
	}
	if err := confirmSafeView(ctx, authority, finalized, a, b, at); err != nil {
		return common.Hash{}, err
	}
	return at.Hash, nil
}
