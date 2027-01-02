package dabuilder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

func TestBuildNextAfterAcceptedRollback(t *testing.T) {
	heads, wires, _ := builderHistory(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	open := func() *da.Archive {
		a, err := da.OpenArchive(dir, false)
		check(err)
		return a
	}
	a := open()
	defer func() { _ = a.Close() }()
	restart := func() {
		check(a.Close())
		a = open()
	}
	target := da.SettlementTarget{}
	load := func(_ context.Context, h uint64) ([]byte, error) { return wires[h], nil }
	policy := da.CollectionPolicy{Opening: testda.PublishedOpening, Through: 2, MaxWait: time.Minute, Compress: true, ReadInstalled: load}
	first, err := a.Collect(t.Context(), heads[0], target, v1Schedule, policy, load)
	check(err)
	policy.Through = 4
	stop := errors.New("interrupted before H4")
	_, err = a.Collect(t.Context(), heads[2], target, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
		if h == 4 {
			return nil, stop
		}
		return load(ctx, h)
	})
	if !errors.Is(err, stop) {
		t.Fatal("failed to interrupt after H3", err)
	}
	restart()
	deadline, parent, err := a.SealExpiredCollection(t.Context(), v1Schedule)
	check(err)
	if deadline.IsZero() || parent != heads[2] {
		t.Fatal("expected pending H3")
	}

	// Accepted rolled back to H0. Its first task ends exactly at the
	// pending parent. Returning it must leave the H3 deadline untouched.
	var out bytes.Buffer
	installed := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	build := func(next bool, through uint64) error {
		out.Reset()
		policy.Through = through
		return buildRange(t.Context(), &out, a, v1Schedule, heads[0], target, policy, installed, next)
	}
	emitFirst := func() {
		check(build(true, 4))
		var got da.Prepared
		check(json.Unmarshal(out.Bytes(), &got))
		if got.ID != first.ID || !got.PreparedAt.Equal(first.PreparedAt) {
			t.Fatal("expected exactly the original H1-H2")
		}
	}
	emitFirst()
	d, parent, err := a.SealExpiredCollection(t.Context(), v1Schedule)
	check(err)
	page, err := a.List(0)
	check(err)
	if parent != heads[2] || !d.Equal(deadline) || len(page.IDs) != 1 {
		t.Fatal("--next cut or restarted H3", parent.H, d, len(page.IDs))
	}
	restart()
	check(build(false, 4))
	var second da.Prepared
	check(json.Unmarshal(out.Bytes(), &second))
	page, err = a.List(0)
	check(err)
	if len(page.IDs) != 2 || page.IDs[0] != first.ID || page.IDs[1] != second.ID {
		t.Fatal("unexpected frozen tasks", page.IDs)
	}
	if second.Manifest.StartHeight != 3 || second.Manifest.EndHeight != 4 || len(first.BlobVersionedHashes)+len(second.BlobVersionedHashes) != 2 {
		t.Fatal("expected two single-Blob batches H1-H2 and H3-H4")
	}

	// The second task can be unavailable without blocking the first.
	installed = func(h uint64) (protocol.Head, error) {
		if h > 2 {
			t.Fatalf("--next probed unrelated H%d", h)
		}
		return heads[h], nil
	}
	emitFirst()
	if err := build(true, 1); err == nil || !strings.Contains(err.Error(), "exceeds requested end height") || out.Len() != 0 {
		t.Fatal("returned a frozen batch past --through", err)
	}
	policy.MaxWait = 0
	emitFirst()
	policy.MaxWait = -time.Second
	if err := build(true, 4); err == nil || out.Len() != 0 {
		t.Fatal("accepted an invalid collection duration", err)
	}
}

func TestClosedRangeCollection(t *testing.T) {
	heads, wires, _ := builderHistory(t)
	installed := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	for _, mode := range []string{"offline", "online"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			a, err := da.OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			stop := errors.New("interrupted at H2")
			interrupt := true
			policy := da.CollectionPolicy{
				Through: 3, ClosedRange: true, Compress: true, Opening: testda.PublishedOpening,
				ReadInstalled: func(ctx context.Context, h uint64) ([]byte, error) {
					if _, ok := ctx.Deadline(); ok || h > 3 {
						t.Fatalf("unexpected deadline or read past --through at H%d", h)
					}
					if interrupt && h == 2 {
						return nil, stop
					}
					return wires[h], nil
				},
			}
			_, err = a.Collect(t.Context(), heads[0], da.SettlementTarget{}, v1Schedule, policy, func(context.Context, uint64) ([]byte, error) {
				t.Fatal("closed range waited for new input")
				return nil, nil
			})
			if !errors.Is(err, stop) {
				t.Fatal("expected interrupted offline range", err)
			}
			prefix, err := a.ActiveCollection()
			if err != nil || prefix == nil || prefix.EndHeight != 1 || !prefix.Deadline.IsZero() {
				t.Fatal("expected untimed H1", prefix, err)
			}
			if err = a.Close(); err != nil {
				t.Fatal(err)
			}
			a, err = da.OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			want := uint64(3)
			if mode == "offline" {
				interrupt = false
				var out bytes.Buffer
				err = buildRange(t.Context(), &out, a, v1Schedule, heads[0], da.SettlementTarget{}, policy, installed, false)
			} else {
				// Before the first online probe there is no source available.
				want = 1
				_, _, err = a.SealExpiredCollection(t.Context(), v1Schedule)
			}
			if err != nil {
				t.Fatal(err)
			}
			page, err := a.List(0)
			if err != nil || len(page.IDs) != 1 {
				t.Fatal("expected one frozen Batch", err)
			}
			p, err := a.Get(page.IDs[0])
			if err != nil || p.Manifest.StartHeight != 1 || p.Manifest.EndHeight != want || !p.CollectionStartedAt.Equal(prefix.CollectionStartedAt) {
				t.Fatal("incorrect restart boundary", p.Manifest.EndHeight, err)
			}
		})
	}
}
