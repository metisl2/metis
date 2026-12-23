package publication

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source/checkpoint"
)

// An intent survives ambiguous PUTs. Withdrawing a pointer leaves its
// immutable bundle and the verified history needed to regenerate it.
type liveIntent struct {
	Block          uint64
	Hash, Accepted common.Hash
	Task           Task
	Post           checkpoint.VerifiedAccepted
	Ready          bool
}

// Live represents a revocable decision on one canonical deployment. No
// live operation can authorize archive catch-up or permanent discovery.
type Live struct {
	publisher Publisher
	cut       settlementview.View
	el        *ethclient.Client
}

func (p Publisher) OpenLive(ctx context.Context, cut settlementview.View, el *ethclient.Client) (*Live, error) {
	route, ok := p.Image.AcceptedRoute()
	if !ok || route != cut.AcceptedRoute || cut.ExecutionHead == nil {
		return nil, errors.New("live view differs from approved Settlement")
	}
	cut.ExecutionHead = types.CopyHeader(cut.ExecutionHead)
	at := cut.ExecutionHead.Hash()
	if err := cut.VerifyDispatcher(ctx, el, p.Image, at); err != nil {
		return nil, err
	}
	identity := settlementview.Identity{AcceptedRoute: route}
	post, id, err := identity.Latest(ctx, el, at)
	if err != nil {
		return nil, err
	}
	if post != cut.Accepted || id != cut.AcceptedID {
		return nil, errors.New("live endpoint changed")
	}
	if err := cut.Current(ctx, el); err != nil {
		return nil, err
	}
	return &Live{p, cut, el}, nil
}

func (l *Live) Publish(ctx context.Context, t Task) error {
	p, cut := l.publisher, l.cut
	m := t.Manifest
	prev, exists, err := taskValue[liveIntent](p.Ledger, []byte("live/"+m.RootRef.Hex()))
	if err != nil {
		return err
	}
	current := func() error { return cut.Current(ctx, l.el) }
	upload, err := p.prepare(t, func(f frozenEvidence) error {
		if f.Proof.AcceptedID != cut.AcceptedID {
			return errors.New("live AcceptedID changed")
		}
		if err := f.verifyLive(p.Image, cut.Accepted); err != nil {
			return err
		}
		return current()
	})
	if err != nil {
		return err
	}
	if exists && prev.Ready {
		// Check the acknowledged object only when changing the pointer.
		return p.Store.publishLive(ctx, p.Ledger, m, func() error {
			if err := p.Store.verifyLiveRef(ctx, m); err != nil {
				return err
			}
			return current()
		})
	}
	intent := liveIntent{Block: cut.ExecutionHead.Number.Uint64(), Hash: cut.ExecutionHead.Hash(), Accepted: cut.AcceptedID, Post: cut.Accepted, Task: t}
	if err := intent.save(p.Ledger); err != nil {
		return err
	}
	cursor := publicationCursor{ledger: p.Ledger, prefix: "live-upload/"}
	if err := upload.write(ctx, cursor); err != nil {
		return err
	}
	if err := p.Store.publishLive(ctx, p.Ledger, m, current); err != nil {
		return err
	}
	intent.Ready = true
	return intent.save(p.Ledger)
}

// ErrLiveRepairPending means all displaced references have been handled.
// A newly installed endpoint can publish while a predecessor is unavailable.
var ErrLiveRepairPending = errors.New("live predecessor repair pending")

// Preserve earlier diagnostics when a later epoch stops reconciliation.
// Only a completed pass may expose ErrLiveRepairPending to errors.Is.
func repairResult(stop error, pending []error) error {
	if stop == nil {
		return errors.Join(pending...)
	}
	if len(pending) != 0 {
		return fmt.Errorf("%w\n%s", stop, errors.Join(pending...).Error())
	}
	return stop
}

// Rewind removes only displaced pointers, restoring a still-canonical
// predecessor when the new tip has not yet been installed locally.
func (l *Live) Rewind(ctx context.Context) error {
	db := l.publisher.Ledger
	// Rebuild the contiguous prefix on this branch. Never forget immutable
	// material or the permanent archive cursor.
	for _, prefix := range []string{"live-covered", "live-staged", "live-repair"} {
		if err := db.DeleteRange([]byte(prefix+"/"), []byte(prefix+"0"), pebble.Sync); err != nil {
			return err
		}
	}
	epochs, err := l.classifyEpochs(ctx)
	if err != nil {
		return err
	}
	var unavailable []error
	for path, e := range epochs {
		err := l.restoreEpoch(ctx, path, e)
		if errors.Is(err, ErrLiveRepairPending) {
			unavailable = append(unavailable, err)
			// Pin the surviving intent before forgetting the displaced ones.
			if saveErr := db.Set(repairKey(e.best.Task.Manifest.RootRef), nil, pebble.Sync); saveErr != nil {
				return repairResult(saveErr, unavailable)
			}
		} else if err != nil {
			return repairResult(err, unavailable)
		}
		for ref := range e.displaced {
			// A withdrawn endpoint can return below a newer tip without
			// another live PUT. Only native evidence settles its promotion.
			if err := db.Delete([]byte("live/"+ref.Hex()), pebble.Sync); err != nil {
				return repairResult(err, unavailable)
			}
		}
	}
	return errors.Join(unavailable...)
}

func repairKey(ref common.Hash) []byte { return []byte("live-repair/" + ref.Hex()) }

// RetryRepairs runs only on a verified extension. Accepted records are
// append-only there, so the surviving intents still belong to this branch.
func (l *Live) RetryRepairs(ctx context.Context) error {
	db := l.publisher.Ledger
	var unavailable []error
	err := visitRetained(db, "live-repair", func(ref, _ []byte) error {
		intent, ok, err := taskValue[liveIntent](db, append([]byte("live/"), ref...))
		if err != nil {
			return err
		}
		if !ok || !intent.Ready {
			return fmt.Errorf("missing ready live predecessor %s", ref)
		}
		m := intent.Task.Manifest
		// Nothing is displaced on an extension. Only an explicit null
		// can be filled, even if another publisher wins a CAS retry.
		err = l.restoreEpoch(ctx, livePath(m), &liveEpoch{best: &intent, displaced: map[common.Hash]bool{}})
		if errors.Is(err, ErrLiveRepairPending) {
			unavailable = append(unavailable, err)
			return nil
		}
		if err != nil {
			return err
		}
		return db.Delete(repairKey(m.RootRef), pebble.Sync)
	})
	return repairResult(err, unavailable)
}

func (l *Live) restoreEpoch(ctx context.Context, path string, e *liveEpoch) error {
	p := l.publisher
	err := p.Store.updateLive(ctx, p.Ledger, path, e.displaced, func() (*Manifest, error) {
		if e.best == nil {
			return nil, nil
		}
		if err := p.verifyRetained(ctx, *e.best); err != nil {
			return nil, fmt.Errorf("restore live %s: %w", e.best.Task.Manifest.RootRef, err)
		}
		return &e.best.Task.Manifest, nil
	}, func() error { return l.cut.Current(ctx, l.el) })
	if errors.Is(err, errMissingLivePointer) {
		if e.best == nil {
			return nil // An uncertain PUT may never have reached the bucket.
		}
		return fmt.Errorf("%w: restore live %s: %w %s", ErrLiveRepairPending, e.best.Task.Manifest.RootRef, err, path)
	}
	return err
}

type liveEpoch struct {
	best      *liveIntent
	displaced map[common.Hash]bool
}

func (l *Live) classifyEpochs(ctx context.Context) (map[string]*liveEpoch, error) {
	// Revisit old epochs and the predecessor tree even after a Genesis fallback.
	it, err := l.publisher.Ledger.NewIter(&pebble.IterOptions{LowerBound: []byte("live/"), UpperBound: []byte("live0")})
	if err != nil {
		return nil, err
	}
	defer func() { _ = it.Close() }()
	epochs := make(map[string]*liveEpoch)
	for it.First(); it.Valid(); it.Next() {
		var intent liveIntent
		if err = json.Unmarshal(it.Value(), &intent); err != nil {
			return nil, err
		}
		valid, err := l.cut.Recheck(ctx, l.el, intent.Task.Height, intent.Accepted)
		if err != nil {
			return nil, err
		}
		m := intent.Task.Manifest
		path := livePath(m)
		e := epochs[path]
		if e == nil {
			e = &liveEpoch{displaced: make(map[common.Hash]bool)}
			epochs[path] = e
		}
		if !valid {
			e.displaced[m.RootRef] = true
		} else if intent.Ready && (e.best == nil || intent.Task.Height > e.best.Task.Height) {
			e.best = &intent
		}
	}
	return epochs, it.Error()
}

// Recheck the frozen proof before restoring a displaced predecessor.
func (p Publisher) verifyRetained(ctx context.Context, intent liveIntent) error {
	_, f, err := p.freeze(intent.Task)
	if err != nil {
		return err
	}
	if f.Proof.AcceptedID != intent.Accepted {
		return errors.New("retained live reference changed")
	}
	if err := f.verifyLive(p.Image, intent.Post); err != nil {
		return err
	}
	return p.Store.verifyLiveRef(ctx, intent.Task.Manifest)
}

// Record uncertain writes and keep the original opening through withdrawal.
// Acknowledgement changes only the live status.
func (intent liveIntent) save(db *pebble.DB) error {
	ref := intent.Task.Manifest.RootRef
	key := []byte("live/" + ref.Hex())
	raw, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	if intent.Ready {
		return db.Set(key, raw, pebble.Sync)
	}
	change := db.NewBatch()
	defer func() { _ = change.Close() }()
	for _, k := range [][]byte{key, []byte("material/" + ref.Hex()), promotionKey(ref)} {
		if err := change.Set(k, raw, nil); err != nil {
			return err
		}
	}
	return change.Commit(pebble.Sync)
}

func NativeHeightKey(h uint64) []byte { return []byte(fmt.Sprintf("native-height/%020d", h)) }

func promotionKey(ref common.Hash) []byte { return []byte("promote/" + ref.Hex()) }

// A previous endpoint may already have staged this sealed epoch. Preserve
// each published RootRef as a separate job when native evidence arrives,
// even if the live PUT result was unknown. PublishPermanent reopens the evidence.
func PromoteLive(db *pebble.DB) error {
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte("promote/"), UpperBound: []byte("promote0")})
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	for it.First(); it.Valid(); it.Next() {
		var intent liveIntent
		if err := json.Unmarshal(it.Value(), &intent); err != nil {
			return err
		}
		id, closer, err := db.Get(NativeHeightKey(intent.Task.Height))
		if errors.Is(err, pebble.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		match := bytes.Equal(id, intent.Accepted[:])
		_ = closer.Close()
		// A different finalized ID at this height rules out this live
		// candidate. Its immutable material remains available for repair.
		if match {
			if err := Promote(db, intent.Task); err != nil {
				return err
			}
		}
		if err := db.Delete(it.Key(), pebble.Sync); err != nil {
			return err
		}
	}
	return it.Error()
}
