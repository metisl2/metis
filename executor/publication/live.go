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
		// Reuse the acknowledged PUT only after rechecking its opening.
		return p.Store.setLive(ctx, p.Ledger, m, &m, false, current)
	}
	intent := liveIntent{Block: cut.ExecutionHead.Number.Uint64(), Hash: cut.ExecutionHead.Hash(), Accepted: cut.AcceptedID, Post: cut.Accepted, Task: t}
	if err := intent.save(p.Ledger); err != nil {
		return err
	}
	cursor := publicationCursor{ledger: p.Ledger, prefix: "live-upload/"}
	if err := upload.write(ctx, cursor); err != nil {
		return err
	}
	if err := p.Store.setLive(ctx, p.Ledger, m, &m, false, current); err != nil {
		return err
	}
	intent.Ready = true
	return intent.save(p.Ledger)
}

// Rewind removes only displaced pointers, restoring a still-canonical
// predecessor when the new tip has not yet been installed locally.
func (l *Live) Rewind(ctx context.Context) error {
	p, cut, el := l.publisher, l.cut, l.el
	db := p.Ledger
	// Rebuild the contiguous prefix on this branch. Never forget immutable
	// material or the permanent archive cursor.
	for _, prefix := range []string{"live-covered", "live-staged"} {
		if err := db.DeleteRange([]byte(prefix+"/"), []byte(prefix+"0"), pebble.Sync); err != nil {
			return err
		}
	}
	check := func() error { return cut.Current(ctx, el) }
	// Revisit old epochs and the predecessor tree even after a Genesis fallback.
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte("live/"), UpperBound: []byte("live0")})
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	type epoch struct {
		tree   common.Hash
		number uint64
	}
	best := map[epoch]liveIntent{}
	var withdrawn []liveIntent
	for it.First(); it.Valid(); it.Next() {
		var intent liveIntent
		if err = json.Unmarshal(it.Value(), &intent); err != nil {
			return err
		}
		valid, err := cut.Recheck(ctx, el, intent.Task.Height, intent.Accepted)
		if err != nil {
			return err
		}
		m := intent.Task.Manifest
		if valid {
			k := epoch{m.Tree, m.Epoch}
			if intent.Ready && intent.Task.Height > best[k].Task.Height {
				best[k] = intent
			}
		} else {
			withdrawn = append(withdrawn, intent)
		}
	}
	if err = it.Error(); err != nil {
		return err
	}
	// Prefer a still valid lower endpoint even when the replacement tip has
	// not been installed locally. Only replace the displaced reference.
	var unavailable []error
	for _, intent := range withdrawn {
		m := intent.Task.Manifest
		var next *Manifest
		if older, ok := best[epoch{m.Tree, m.Epoch}]; ok {
			if err := p.verifyRetained(older); err != nil {
				// A missing replacement cannot keep a displaced pointer live.
				// Retain its material and report it after all withdrawals.
				unavailable = append(unavailable, fmt.Errorf("restore live %s: %w", older.Task.Manifest.RootRef, err))
			} else {
				next = &older.Task.Manifest
			}
		}
		if err := p.Store.setLive(ctx, db, m, next, true, check); err != nil {
			return err
		}
		if err := db.Delete(promotionKey(m.RootRef), pebble.Sync); err != nil {
			return err
		}
		if err := db.Delete([]byte("live/"+m.RootRef.Hex()), pebble.Sync); err != nil {
			return err
		}
	}
	return errors.Join(unavailable...)
}

// Recheck the frozen proof before restoring a displaced predecessor.
func (p Publisher) verifyRetained(intent liveIntent) error {
	_, f, err := p.freeze(intent.Task)
	if err != nil {
		return err
	}
	if f.Proof.AcceptedID != intent.Accepted {
		return errors.New("retained live reference changed")
	}
	return f.verifyLive(p.Image, intent.Post)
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
		if !match {
			continue
		}
		if err := Promote(db, intent.Task); err != nil {
			return err
		}
		if err := db.Delete(it.Key(), pebble.Sync); err != nil {
			return err
		}
	}
	return it.Error()
}
