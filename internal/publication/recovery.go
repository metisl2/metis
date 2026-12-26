package publication

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source/checkpoint"
)

// Evidence is the complete, untrusted input for re-opening a finalized
// publication prefix. A later endpoint can authenticate earlier settlements.
// Neither an approval nor a previously computed validation result is durable.
type Evidence struct {
	Route   settlementview.Identity
	Index   Index
	Headers map[uint64]*types.Header
	Blocks  map[uint64]publicationBlock
}

// Keep the checked fields separate from all caller-owned slices. In particular
// editing a Manifest after checking its Blob roots cannot preserve finality.
type verifiedRange struct {
	id       common.Hash
	accepted checkpoint.VerifiedAccepted
	batches  []Batch
	evidence *Evidence
	policy   historyPolicy
}

func (s *Settlement) retain(evidence *Evidence, policy historyPolicy) {
	batches := slices.Clone(s.Batches)
	for i, b := range batches {
		batches[i].BlobVersionedHashes = slices.Clone(b.BlobVersionedHashes)
		batches[i].BeaconBlobs = slices.Clone(b.BeaconBlobs)
		for j, locations := range b.BeaconBlobs {
			batches[i].BeaconBlobs[j] = slices.Clone(locations)
		}
	}
	s.finalized = &verifiedRange{id: s.AcceptedID, accepted: s.Accepted, batches: batches, evidence: evidence, policy: policy}
}

// Finalized reports whether the complete finalized publication check succeeded
// for these exact endpoints and ordered Batch inputs.
func (s Settlement) Finalized() bool {
	v := s.finalized
	return v != nil && s.AcceptedID == v.id && s.Accepted == v.accepted && slices.EqualFunc(s.Batches, v.batches, func(a, b Batch) bool {
		return a.BatchID == b.BatchID && a.Manifest == b.Manifest && slices.Equal(a.BlobVersionedHashes, b.BlobVersionedHashes) && slices.EqualFunc(a.BeaconBlobs, b.BeaconBlobs, slices.Equal[[]BeaconBlobLocation])
	})
}

// NativeOnly distinguishes explicitly approved older programs from unknown
// ones. Neither authorizes replay without a complete native witness.
func (s Settlement) NativeOnly() bool {
	return s.finalized != nil && s.finalized.policy == requireNative && s.Finalized()
}

// KnownHistoryPrograms checks the policies of the entire verified prefix
// used by an archive audit. Only Recovery can authorize omitting a witness.
func KnownHistoryPrograms(prefix []Settlement) bool {
	for _, s := range prefix {
		if !s.Finalized() || s.finalized.policy != requireNative && s.finalized.policy != recoverFromDA {
			return false
		}
	}
	return len(prefix) != 0
}

// FinalizedEvidence authenticates the offline signature and Reveal obligations
// even for programs that require a native History at every UPDATE.
func (s Settlement) FinalizedEvidence() (*Evidence, error) {
	if s.finalized == nil {
		return nil, nil
	}
	if !s.Finalized() || s.finalized.evidence == nil {
		return nil, errors.New("settlement differs from the finalized publication")
	}
	return s.finalized.evidence, nil
}

// Recovery returns the subset of finality evidence authorized to replace
// native History. Safe publications and unapproved programs always require it.
func (s Settlement) Recovery() (*Evidence, error) {
	e, err := s.FinalizedEvidence()
	if err != nil || e == nil || s.finalized.policy != recoverFromDA {
		return nil, err
	}
	return e, nil
}

// Verify reopens the finalized prefix and selects each historical program
// by its own RangeAccepted event. Check Recovery separately for History use.
func (e *Evidence) Verify(ctx context.Context, image *genesis.Image) (map[common.Hash]Settlement, error) {
	if e == nil {
		return nil, errors.New("missing finalized recovery evidence")
	}
	r, err := approveRoute(e.Route, image)
	if err != nil {
		return nil, err
	}
	settlements, err := e.verify(ctx, image, r, "")
	if err != nil {
		return nil, err
	}
	verified := make(map[common.Hash]Settlement, len(settlements))
	for _, s := range settlements {
		verified[s.AcceptedID] = s
	}
	return verified, nil
}

// TargetScope controls which finalized endpoint must be proved.
type TargetScope uint8

const (
	ExactEndpoint TargetScope = iota
	FinalizedPrefix
)

// VerifyFinalized authenticates the publication chain through the specified
// Accepted endpoint. Offline replay requires an exact end. A recovery archive
// may prove the same prefix under a later authenticated settlement.
func VerifyFinalized(ctx context.Context, image *genesis.Image, routeFile, dir string, through uint64, id common.Hash, scope TargetScope) ([]Settlement, error) {
	r, err := ReadRoute(routeFile, image)
	if err != nil {
		return nil, err
	}
	index, err := jsonfile.Read[Index](filepath.Join(dir, "publications.json"))
	if err != nil {
		return nil, err
	}
	if through == 0 || dir == "" || scope != FinalizedPrefix && id != index.AcceptedID {
		return nil, errors.New("publication evidence authenticates a different target")
	}
	e := &Evidence{Route: r.Identity, Index: index}
	settlements, err := e.verify(ctx, image, r, dir)
	if err != nil {
		return nil, err
	}
	for i, s := range settlements {
		if s.Accepted.H == through && s.AcceptedID == id {
			return settlements[:i+1], nil
		}
	}
	return nil, errors.New("requested AcceptedID absent from finalized publication history")
}

// Read the archival body only at heights referenced by authenticated logs.
// Retain one shared prefix for all ranges regardless of History policy.
func (e *Evidence) verify(ctx context.Context, image *genesis.Image, r Route, dir string) ([]Settlement, error) {
	final, target, err := e.Index.VerifyTarget(image.SourceAuthority(), r)
	if err != nil {
		return nil, err
	}
	approve, err := recoveryApproval(r)
	if err != nil {
		return nil, err
	}
	if dir != "" {
		e.Headers = make(map[uint64]*types.Header)
		e.Blocks = make(map[uint64]publicationBlock)
	}
	carriers, err := verifyPublicationChain(ctx, r, Point{final.Number, final.Execution}, e.Index.Ranges,
		func(_ context.Context, number uint64) (*types.Header, error) {
			if dir == "" {
				return e.Headers[number], nil
			}
			h, err := jsonfile.Read[*types.Header](filepath.Join(dir, fmt.Sprintf("%d.header.json", number)))
			e.Headers[number] = h
			return h, err
		},
		func(_ context.Context, h *types.Header, logs []types.Log, carriers map[Event]Carrier) error {
			n := h.Number.Uint64()
			data, ok := e.Blocks[n]
			if dir != "" {
				body, err := jsonfile.Read[publicationBlock](filepath.Join(dir, fmt.Sprintf("%d.block.json", n)))
				if err != nil {
					return err
				}
				data = body
				e.Blocks[n] = data
			} else if !ok {
				return fmt.Errorf("missing publication block %d", n)
			}
			block := types.NewBlockWithHeader(h).WithBody(types.Body{Transactions: data.Transactions})
			opened := executionBlock{block, data.Receipts}
			if err := verifyExecutionBlock(h, opened); err != nil {
				return err
			}
			return verifyPublicationBlock(r, h, opened, data.Proxy, logs, carriers)
		})
	if err != nil {
		return nil, err
	}
	settlements, err := verifyPublicationRanges(image, rangeAcceptedEvent, r, e.Index.Ranges, carriers, target, e.Index.AcceptedID)
	if err != nil {
		return nil, err
	}
	for i, s := range settlements {
		var policy historyPolicy
		first := s.Batches[0].Manifest
		if approve != nil {
			policy = approve(s.Accepted.ProofConfigHash, image.Schedule.VersionAt(first.StartExecutionTime), first.DACodecVersion)
		}
		settlements[i].retain(e, policy)
	}
	return settlements, nil
}
