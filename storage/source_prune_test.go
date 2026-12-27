package storage

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
)

func TestReleaseSourceHistory(t *testing.T) {
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	g, a, b, later := common.Hash{1}, common.Hash{2}, common.Hash{3}, common.Hash{4}
	direct, staged := []byte("A to B"), []byte("G to B")
	proof := ReplaySourceKey(a, b)
	if err := db.Put(proof, direct); err != nil {
		t.Fatal(err)
	}
	if err := StoreSource(db, g, b, b, []byte("anchor B"), staged); err != nil {
		t.Fatal(err)
	}
	rows := db.NewBatch()
	defer rows.Close()
	if err := CarryObservedSource(db, rows, g, a, b); err != nil {
		t.Fatal(err)
	}
	if err := IndexPublishedReplaySource(rows, a, b, 48); err != nil {
		t.Fatal(err)
	}
	var uses []SourceUse
	for _, h := range []uint64{101, 102, 103} {
		if err := LinkReplaySource(rows, h, a, b); err != nil {
			t.Fatal(err)
		}
		uses = append(uses, SourceUse{Height: h, Parent: a, Plan: b, Slot: 48})
	}
	if err := IndexReplayEndpoint(db, rows, 48, 101); err != nil {
		t.Fatal(err)
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	check := func(key []byte, want []byte) {
		t.Helper()
		got, err := readOptional(db, key)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("key %q: %x, want %x (%v)", key, got, want, err)
		}
	}
	stage := func(set []SourceUse, live common.Hash, preserve, commit bool) SourceRelease {
		t.Helper()
		rows.Reset()
		got, err := ReleaseSourceHistory(t.Context(), db, rows, set, live, preserve)
		if err != nil {
			t.Fatal(err)
		}
		if commit {
			if err := rows.Write(); err != nil {
				t.Fatal(err)
			}
		}
		return got
	}
	// A damaged reverse association cannot authorize retiring a height.
	if err := db.Delete(sourceOwnerKey(101, a, b)); err != nil {
		t.Fatal(err)
	}
	rows.Reset()
	if _, err := ReleaseSourceHistory(t.Context(), db, rows, uses[:1], a, false); err == nil {
		t.Fatal("missing source owner accepted")
	}
	check(ArchiveSourceKey(101), proof)
	if err := LinkReplaySource(db, 101, a, b); err != nil {
		t.Fatal(err)
	}
	// An old program cannot release a single link, even when it is the
	// only outstanding owner. An abandoned batch leaves the old state.
	for _, preserve := range []bool{true, false} {
		out := stage(uses, b, preserve, preserve)
		if preserve && (out.Released != 0 || out.Bytes != 0 || out.Retained != 2) {
			t.Fatal("native-only program released material", out)
		}
		for _, u := range uses {
			check(ArchiveSourceKey(u.Height), proof)
		}
		check(proof, direct)
		check(SourceWitnessKey(g, b), staged)
	}
	out := stage(uses[:2], a, false, true)
	if out.Released != 0 || out.Bytes != 0 || out.Retained != 2 || len(out.Deferred) != 0 {
		t.Fatal("unaccepted H103 lost shared proof", out)
	}
	if ok, err := db.Has(sourceOwnerKey(103, a, b)); err != nil || !ok {
		t.Fatal("lost sibling owner", err)
	}
	check(ArchiveSourceKey(101), nil)
	check(ArchiveSourceKey(102), nil)
	check(ArchiveSourceKey(103), proof)
	check(proof, direct)
	check(SourceWitnessKey(g, b), staged)
	interval, err := PublishedSource(db, 40)
	if err != nil || !bytes.Equal(interval.History, direct) {
		t.Fatal("publication slot lost its active proof", err)
	}
	// Once the last height is retired, a carried proposal still belongs to
	// the collector. A retry after proposal replacement can reclaim it.
	out = stage(uses[2:], a, false, true)
	if out.Released != 1 || out.Bytes != uint64(len(direct)) || out.Retained != 1 || !slices.Equal(out.Deferred, []uint64{103}) {
		t.Fatal("staged cross-parent reference mishandled", out)
	}
	check(proof, nil)
	check(ArchiveSourceKey(103), nil)
	for _, use := range uses {
		if ok, err := db.Has(sourceOwnerKey(use.Height, a, b)); err != nil || ok {
			t.Fatal("retired height still owns a proof", use.Height, err)
		}
	}
	check(SourceWitnessKey(g, b), staged)
	if _, err := PublishedSource(db, 40); !errors.Is(err, ErrPublishedSourceMissing) {
		t.Fatal("published locator outlived direct proof", err)
	}
	raw, carried, err := ReadSourceHistory(db, a, b)
	if err != nil || !carried || !bytes.Equal(raw, staged) {
		t.Fatal("active carried candidate unavailable", err)
	}
	retry := uses[2]
	retry.Deferred = true
	ref := sourceRefKey(a, b)
	if err := db.Delete(ref); err != nil {
		t.Fatal(err)
	}
	rows.Reset()
	if _, err := ReleaseSourceHistory(t.Context(), db, rows, []SourceUse{retry}, a, false); err == nil {
		t.Fatal("missing deferred owner was silently forgotten")
	}
	check(SourceWitnessKey(g, b), staged)
	if err := db.Put(ref, SourceWitnessKey(g, b)); err != nil {
		t.Fatal(err)
	}
	if out = stage([]SourceUse{retry}, a, false, true); out.Released != 0 || out.Retained != 1 || out.Bytes != 0 {
		t.Fatal("retry double-counted release", out)
	}
	if err := StoreSource(db, a, later, later, []byte("anchor C"), []byte("A to C")); err != nil {
		t.Fatal(err)
	}
	out = stage([]SourceUse{retry}, a, false, true)
	if out.Released != 1 || out.Bytes != uint64(len(staged)) || out.Retained != 0 || len(out.Deferred) != 0 {
		t.Fatal("orphaned active interval", out)
	}
	for _, key := range [][]byte{SourceWitnessKey(g, b), sourceRefKey(a, b), sourceRefKey(g, b), observedSourceKey(g)} {
		check(key, nil)
	}
	check(observedSourceKey(a), later[:])
	check(SourceInputKey(b), []byte("anchor B"))
	check(SourceWitnessKey(a, later), []byte("A to C"))
	if first, err := CheckReplayEndpoint(db, 48, 103); err != nil || first != 101 {
		t.Fatal("lost authenticated B endpoint", first, err)
	}
	if out = stage([]SourceUse{retry}, a, false, true); out.Released != 0 || out.Bytes != 0 {
		t.Fatal("absent proof treated as release", out)
	}
	rows.Reset()
	if _, err := ReleaseSourceHistory(t.Context(), db, rows, uses, a, false); err == nil {
		t.Fatal("accepted stale height without direct reference")
	}
}

func TestSnapshotSourceRetained(t *testing.T) {
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	parent, child := common.Hash{1}, common.Hash{2}
	source := []byte("snapshot proof")
	if err := StoreSource(db, parent, child, child, []byte("anchor"), source); err != nil {
		t.Fatal(err)
	}
	rows := db.NewBatch()
	defer rows.Close()
	if err := IndexPublishedSource(db, rows, parent, child, 40); err != nil {
		t.Fatal(err)
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	rows.Reset()
	uses := []SourceUse{{Height: 1, Slot: 40, Parent: parent, Plan: child, Deferred: true}}
	got, err := ReleaseSourceHistory(t.Context(), db, rows, uses, child, false)
	if err != nil || got.Released != 0 || got.Retained != 1 || got.Bytes != 0 {
		t.Fatal("snapshot lost independent owner", got, err)
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	stored, err := PublishedSource(db, 32)
	if err != nil || !bytes.Equal(stored.History, source) {
		t.Fatal("snapshot coverage lost", err)
	}
}
