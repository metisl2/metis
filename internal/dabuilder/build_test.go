package dabuilder

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/da"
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
	policy := da.CollectionPolicy{Through: 2, MaxWait: time.Minute, Compress: true, ReadInstalled: load}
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
	if err := build(true, 4); err == nil || out.Len() != 0 {
		t.Fatal("accepted an invalid collection duration", err)
	}
}

func TestBuildFarthestFrozenChain(t *testing.T) {
	heads, wires, _ := builderHistory(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	a, err := da.OpenArchive(dir, false)
	check(err)
	defer func() { _ = a.Close() }()
	target := func(id byte) da.SettlementTarget { return da.SettlementTarget{Instance: common.Hash{id}} }
	policy := da.CollectionPolicy{MaxWait: time.Minute, ReadInstalled: func(_ context.Context, h uint64) ([]byte, error) { return wires[h], nil }}
	installed := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	freeze := func(start, end uint64, owner byte) da.Prepared {
		t.Helper()
		policy.Through = end
		p, err := a.Collect(ctx, heads[start-1], target(owner), v1Schedule, policy, policy.ReadInstalled)
		check(err)
		return p
	}
	long := freeze(1, 3, 1)
	short := freeze(1, 2, 2)
	tail := freeze(3, 4, 2)
	policy.ReadInstalled = func(context.Context, uint64) ([]byte, error) { return nil, errors.New("retired signed input") }
	var out bytes.Buffer
	check(buildRange(ctx, &out, a, v1Schedule, heads[0], target(3), policy, installed, false))
	dec := json.NewDecoder(&out)
	for _, want := range []da.Prepared{short, tail} {
		var p da.Prepared
		check(dec.Decode(&p))
		if p.ID != want.ID || !p.PreparedAt.Equal(want.PreparedAt) {
			t.Fatal("unexpected frozen task")
		}
	}
	check(a.Close())
	a, err = da.OpenArchive(dir, false)
	check(err)
	for id, want := range map[byte]protocol.Head{1: heads[3], 2: heads[4], 3: heads[4]} {
		end, err := a.CoveredHead(heads[0], target(id), v1Schedule, installed)
		check(err)
		if end != want {
			t.Fatalf("target %d covers H%d", id, end.H)
		}
	}
	check(buildRange(ctx, io.Discard, a, v1Schedule, heads[0], target(3), policy, installed, false))
	// Single-task requests stop at the first intact candidate.
	out.Reset()
	check(buildRange(ctx, &out, a, v1Schedule, heads[0], target(4), policy, func(h uint64) (protocol.Head, error) {
		if h == 4 {
			t.Fatal("--next inspected the suffix")
		}
		return installed(h)
	}, true))
	var first da.Prepared
	check(json.Unmarshal(out.Bytes(), &first))
	if first.ID != long.ID {
		t.Fatal("--next changed local ordering")
	}
}

func TestBuildOptionalRepair(t *testing.T) {
	heads, wires, _ := builderHistory(t)
	target := func(id byte) da.SettlementTarget { return da.SettlementTarget{Instance: common.Hash{id}} }
	installed := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	sourceErr := errors.New("failed to read the installed record")
	for _, tc := range []struct {
		name    string
		next    bool
		failure error
	}{
		{"single batch", true, chainview.ErrSignedRecordUnavailable},
		{"full range", false, chainview.ErrSignedRecordUnavailable},
		{"source failure", false, sourceErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			dir := t.TempDir()
			a, err := da.OpenArchive(dir, false)
			check(err)
			freeze := func(start, end uint64, id byte) da.Prepared {
				t.Helper()
				p, err := a.Collect(ctx, heads[start-1], target(id), v1Schedule,
					da.CollectionPolicy{Through: end, MaxWait: time.Minute},
					func(_ context.Context, h uint64) ([]byte, error) { return wires[h], nil })
				check(err)
				return p
			}
			long := freeze(1, 3, 1)
			short := freeze(1, 2, 2)
			tail := freeze(3, 4, 2)
			check(a.Close())
			// Lose both prefix Blobs, retaining every pinned input for exact repair.
			db, err := pebble.New(dir, 16, 16, "", false)
			check(err)
			for _, p := range []da.Prepared{long, short} {
				check(db.Delete(binary.BigEndian.AppendUint32(append([]byte{'b'}, p.ID[:]...), 0)))
			}
			check(db.Close())
			a, err = da.OpenArchive(dir, false)
			check(err)
			defer func() { _ = a.Close() }()
			var reads []uint64
			policy := da.CollectionPolicy{Through: 4, MaxWait: time.Minute, ReadInstalled: func(_ context.Context, h uint64) ([]byte, error) {
				reads = append(reads, h)
				if h > 2 {
					return nil, fmt.Errorf("signed H%d: %w", h, tc.failure)
				}
				return wires[h], nil
			}}
			var out bytes.Buffer
			build := func(anchor protocol.Head, id byte) error {
				out.Reset()
				reads = nil
				return buildRange(ctx, &out, a, v1Schedule, anchor, target(id), policy, installed, tc.next)
			}
			err = build(heads[0], 3)
			if errors.Is(tc.failure, sourceErr) {
				if !errors.Is(err, sourceErr) || out.Len() != 0 {
					t.Fatal("masked a source failure", err, out.String())
				}
				return
			}
			check(err)
			if !slices.Contains(reads, uint64(3)) || slices.Contains(reads, uint64(4)) {
				t.Fatal("unexpected repair reads", reads)
			}
			want := []da.Prepared{short}
			if !tc.next {
				want = append(want, tail)
			}
			dec := json.NewDecoder(&out)
			for _, original := range want {
				var p da.Prepared
				check(dec.Decode(&p))
				if p.ID != original.ID || !p.PreparedAt.Equal(original.PreparedAt) {
					t.Fatal("changed frozen task", p.ID, original.ID)
				}
			}
			if err := dec.Decode(new(da.Prepared)); !errors.Is(err, io.EOF) {
				t.Fatal("unexpected extra output", err)
			}
			end, err := a.CoveredHead(heads[0], target(3), v1Schedule, installed)
			check(err)
			if end != heads[want[len(want)-1].Manifest.EndHeight] {
				t.Fatal("incorrect selected coverage", end.H)
			}
			// The original selection remains mandatory. A fresh H4 has no
			// alternative either. Both must report unavailable signatures.
			for _, strict := range []struct {
				name   string
				anchor protocol.Head
				owner  byte
				height uint64
			}{
				{"selected repair", heads[0], 1, 3},
				{"fresh record", heads[3], 4, 4},
			} {
				t.Run(strict.name, func(t *testing.T) {
					err := build(strict.anchor, strict.owner)
					if !errors.Is(err, chainview.ErrSignedRecordUnavailable) || !strings.Contains(err.Error(), fmt.Sprintf("H%d", strict.height)) || out.Len() != 0 {
						t.Fatal("missing required signed input", err, out.String())
					}
				})
			}
		})
	}
}
