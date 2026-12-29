package da

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

func TestCollectionPublishedInputs(t *testing.T) {
	source := loadSourceRecords(t)
	parent := source.records[1].Body().BuildContext().Parent
	load := func(_ context.Context, h uint64) ([]byte, error) { return source.wire[h-1], nil }
	material := func(_ context.Context, _ uint64, plan common.Hash) ([]byte, error) { return source.anchor(plan) }
	opening, err := testda.PublishedOpening(t.Context(), parent)
	if err != nil {
		t.Fatal(err)
	}
	if opening.ParentPublishedAnchorRoot != source.Records[1].Parent {
		t.Fatal("unexpected parent Published")
	}
	policy := CollectionPolicy{Through: 5, MaxWait: time.Minute, Compress: true, Opening: testda.PublishedOpening, Anchor: material}
	target := SettlementTarget{Instance: common.Hash{4}}
	paused := errors.New("capacity exhausted during UPDATE")
	for _, bad := range []string{"missing opening", "other parent", "candidate as published", "missing UPDATE", "other UPDATE", "wrong head", "capacity"} {
		t.Run(bad, func(t *testing.T) {
			a, err := OpenArchive(t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			p, head := policy, parent
			switch bad {
			case "missing opening":
				p.Opening = nil
			case "other parent":
				p.Opening = func(ctx context.Context, _ protocol.Head) (genesis.PublishedOpening, error) {
					return testda.PublishedOpening(ctx, source.records[0].Body().BuildContext().Parent)
				}
			case "candidate as published":
				p.Opening = func(context.Context, protocol.Head) (genesis.PublishedOpening, error) {
					wrong := opening
					wrong.ParentPublishedAnchorRoot = source.Records[1].Plan
					return wrong, nil
				}
			case "missing UPDATE":
				p.Anchor = func(context.Context, uint64, common.Hash) ([]byte, error) { return nil, nil }
			case "other UPDATE":
				p.Anchor = func(context.Context, uint64, common.Hash) ([]byte, error) {
					return source.anchor(source.Records[0].Plan)
				}
			case "wrong head":
				head.ExecutionHash[0] ^= 1
			case "capacity":
				var capacityErr error
				p.Anchor = func(ctx context.Context, h uint64, plan common.Hash) ([]byte, error) {
					capacityErr = paused
					return material(ctx, h, plan)
				}
				p.CheckCapacity = func(context.Context, bool) error { return capacityErr }
			}
			if _, err := a.Collect(t.Context(), head, target, v1Schedule, p, load); err == nil {
				t.Fatal("accepted invalid first input")
			} else if bad == "capacity" && !errors.Is(err, paused) {
				t.Fatal("expected rejection after fetching the UPDATE", err)
			}
			pending, err := a.pendingCollection()
			if err != nil || !pending.First.IsZero() {
				t.Fatal("started incomplete collection", err)
			}
			for _, key := range [][]byte{recordKey(2), append(recordKey(2), 'a')} {
				if ok, err := a.db.Has(key); ok || err != nil {
					t.Fatal("orphaned first input", err)
				}
			}
		})
	}
	t.Run("incomplete next height", func(t *testing.T) {
		dir := t.TempDir()
		a, err := OpenArchive(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = a.Close() }()
		p := policy
		var prefix collection
		p.Anchor = func(ctx context.Context, h uint64, plan common.Hash) ([]byte, error) {
			if h == 3 {
				prefix, err = a.pendingCollection()
				if err != nil || prefix.End != 2 || prefix.expired() {
					t.Fatal("missing complete H2 prefix", err)
				}
				if end, ok := ctx.Deadline(); !ok || !end.Equal(prefix.Deadline) {
					t.Fatal("UPDATE read lost the original deadline", end)
				}
				return nil, nil
			}
			return material(ctx, h, plan)
		}
		_, err = a.Collect(t.Context(), parent, target, v1Schedule, p, load)
		if err == nil || !strings.Contains(err.Error(), "H3") || !strings.Contains(err.Error(), source.Records[2].Plan.Hex()) || !strings.Contains(err.Error(), "UPDATE") {
			t.Fatal("missing UPDATE did not identify the blocked height and plan", err)
		}
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		a, err = OpenArchive(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		if active, err := a.pendingCollection(); err != nil || !reflect.DeepEqual(active, prefix) {
			t.Fatal("lost prefix or original deadline after restart", err)
		}
		for _, key := range [][]byte{recordKey(3), append(recordKey(3), 'a')} {
			if ok, err := a.db.Has(key); ok || err != nil {
				t.Fatal("stored an incomplete UPDATE", err)
			}
		}
		// Canceling a retry while reading the UPDATE must not seal H2.
		retry, cancel := context.WithCancel(t.Context())
		defer cancel()
		p.Anchor = func(ctx context.Context, h uint64, _ common.Hash) ([]byte, error) {
			if h != 3 {
				t.Fatal("retried a durable UPDATE", h)
			}
			cancel()
			return nil, ctx.Err()
		}
		if _, err := a.Collect(retry, parent, target, v1Schedule, p, load); !errors.Is(err, context.Canceled) {
			t.Fatal("lost caller cancellation", err)
		}
		p.Anchor = material
		p.MaxWait = time.Hour
		frozen, err := a.Collect(t.Context(), parent, target, v1Schedule, p, func(ctx context.Context, h uint64) ([]byte, error) {
			if end, ok := ctx.Deadline(); h < 3 || !ok || !end.Equal(prefix.Deadline) {
				t.Fatal("unexpected source read or deadline", h, end)
			}
			return load(ctx, h)
		})
		if err != nil || frozen.Manifest.EndHeight != 5 || !frozen.CollectionStartedAt.Equal(prefix.First) {
			t.Fatal("restored UPDATE did not extend the original prefix", err)
		}
	})
	t.Run("retry below selected tail", func(t *testing.T) {
		dir := t.TempDir()
		a, err := OpenArchive(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = a.Close() }()
		start := source.records[0].Body().BuildContext().Parent
		p := policy
		old, err := a.Collect(t.Context(), start, target, v1Schedule, p, load)
		if err != nil || old.Manifest.EndHeight != 5 {
			t.Fatal("expected frozen H1-H5", err)
		}
		// The replacement source is at H3 and initially lacks H2's UPDATE.
		p.Through, p.ReadInstalled = 3, load
		p.InstalledHead = func(_ context.Context, h uint64) (protocol.Head, error) {
			if h > p.Through {
				return protocol.Head{}, nil
			}
			return source.records[h].Body().BuildContext().Parent, nil
		}
		p.Anchor = func(ctx context.Context, h uint64, plan common.Hash) ([]byte, error) {
			if h == 2 {
				return nil, nil
			}
			return material(ctx, h, plan)
		}
		var original collection
		for attempt := range 2 {
			_, err := a.Collect(t.Context(), start, target, v1Schedule, p, load)
			if err == nil || !strings.Contains(err.Error(), "H2") || !strings.Contains(err.Error(), source.Records[1].Plan.Hex()) {
				t.Fatal("missing UPDATE must keep the replacement open", err)
			}
			active, err := a.pendingCollection()
			if err != nil || active.End != 1 || active.expired() {
				t.Fatal("lost H1", err)
			}
			if attempt == 0 {
				original = active
				if err := a.Close(); err != nil {
					t.Fatal(err)
				}
				a, err = OpenArchive(dir, false)
				if err != nil {
					t.Fatal(err)
				}
				p.MaxWait = time.Hour
			} else if !reflect.DeepEqual(active, original) {
				t.Fatal("retry changed the durable prefix")
			}
		}
		p.Anchor = material
		checks := 0
		p.CheckCapacity = func(ctx context.Context, first bool) error {
			if d, ok := ctx.Deadline(); first || !ok || !d.Equal(original.Deadline) {
				t.Fatalf("capacity check lost the original deadline: first=%t deadline=%v", first, d)
			}
			checks++
			return nil
		}
		got, err := a.Collect(t.Context(), start, target, v1Schedule, p, load)
		if err != nil || checks != 2 || got.Manifest.StartHeight != 1 || got.Manifest.EndHeight != 3 || !got.CollectionStartedAt.Equal(original.First) {
			t.Fatalf("expected H1-H3 on the original timer, got H%d with %d checks: %v", got.Manifest.EndHeight, checks, err)
		}
		if saved, err := a.Get(old.ID); err != nil || !reflect.DeepEqual(saved, old) {
			t.Fatal("replacement changed H1-H5", err)
		}
	})
	t.Run("independent prefix after missing repair anchor", func(t *testing.T) {
		a, err := OpenArchive(t.TempDir(), false)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = a.Close() }()
		start := source.records[0].Body().BuildContext().Parent
		p := policy
		p.ReadInstalled = load
		old, err := a.Collect(t.Context(), start, target, v1Schedule, p, load)
		if err != nil || old.Manifest.EndHeight != 5 {
			t.Fatal("original collection", err)
		}
		if err := a.db.Delete(binary.BigEndian.AppendUint32(objectKey('b', old.ID), 0)); err != nil {
			t.Fatal(err)
		}
		p.Anchor = func(ctx context.Context, h uint64, plan common.Hash) ([]byte, error) {
			if plan == source.Records[1].Plan {
				return nil, nil
			}
			return material(ctx, h, plan)
		}
		if _, err := a.Collect(t.Context(), start, target, v1Schedule, p, load); err == nil {
			t.Fatal("incomplete repair changed the original selection")
		}
		other := SettlementTarget{Instance: common.Hash{5}}
		if _, err := a.Collect(t.Context(), start, other, v1Schedule, p, load); err == nil || !strings.Contains(err.Error(), "H2") {
			t.Fatal("independent collection silently skipped missing UPDATE", err)
		}
		// The operator can still explicitly seal the complete prefix.
		p.Through = 1
		next, err := a.Collect(t.Context(), start, other, v1Schedule, p, load)
		if err != nil || next.ID == old.ID || next.Manifest.EndHeight != 1 {
			t.Fatal("failed to seal H1 independently", err)
		}
		restored, err := a.Collect(t.Context(), start, target, v1Schedule, policy, load)
		if err != nil || !reflect.DeepEqual(restored, old) {
			t.Fatal("lost original frozen task", err)
		}
	})
	dir := t.TempDir()
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	interrupted := errors.New("source offline")
	_, err = a.Collect(t.Context(), parent, target, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
		if h == 5 {
			return nil, interrupted
		}
		return load(ctx, h)
	})
	if !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	active := expirePending(t, a)
	if active.End != 4 || !reflect.DeepEqual(active.Opening, opening) {
		t.Fatal("wrong durable collection")
	}
	for h := uint64(2); h <= 4; h++ {
		want, err := source.anchor(source.Records[h-1].Plan)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := a.db.Get(append(recordKey(h), 'a'))
		if err != nil || !bytes.Equal(raw, want) {
			t.Fatalf("H%d UPDATE not durable: %v", h, err)
		}
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("sealing interrupted")
	a.db = failPreparedSync{a.db, []byte(sealingKey), failure}
	if _, _, err = a.SealExpiredCollection(t.Context(), v1Schedule); !errors.Is(err, failure) {
		t.Fatal("missed freeze failure", err)
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	page, err := a.List(0)
	if err != nil || len(page.IDs) != 1 {
		t.Fatal("failed to resume freeze", err)
	}
	p, err := a.Get(page.IDs[0])
	if err != nil || p.Parent != parent || p.Manifest.StartHeight != 2 || p.Manifest.EndHeight != 4 {
		t.Fatal("changed frozen range", err)
	}
	got, err := a.PreparedOpening(p.ID)
	if err != nil || !reflect.DeepEqual(got, opening) {
		t.Fatal("lost private opening after freeze", err)
	}
	blobs := make([]kzg4844.Blob, len(p.BlobVersionedHashes))
	for i := range blobs {
		blobs[i], err = a.Blob(p.ID, uint32(i))
		if err != nil {
			t.Fatal(err)
		}
	}
	entries, _, err := RecoverBatchWithKeys(p.Manifest, blobs, p.BlobVersionedHashes, v1Schedule, got.ParentPublishedAnchorRoot)
	if err != nil || len(entries) != 3 {
		t.Fatal("bad frozen carrier", err)
	}
	for i, r := range entries {
		want, e := source.anchor(source.Records[i+1].Plan)
		if e != nil || !r.Equal(source.records[i+1]) || !bytes.Equal(r.Anchor, want) {
			t.Fatalf("H%d lost repeated UPDATE: %v", i+2, e)
		}
	}
	if err = a.db.Delete(objectKey('P', p.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err = a.PreparedOpening(p.ID); err == nil {
		t.Fatal("served missing opening")
	}
	t.Run("repair checks version before opening", func(t *testing.T) {
		other, err := protocol.NewSchedule(2, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		rotated := policy
		rotated.Opening = func(context.Context, protocol.Head) (genesis.PublishedOpening, error) {
			t.Fatal("requested a retired opening for an incompatible Batch")
			return genesis.PublishedOpening{}, nil
		}
		if _, err := a.Collect(t.Context(), parent, target, other, rotated, load); err == nil || !strings.Contains(err.Error(), "outside scheduled protocol version") {
			t.Fatal("expected scheduled version mismatch", err)
		}
	})
	wrong := policy
	wrong.Anchor = func(context.Context, uint64, common.Hash) ([]byte, error) {
		return source.anchor(source.Records[0].Plan)
	}
	if _, err = a.Collect(t.Context(), parent, target, v1Schedule, wrong, load); err == nil {
		t.Fatal("repaired with a different UPDATE")
	}
	if _, err = a.PreparedOpening(p.ID); err == nil {
		t.Fatal("partial repair observable")
	}
	recovered, err := a.Collect(t.Context(), parent, target, v1Schedule, policy, load)
	if err != nil || !reflect.DeepEqual(recovered, p) {
		t.Fatal("repair changed frozen metadata", err)
	}
	got, err = a.PreparedOpening(p.ID)
	if err != nil || !reflect.DeepEqual(got, opening) {
		t.Fatal("repair changed opening", err)
	}
	for i := range blobs {
		blob, err := a.Blob(p.ID, uint32(i))
		if err != nil || blob != blobs[i] {
			t.Fatal("repair changed frozen bytes", err)
		}
	}
}
