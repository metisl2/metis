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
		if prev.TxHash == o.Included.TxHash && prev.end() == o.Index {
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

// A full bitmap alone is insufficient. Verify the original carrier interval
// and reuse its receipt only for members of that same signed local request.
func (a *account) confirmRequest(ctx context.Context, t Task) error {
	head := a.view.Head
	a.result.Covered = 0
	var positions []*publicationObservation
	var receipt *types.Receipt
	var round txmanager.Record
	var nonce uint64
	for i := t.Index; i < t.span().end(); i++ {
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
				var err error
				round, err = a.manager.Record(nonce)
				if err != nil {
					return err
				}
			}
			if o.matches(round.Intent.Publication) {
				o.adopt(nonce, round)
			}
		}
		if receipt == nil || !slices.Contains(o.SignedVersions, receipt.TxHash) || o.signedRange(receipt.TxHash) != positions[len(positions)-1].Included.Publication {
			var err error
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
		positions = append(positions, o)
		a.result.add(o)
	}
	if err := a.checkCanonical(ctx, head.Number.Uint64(), head.Hash()); err != nil {
		return err
	}
	if err := savePositions(a.manager, positions, true); err != nil {
		return err
	}
	a.task = positions[0]
	a.positions = positions
	a.result.State = "included"
	return nil
}

func (o *publicationObservation) recordCarrier(receipt *types.Receipt) error {
	if receipt == nil {
		o.reconcile(nil)
		return nil
	}
	contract, err := registryABI()
	if err != nil {
		return err
	}
	pos := frozenPosition{o.Target.Address, o.BatchID, o.Index, o.VersionedHash}
	for _, log := range receipt.Logs {
		rel, count, ok, e := pos.publicationIndex(contract.Events["DAPublished"], log)
		if e != nil {
			return e
		}
		if !ok {
			continue
		}
		span := blobRange{o.Index - rel, count}
		if slices.Contains(o.SignedVersions, receipt.TxHash) && span != o.signedRange(receipt.TxHash) {
			return errors.New("local carrier event differs from frozen publication")
		}
		o.reconcile(receipt)
		o.Included.Publication = span
		return nil
	}
	return errors.New("missing publication event")
}
