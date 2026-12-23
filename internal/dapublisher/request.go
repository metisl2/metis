package dapublisher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"golang.org/x/sync/errgroup"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/txmanager"
)

type carrier struct {
	BlobRange
	GroupIndex  uint32      `json:"groupIndex"`
	TxHash      common.Hash `json:"txHash"`
	BlockNumber uint64      `json:"blockNumber"`
	Local       bool        `json:"local"`
}
type publicationResult struct {
	*BlobRange
	GroupIndex     *uint32     `json:"groupIndex,omitempty"`
	BatchID        common.Hash `json:"batchID"`
	State          string      `json:"state"`
	AccountPending bool        `json:"accountPending"`
	Covered        uint32      `json:"covered"`
	Carriers       []carrier   `json:"carriers"`
	MissingGroups  []uint32    `json:"missingGroups,omitempty"`
}

func newResult(t Task) *publicationResult {
	r := &publicationResult{BatchID: t.BatchID, State: "pending"}
	if !t.All {
		r.GroupIndex = &t.GroupIndex
		r.MissingGroups = []uint32{t.GroupIndex}
	}
	return r
}

func (r *publicationResult) add(o *publicationObservation) {
	span := o.span()
	r.Covered += span.Count
	r.MissingGroups = slices.DeleteFunc(r.MissingGroups, func(g uint32) bool { return g == o.GroupIndex })
	r.Carriers = append(r.Carriers, carrier{span, o.GroupIndex, o.Included.TxHash, o.Included.BlockNumber, slices.Contains(o.SignedVersions, o.Included.TxHash)})
}

func (a *publicationRound) pending(out io.Writer, t Task) {
	if a.result == nil {
		a.result = newResult(t)
	}
	a.result.State = "pending"
	if snapshot, err := a.manager.Snapshot(0, nil); err == nil {
		a.result.AccountPending = snapshot.Pending != 0 || snapshot.Frozen != nil
	}
	_ = json.NewEncoder(out).Encode(a.result)
}

var errInvalidRange = errors.New("request exceeds frozen Batch")

// Resolve the frozen batch before computing coverage. A single-group
// request keeps its own watch and reports an invalid range durably.
func (a *publicationRound) requestedPosition(ctx context.Context, t *Task) (*publicationObservation, error) {
	first := a.position(t.BatchID, t.GroupIndex)
	if !t.All {
		a.reported = first
	}
	if err := first.load(a.manager); err != nil {
		if errors.Is(err, errInvalidRange) {
			err = errors.Join(err, first.saveTracked(a.manager, false))
		}
		return nil, err
	}
	if err := a.reader().loadIndex(ctx, first); err != nil {
		if !t.All {
			if e := first.saveTracked(a.manager, !errors.Is(err, errInvalidRange)); e != nil {
				return nil, e
			}
		}
		return nil, err
	}
	return first, nil
}

// Permission is checked for every missing group before any new watches
// become eligible for the resident worker. Covered groups are read-only.
func (a *publicationRound) nextRequested(ctx context.Context, t *Task, n uint64, reconcileErr error) (*Task, error) {
	if reconcileErr != nil {
		return nil, reconcileErr
	}
	var required *uint32
	if !t.All {
		required = &t.GroupIndex
	}
	var permit Permission
	var err error
	if a.permit != "" {
		permit, err = a.permissionFor(required)
		if err != nil {
			return nil, err
		}
	}
	first, err := a.requestedPosition(ctx, t)
	if err != nil {
		return nil, err
	}
	total := len(first.BatchHashes)
	end := t.GroupIndex + 1
	span := first.span()
	if t.All {
		end = uint32(da.GroupCount(total)) // #nosec G115 -- verified Batch has at most 256 Blobs.
		span = BlobRange{0, uint32(total)} // #nosec G115 -- verified Batch has at most 256 Blobs.
	}
	a.result = newResult(*t)
	a.result.BlobRange = &span
	a.result.MissingGroups = nil
	for i := t.GroupIndex; i < end; i++ {
		a.result.MissingGroups = append(a.result.MissingGroups, i)
	}
	mask, err := a.reader().bitmap(ctx, first, a.view.Head)
	if err != nil {
		return nil, err
	}
	missing, err := a.missingGroups(first, permit, mask)
	if err != nil {
		return nil, err
	}
	if err = a.reader().checkCanonical(ctx, a.view.Head.Number.Uint64(), a.view.Head.Hash()); err != nil {
		return nil, err
	}
	if err = first.saveIndex(a.manager); err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		for _, o := range missing {
			o.Indexed = false
			// This canonical bitmap already rules out the old inclusion,
			// even if a different group's carrier cannot be confirmed.
			o.reconcile(nil)
		}
		if err = savePositions(a.manager, missing, true); err != nil {
			return nil, err
		}
	}
	if covered, err := a.confirmRequest(ctx, *t, end, mask); err != nil {
		if t.All {
			return nil, &observationFailure{error: err}
		}
		return nil, err
	} else if covered != nil {
		a.reported = covered
	}
	if len(missing) == 0 {
		if len(a.result.MissingGroups) == 0 {
			a.result.State = "included"
		}
		return nil, nil
	}
	return a.requestedNonce(t, first, n, missing[0].GroupIndex, end, mask)
}

func (a *publicationRound) missingGroups(first *publicationObservation, permit Permission, mask *big.Int) ([]*publicationObservation, error) {
	var missing []*publicationObservation
	var denied []uint32
	for _, g := range a.result.MissingGroups {
		// A single-group request reports first even if nonce selection
		// blocks processing. Reconcile that same observation on a reorg.
		o := first
		if g != first.GroupIndex {
			o = a.position(first.BatchID, g)
			if err := o.load(a.manager); err != nil {
				return nil, err
			}
			o.bindIndex(first.Manifest, first.BatchHashes, first.PreparedAt)
		}
		if !o.covered(mask) {
			if a.permit != "" && !permit.covers(g) {
				denied = append(denied, g)
			}
			missing = append(missing, o)
		}
	}
	if len(denied) > 0 {
		return nil, fmt.Errorf("%w: groups %v", errOutsidePermission, denied)
	}
	return missing, nil
}

// A pending nonce blocks every other group, even after peer coverage.
func (a *publicationRound) requestedNonce(t *Task, first *publicationObservation, n uint64, start, end uint32, mask *big.Int) (*Task, error) {
	if r, e := a.manager.Record(n); e == nil {
		o, e := a.fromPublication(r.Intent.Publication)
		if e != nil {
			return nil, e
		}
		if o.BatchID != t.BatchID || o.GroupIndex < t.GroupIndex || o.GroupIndex >= end {
			if !t.All && first.Nonce != nil && *first.Nonce > n && mask.Sign() == 0 {
				high, err := a.loadPositionForConfirmation(first)
				if err != nil {
					return nil, err
				}
				tx, err := high.Versions[len(high.Versions)-1].Request()
				if err != nil {
					return nil, err
				}
				if isCompact(tx) {
					return nil, compactNonceGap(n, *first.Nonce)
				}
			}
			return nil, txmanager.ErrBusy
		}
		if o.covered(mask) {
			// Other groups are missing, but this nonce still owns the
			// account. Keep ErrBusy and report its recovery requirement.
			return nil, &observationFailure{error: txmanager.ErrBusy}
		}
		start = o.GroupIndex
	} else if !errors.Is(e, pebble.ErrNotFound) {
		return nil, e
	}
	return &Task{BatchID: t.BatchID, GroupIndex: start}, nil
}

// Reuse verified groups only within the same CLI request or selected Batch.
// A missing early group must not erase progress through later peer receipts.
type confirmationProgress struct {
	head        *types.Header
	positions   [da.MaxGroups]*publicationObservation
	interrupted *publicationObservation
}

func (a *publicationRound) validateConfirmation(ctx context.Context, saved *confirmationProgress, mask *big.Int) error {
	if saved.head.Number.Cmp(a.view.Head.Number) > 0 {
		return errViewChanged
	}
	// Receipt lookups can briefly observe another branch even when the
	// sampled head is canonical again. A height can have only one hash.
	blocks := map[uint64]common.Hash{saved.head.Number.Uint64(): saved.head.Hash()}
	for _, o := range saved.positions {
		if o == nil {
			continue
		}
		if o.Target != a.view.SettlementTarget || o.Network != a.view.Network || !o.covered(mask) {
			return errViewChanged
		}
		height, hash := o.Included.BlockNumber, o.Included.BlockHash
		if previous, ok := blocks[height]; ok && previous != hash {
			return errViewChanged
		}
		blocks[height] = hash
	}

	// Bound parallel reads so a long prefix need not spend a full
	// observation window on sequential RPCs or require JSON-RPC batching.
	checks, checkCtx := errgroup.WithContext(ctx)
	checks.SetLimit(8)
	for height, hash := range blocks {
		checks.Go(func() error { return a.reader().checkCanonical(checkCtx, height, hash) })
	}
	return checks.Wait()
}

func (a *publicationRound) resumeConfirmation(ctx context.Context, mask *big.Int) (*confirmationProgress, error) {
	progress := a.confirmation
	if progress == nil {
		return &confirmationProgress{head: a.view.Head}, nil
	}
	err := a.validateConfirmation(ctx, progress, mask)
	if errors.Is(err, errViewChanged) {
		if o := progress.interrupted; o != nil && o.Search != nil {
			o.Search = nil
			if err := o.save(a.manager); err != nil {
				return nil, err
			}
		}
		progress = &confirmationProgress{}
	} else if err != nil {
		return nil, err
	}
	a.confirmation = nil
	progress.head = a.view.Head
	progress.interrupted = nil
	return progress, nil
}

func (a *publicationRound) confirmRequest(ctx context.Context, t Task, end uint32, mask *big.Int) (*publicationObservation, error) {
	progress, err := a.resumeConfirmation(ctx, mask)
	if err != nil {
		return nil, err
	}
	for g := t.GroupIndex; g < end; g++ {
		if progress.positions[g] != nil {
			continue
		}
		o := a.position(t.BatchID, g)
		if err := o.load(a.manager); err != nil {
			return nil, err
		}
		if !o.covered(mask) {
			continue
		}
		found, err := a.confirmGroup(ctx, o)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				progress.interrupted = o
				a.confirmation = progress
			}
			return nil, err
		}
		if found {
			progress.positions[g] = o
		}
	}
	// Commit the report only after checking every source, including those
	// read in this round. A timeout must never expose speculative carriers.
	if err := a.validateConfirmation(ctx, progress, mask); err != nil {
		return nil, err
	}
	if err := a.reader().checkCanonical(ctx, a.view.Head.Number.Uint64(), a.view.Head.Hash()); err != nil {
		return nil, err
	}
	var confirmed *publicationObservation
	for _, o := range progress.positions {
		if o != nil {
			confirmed = o
			a.result.add(o)
		}
	}
	return confirmed, nil
}

func (a *publicationRound) confirmGroup(ctx context.Context, o *publicationObservation) (bool, error) {
	r, err := a.loadPositionForConfirmation(o)
	if err != nil {
		return false, err
	}
	receipt, err := a.reader().lookupCarrier(ctx, o, a.view.Head)
	if err != nil {
		return false, errors.Join(err, o.save(a.manager))
	}
	if receipt == nil {
		return false, nil
	}
	o.reconcile(receipt)
	check := positionCheck{a.reader(), o, primary}
	if o.Nonce != nil && r.Included == nil {
		if _, err = check.observePending(ctx, *o.Nonce, r); err != nil {
			return false, err
		}
	}
	if err = check.verifyLocalCoverage(ctx, r); err != nil {
		return false, err
	}
	return true, o.save(a.manager)
}

func (a *publicationRound) loadPositionForConfirmation(o *publicationObservation) (txmanager.Record, error) {
	if o.Nonce == nil {
		return txmanager.Record{}, nil
	}
	r, err := a.manager.Record(*o.Nonce)
	if err != nil {
		return r, err
	}
	if !o.matches(r.Intent.Publication) {
		return r, txmanager.ErrBusy
	}
	o.adopt(*o.Nonce, r)
	return r, nil
}
