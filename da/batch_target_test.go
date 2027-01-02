package da

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

func TestLowVolumeCollection(t *testing.T) {
	normal := normalHistory(t)
	mixed, _ := mixedRecords(t)
	for _, tc := range []struct {
		name   string
		end    uint64
		record func(uint64) []byte
	}{
		{"normal", 100, func(h uint64) []byte { return normal[fmt.Sprintf("%d.ssz", h)] }},
		{"mixed", 5, func(h uint64) []byte { return mixed[h] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := OpenArchive(t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			first, err := protocol.DecodeRecord(tc.record(1))
			if err != nil {
				t.Fatal(err)
			}
			parent := first.BuildContext().Parent
			policy := CollectionPolicy{Through: tc.end + 1, MaxWait: 17 * time.Minute, Compress: true, Opening: testda.PublishedOpening}
			pause := errors.New("caught up")
			collect := func(end uint64, deadline time.Time) {
				t.Helper()
				_, err := a.Collect(t.Context(), parent, SettlementTarget{}, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
					if h > 1 && !deadline.IsZero() {
						if d, ok := ctx.Deadline(); !ok || !d.Equal(deadline) {
							t.Fatalf("changed oldest Record's deadline at H%d: %v", h, d)
						}
					}
					if h > end {
						return nil, pause
					}
					return tc.record(h), nil
				})
				if !errors.Is(err, pause) {
					t.Fatal("sealed below capacity before the configured limit", err)
				}
			}
			collect(1, time.Time{})
			// Resume with a Record that has already waited over a minute.
			pending, err := a.pendingCollection()
			if err != nil || pending.End != 1 {
				t.Fatal("missing H1", err)
			}
			pending.First = pending.First.Add(-2 * time.Minute)
			pending.Deadline = pending.Deadline.Add(-2 * time.Minute)
			storePending(t, a, pending)
			collect(tc.end, pending.Deadline)
			status, err := a.ActiveCollection()
			if err != nil || status == nil || status.StartHeight != 1 || status.EndHeight != tc.end ||
				!status.CollectionStartedAt.Equal(pending.First) || !status.Deadline.Equal(pending.First.Add(policy.MaxWait)) {
				t.Fatal("unexpected active collection", status, err)
			}
			expirePending(t, a)
			if _, _, err = a.SealExpiredCollection(t.Context(), v1Schedule); err != nil {
				t.Fatal(err)
			}
			page, err := a.List(0)
			if err != nil || len(page.IDs) != 1 {
				t.Fatal("expected one Batch after expiry", err)
			}
			p, err := a.Get(page.IDs[0])
			if err != nil || p.Manifest.EndHeight != tc.end || len(p.BlobVersionedHashes) != 1 || !p.CollectionStartedAt.Equal(pending.First) {
				t.Fatal("lost low-volume prefix", err)
			}
			if status, err = a.ActiveCollection(); err != nil || status != nil {
				t.Fatal("stale active collection", status, err)
			}
			// Measure signed height cadence. Manifest execution time can
			// precede the corresponding signed header.
			last, err := protocol.DecodeRecord(tc.record(tc.end))
			if err != nil {
				t.Fatal(err)
			}
			span := last.Header.Time - parent.Time
			t.Logf("H1–%d: %d encoded bytes over %d signed seconds (%.2f B/s)", tc.end, p.Manifest.EncodedLength, span, float64(p.Manifest.EncodedLength)/float64(span))
		})
	}
}

func TestCollectionClockRollback(t *testing.T) {
	raw, heads := mixedRecords(t)
	for _, tc := range []struct {
		name string
		wait time.Duration
	}{
		{"untimed", 0},
		{"timed", time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := OpenArchive(t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			stopped := errors.New("interrupted after H1")
			policy := CollectionPolicy{Through: 2, Opening: testda.PublishedOpening, MaxWait: tc.wait}
			_, err = a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, policy, func(_ context.Context, h uint64) ([]byte, error) {
				if h == 1 {
					return raw[h], nil
				}
				return nil, stopped
			})
			if !errors.Is(err, stopped) {
				t.Fatal(err)
			}
			// Move the saved timestamps together so the local clock precedes admission.
			pending, err := a.pendingCollection()
			if err != nil || pending.End != 1 {
				t.Fatal("missing H1 prefix", err)
			}
			pending.First = pending.First.Add(time.Hour)
			if !pending.Deadline.IsZero() {
				pending.Deadline = pending.Deadline.Add(time.Hour)
			}
			storePending(t, a, pending)
			deadline, parent, err := a.SealExpiredCollection(t.Context(), v1Schedule)
			if err != nil || !deadline.IsZero() {
				t.Fatal("unexpected deadline after rollback", deadline, err)
			}
			page, err := a.List(0)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wait == 0 {
				if parent != heads[0] || len(page.IDs) != 0 {
					t.Fatal("rollback sealed an untimed online prefix")
				}
				return
			}
			if parent != (protocol.Head{}) || len(page.IDs) != 1 {
				t.Fatal("rollback failed to seal the timed prefix")
			}
			p, err := a.Get(page.IDs[0])
			if err != nil || p.Manifest.LastBlockID != heads[1].BlockID || !p.CollectionStartedAt.Equal(pending.First) {
				t.Fatal("changed H1 or its admission time", err)
			}
		})
	}
}

func TestConfiguredBatchTarget(t *testing.T) {
	// Independent boundaries for 130,048 payload bytes. A fractional
	// requirement rounds up, and 0% still needs a byte in the target Blob.
	for _, tc := range []struct {
		blobs int
		fill  float64
		first int
	}{
		{1, 50, 65_024},
		{2, 0, 130_049},
		{2, 40, 182_068},
		{3, 62.5, 341_376},
		{6, 87.5, 764_032},
		{7, 100, 910_336},
	} {
		target, err := NewBatchTarget(tc.blobs, tc.fill)
		if err != nil {
			t.Fatal(err)
		}
		for _, size := range []int{tc.first - 1, tc.first, tc.blobs * BlobCapacity, tc.blobs*BlobCapacity + 1, tc.first + BlobCapacity} {
			b := batchStream{target: target}
			full, err := b.append(make([]byte, size-singleRecordPrefix-emptyCarrierOverhead), false)
			want := size >= tc.first && (size <= tc.blobs*BlobCapacity || size >= tc.first+BlobCapacity)
			if err != nil || full != want || size < tc.first && len(b.stream) != 0 {
				t.Fatalf("target %d, fill %g%% at %d bytes: full=%t, sealed=%d, want full=%t: %v", tc.blobs, tc.fill, size, full, len(b.stream), want, err)
			}
		}
	}
}

func TestBatchTargetRestartAndRepair(t *testing.T) {
	t.Run("timed", func(t *testing.T) { checkBatchTargetRestartAndRepair(t, time.Minute) })
	t.Run("untimed", func(t *testing.T) { checkBatchTargetRestartAndRepair(t, 0) })
}

func checkBatchTargetRestartAndRepair(t *testing.T, wait time.Duration) {
	// H1 enters Blob two and seals a NONE Segment. H2 fills its tail.
	// The default target would leave both records in a single Segment.
	raw, heads, _ := sizedInvalidRecords(t, [3]int{BlobCapacity + 1 - emptyCarrierOverhead, 70_000, 4096}, 0)
	load := func(_ context.Context, h uint64) ([]byte, error) {
		if h > 3 {
			t.Fatalf("read H%d past the new target", h)
		}
		return raw[h], nil
	}
	original, err := NewBatchTarget(1, 50)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	policy := CollectionPolicy{Opening: testda.PublishedOpening, Through: 4, MaxWait: wait, BatchTarget: original}
	target := SettlementTarget{}
	stop := errors.New("interrupted after H1")
	_, err = a.Collect(t.Context(), heads[0], target, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
		if h > 1 {
			return nil, stop
		}
		return load(ctx, h)
	})
	if !errors.Is(err, stop) {
		t.Fatal("expected an open collection after H1", err)
	}
	pending, err := a.pendingCollection()
	if err != nil || pending.End != 1 || pending.First.IsZero() || pending.Deadline.IsZero() != (wait == 0) ||
		wait > 0 && pending.Deadline.Sub(pending.First) != wait {
		t.Fatal("missing original collection", err)
	}
	// Direct retries must reach the next height without sealing H1.
	_, err = a.Collect(t.Context(), heads[0], target, v1Schedule, policy, func(_ context.Context, h uint64) ([]byte, error) {
		if h != 2 {
			t.Fatalf("unexpected retry at H%d", h)
		}
		return nil, stop
	})
	if !errors.Is(err, stop) {
		t.Fatal("retry closed a live collection", err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	deadline, parent, err := a.SealExpiredCollection(t.Context(), v1Schedule)
	if err != nil || parent != heads[0] || !deadline.Equal(pending.Deadline) {
		t.Fatal("lost the live prefix before probing the source", err)
	}
	policy.BatchTarget, err = NewBatchTarget(1, 0)
	if err != nil {
		t.Fatal(err)
	}
	policy.MaxWait = time.Hour
	p, err := a.Collect(t.Context(), heads[0], target, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
		d, ok := ctx.Deadline()
		if h != 2 || ok != (wait > 0) || !d.Equal(pending.Deadline) {
			t.Fatalf("unexpected resumed read H%d at %v", h, d)
		}
		return load(ctx, h)
	})
	if err != nil || p.Manifest.EndHeight != 2 || len(p.BlobVersionedHashes) != 2 || !p.CollectionStartedAt.Equal(pending.First) {
		t.Fatal("restart changed the original collection", p.Manifest.EndHeight, err)
	}
	next, err := a.Collect(t.Context(), heads[2], target, v1Schedule, policy, load)
	if err != nil || next.Manifest.StartHeight != 3 || next.Manifest.EndHeight != 3 {
		t.Fatal("new target did not cut at H3", err)
	}
	first, err := a.Blob(p.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.Delete(binary.BigEndian.AppendUint32(objectKey('b', p.ID), 0)); err != nil {
		t.Fatal(err)
	}
	policy.BatchTarget, policy.Compress = BatchTarget{}, true
	repaired, err := a.Collect(t.Context(), heads[0], target, v1Schedule, policy, load)
	if err != nil || !reflect.DeepEqual(repaired, p) {
		t.Fatal("repair changed frozen metadata", err)
	}
	if got, err := a.Blob(p.ID, 0); err != nil || got != first {
		t.Fatal("repair did not reproduce the original Segment boundaries", err)
	}
}
