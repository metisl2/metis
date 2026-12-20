package dapublisher

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"golang.org/x/sync/errgroup"

	"github.com/metisl2/metis/txmanager"
)

type carrier struct {
	blobRange
	Publication blobRange   `json:"publication"`
	TxHash      common.Hash `json:"txHash"`
	BlockNumber uint64      `json:"blockNumber"`
	Local       bool        `json:"local"`
}
type publicationResult struct {
	blobRange
	BatchID        common.Hash `json:"batchID"`
	State          string      `json:"state"`
	AccountPending bool        `json:"accountPending"`
	Covered        uint32      `json:"covered"`
	Carriers       []carrier   `json:"carriers"`
	Missing        []uint32    `json:"missing,omitempty"`
}

func (r *publicationResult) add(o *publicationObservation) {
	r.Covered++
	if n := len(r.Carriers); n != 0 {
		prev := &r.Carriers[n-1]
		if prev.TxHash == o.Included.TxHash && prev.Publication == o.Included.Publication && prev.end() == o.Index {
			prev.Count++
			return
		}
	}
	r.Carriers = append(r.Carriers, carrier{blobRange{o.Index, 1}, o.Included.Publication, o.Included.TxHash, o.Included.BlockNumber, slices.Contains(o.SignedVersions, o.Included.TxHash)})
}

func (a *account) pending(out io.Writer, t Task) {
	if a.result == nil {
		a.result = &publicationResult{BatchID: t.BatchID, blobRange: t.span()}
		if t.All {
			// Prepared has not yet established the size of the requested Batch.
			a.result.Count = 0
		}
	}
	a.result.State = "pending"
	if snapshot, err := a.manager.Snapshot(0, nil); err == nil {
		a.result.AccountPending = snapshot.Pending != 0 || snapshot.Frozen != nil
	}
	_ = json.NewEncoder(out).Encode(a.result)
}

var errInvalidRange = errors.New("request exceeds frozen Batch")

// Validate a range before exposing any prefix to the scheduler. A single
// watch can be registered before Prepared is online, as in the worker.
func (a *account) trackRequest(ctx context.Context, t *Task) error {
	first := a.position(t.BatchID, t.Index)
	if err := first.load(a.manager); err != nil {
		return err
	}
	if !t.All && t.span().Count == 1 {
		return first.saveTracked(a.manager, true)
	}
	if err := a.loadIndex(ctx, first); err != nil {
		return err
	}
	if t.All {
		t.Count = blobCount(first.BatchHashes)
		t.All = false
	}
	if t.span().end() > blobCount(first.BatchHashes) {
		return errInvalidRange
	}
	if !a.resident && a.permit != "" {
		p, err := a.permissionFor(&t.Index)
		if err != nil {
			return err
		}
		if !p.covers(t.span().end() - 1) {
			return errOutsidePermission
		}
	}
	positions := []*publicationObservation{first}
	for i := t.Index + 1; i < t.span().end(); i++ {
		o := a.position(t.BatchID, i)
		if err := o.load(a.manager); err != nil {
			return err
		}
		o.bindIndex(first.Manifest, first.BatchHashes, first.PreparedAt)
		positions = append(positions, o)
	}
	return savePositions(a.manager, positions, true)
}

func (a *account) nextRequested(ctx context.Context, t *Task, n uint64, reconcileErr error) (*Task, error) {
	if a.result == nil {
		if t.All || t.Count > 1 {
			if err := a.trackRequest(ctx, t); err != nil {
				return nil, err
			}
		} else if a.permit != "" {
			// Check even an already covered singleton before process can
			// create a durable watch that a resident worker could resume.
			if _, err := a.permissionFor(&t.Index); err != nil {
				return nil, err
			}
		}
	}
	a.result = &publicationResult{BatchID: t.BatchID, blobRange: t.span(), State: "pending"}
	if t.span().Count == 1 {
		a.result.Missing = []uint32{t.Index}
		return t, nil
	}
	if reconcileErr != nil {
		return nil, reconcileErr
	}
	head := a.view.Head
	mask, err := a.bitmap(ctx, a.position(t.BatchID, t.Index), head)
	if err != nil {
		return nil, err
	}
	for i := t.Index; i < t.span().end(); i++ {
		if mask.Bit(int(i)) == 0 {
			a.result.Missing = append(a.result.Missing, i)
		} else {
			a.result.Covered++
		}
	}
	if len(a.result.Missing) > 0 {
		a.confirmation = nil
		start := a.result.Missing[0]

		if r, e := a.manager.Record(n); e == nil {
			pub := r.Intent.Publication
			if pub == nil || pub.BatchID != t.BatchID || pub.Target != a.view.Key() || pub.Offset < t.Index || int(pub.Offset)+len(pub.VersionedHashes) > int(t.span().end()) {
				return nil, txmanager.ErrBusy
			}
			start = pub.Offset
		} else if !errors.Is(e, pebble.ErrNotFound) {
			return nil, e
		}
		return &Task{BatchID: t.BatchID, Index: start, Count: t.span().end() - start}, nil
	}
	return nil, a.confirmRequest(ctx, *t)
}

// Only a single outstanding CLI request can reuse a verified prefix. Across
// process restarts, the journaled observations are lookup hints again.
type confirmationProgress struct {
	head      *types.Header
	positions []*publicationObservation
}

func (a *account) resumeConfirmation(ctx context.Context) ([]*publicationObservation, error) {
	saved := a.confirmation
	if saved == nil {
		return nil, nil
	}
	first := saved.positions[0]
	if first.Target != a.view.SettlementTarget || first.Network != a.view.Network || saved.head.Number.Cmp(a.view.Head.Number) > 0 {
		return nil, nil
	}
	// Receipt lookups can briefly observe another branch even when the
	// sampled head is canonical again. A height can have only one hash.
	blocks := map[uint64]common.Hash{saved.head.Number.Uint64(): saved.head.Hash()}
	for _, o := range saved.positions {
		height, hash := o.Included.BlockNumber, o.Included.BlockHash
		if previous, ok := blocks[height]; ok && previous != hash {
			return nil, nil
		}
		blocks[height] = hash
	}

	// Bound parallel reads so a long prefix need not spend a full
	// observation window on sequential RPCs or require JSON-RPC batching.
	checks, checkCtx := errgroup.WithContext(ctx)
	checks.SetLimit(8)
	for height, hash := range blocks {
		checks.Go(func() error { return a.checkCanonical(checkCtx, height, hash) })
	}
	err := checks.Wait()
	if errors.Is(err, errViewChanged) {
		return nil, nil
	}
	return saved.positions, err
}

func (a *account) confirmRequest(ctx context.Context, t Task) error {
	a.result.Covered = 0
	positions, err := a.resumeConfirmation(ctx)
	if err != nil {
		return err
	}
	if saved := a.confirmation; saved != nil && len(positions) == 0 {
		// The interrupted search may have advanced past a log on the
		// temporary branch under the same anchor. Restart that page too.
		if next := t.Index + uint32(len(saved.positions)); next < t.span().end() {
			o := a.position(t.BatchID, next)
			if err := o.load(a.manager); err != nil {
				return err
			}
			if o.Search != nil {
				o.Search = nil
				if err := o.save(a.manager); err != nil {
					return err
				}
			}
		}
	}
	a.confirmation = nil
	for _, o := range positions {
		a.result.add(o)
	}
	progress := &confirmationProgress{a.view.Head, positions}
	err = a.verifyCarriers(ctx, t, progress)
	if err != nil && (!errors.Is(err, context.DeadlineExceeded) || len(progress.positions) == 0) {
		return err
	}
	// A timed-out prefix is useful for the next round but cannot complete
	// the request. Write it as active watches before returning to poll.
	if saveErr := savePositions(a.manager, progress.positions, true); saveErr != nil {
		return saveErr
	}
	if err != nil {
		a.confirmation = progress
		return err
	}
	a.task = progress.positions[0]
	a.positions = progress.positions
	a.result.State = "included"
	return nil
}

func (a *account) verifyCarriers(ctx context.Context, t Task, progress *confirmationProgress) error {
	head := progress.head
	var receipt *verifiedCarrier
	var round txmanager.Record
	var nonce uint64
	var err error
	for i := t.Index + a.result.Covered; i < t.span().end(); i++ {
		o := a.position(t.BatchID, i)
		if err := o.load(a.manager); err != nil {
			return err
		}
		// A replacement may have won after its broadcast was journaled
		// but before the watches learned its hash. Read each shared round
		// once and try its local receipts before searching for a peer.
		if o.Nonce != nil {
			if round.Intent.Publication == nil || nonce != *o.Nonce {
				nonce = *o.Nonce
				round, err = a.manager.Record(nonce)
				if err != nil {
					return err
				}
			}
			if o.matches(round.Intent.Publication) {
				o.adopt(nonce, round)
			}
		}
		if !receipt.covers(o) {
			receipt, err = a.lookupCarrier(ctx, o, head)
			if err != nil {
				return errors.Join(err, o.save(a.manager))
			}
		}
		if receipt == nil {
			return errViewChanged
		}
		if err := o.recordCarrier(receipt); err != nil {
			return err
		}
		progress.positions = append(progress.positions, o)
		a.result.add(o)
	}
	return a.checkCanonical(ctx, head.Number.Uint64(), head.Hash())
}

func (v *verifiedCarrier) covers(o *publicationObservation) bool {
	if v == nil || o.Index < v.span.Offset || o.Index >= v.span.end() {
		return false
	}
	if v.peerHashes == nil {
		return slices.Contains(o.SignedVersions, v.TxHash) && o.signedRange(v.TxHash) == v.span
	}
	// Preserve local receipt priority when a peer overlaps a local attempt.
	return len(o.SignedVersions) == 0 && v.peerHashes[o.Index-v.span.Offset] == o.VersionedHash
}

func (o *publicationObservation) recordCarrier(receipt *verifiedCarrier) error {
	if receipt == nil {
		o.reconcile(nil)
		return nil
	}
	if slices.Contains(o.SignedVersions, receipt.TxHash) && receipt.span != o.signedRange(receipt.TxHash) {
		return errors.New("local carrier event differs from frozen publication")
	}
	o.reconcile(receipt.Receipt)
	o.Included.Publication = receipt.span
	return nil
}
