package storage

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/protocol"
)

func TestReplaySourceReferences(t *testing.T) {
	dir := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/source-history.tar.gz", dir)
	v, err := jsonfile.Read[struct {
		Anchors []struct {
			Root common.Hash
			SSZ  hexutil.Bytes
		}
	}]("../spec/testvectors/da/anchor.json")
	if err != nil || len(v.Anchors) != 3 {
		t.Fatal("expected three source anchors", err)
	}
	db := rawdb.NewMemoryDatabase()
	defer func() { _ = db.Close() }()
	for j, index := range []int{1, 2, 2, 2, 2} {
		h := uint64(j + 1)
		parent := v.Anchors[[]int{0, 1, 1, 1, 2}[j]].Root
		candidate := v.Anchors[index]
		raw, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%d.ssz", h)))
		if err != nil {
			t.Fatal(err)
		}
		signed, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := signed.PublicReplay()
		if err != nil || replay.Body().BuildContext().PublicationPlan != candidate.Root {
			t.Fatal(h, err)
		}
		input := candidate.SSZ
		if h == 5 {
			if err := StoreReplaySource(db, &replay, parent, input, true); err == nil {
				t.Fatal("accepted extra INHERIT bytes")
			}
			input = nil
		} else if err := StoreReplaySource(db, &replay, parent, nil, true); err == nil {
			t.Fatal("accepted missing UPDATE preimage")
		}
		// Installing only the preimage must not create a witness reference,
		// even when a previous retry already supplied the shared witness.
		if err := StoreReplaySource(db, &replay, parent, input, false); err != nil {
			t.Fatal(h, err)
		}
		value, err := db.Get(append([]byte("l1-input/"), candidate.Root[:]...))
		if err != nil || !bytes.Equal(value, candidate.SSZ) {
			t.Fatal(h, "lost candidate", err)
		}
		refKey := binary.BigEndian.AppendUint64([]byte("record-source/"), h)
		if ok, err := db.Has(refKey); err != nil || ok {
			t.Fatal(h, "unexpected source reference", err)
		}
		if h == 5 {
			continue
		}
		witness, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%d.history.json", index)))
		if err != nil {
			t.Fatal(err)
		}
		ref := append(append([]byte("replay-source/"), parent[:]...), candidate.Root[:]...)
		if h <= 2 {
			if err := db.Put(ref, witness); err != nil {
				t.Fatal(err)
			}
		}
		if err := StoreReplaySource(db, &replay, parent, input, true); err != nil {
			t.Fatal(h, err)
		}
		got, err := db.Get(refKey)
		if err != nil || !bytes.Equal(got, ref) {
			t.Fatal(h, "incorrect source reference", err)
		}
		opened, err := ReadArchiveSource(db, h)
		if err != nil || !bytes.Equal(opened, witness) {
			t.Fatal(h, "incorrect shared witness", err)
		}
	}
	if err := db.Put(ArchiveSourceKey(3), SourceInputKey(v.Anchors[2].Root)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadArchiveSource(db, 3); err == nil {
		t.Fatal("preimage masqueraded as a history witness")
	}
}

func TestReplayEndpointVisibility(t *testing.T) {
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// H2 remains visible to its own reader while H3-H4 are staged.
	for i, slot := range []uint64{40, 48, 48, 48, 80} {
		if err := IndexReplayEndpoint(db, db, slot, uint64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	for _, sample := range []struct {
		parent, slot, head uint64
		heights            []uint64
	}{
		{48, 48, 2, []uint64{2}},
		{48, 48, 5, []uint64{2}},
		{40, 72, 5, []uint64{5, 2, 1}},
		{40, 72, 2, []uint64{2, 1}},
		{16, 80, 5, []uint64{5, 2, 1}},
		{56, 56, 5, []uint64{5, 2}},
	} {
		var heights []uint64
		err := VisitReplayEndpoints(db, sample.parent, sample.slot, sample.head, func(_, h, earliest uint64) error {
			if earliest != h {
				t.Fatalf("unexpected overlap at H%d", h)
			}
			heights = append(heights, h)
			return nil
		})
		if err != nil || !slices.Equal(heights, sample.heights) {
			t.Fatalf("%+v: visited %v, err %v", sample, heights, err)
		}
	}
	if first, err := CheckReplayEndpoint(db, 48, 4); err != nil || first != 2 {
		t.Fatal("wrong first retry height", first, err)
	}
	if _, err := CheckReplayEndpoint(db, 48, 1); err == nil {
		t.Fatal("future slot locator used before its first occurrence")
	}
	if err := db.Put(binary.BigEndian.AppendUint64([]byte(replayEndpointPrefix), 48), []byte{2}); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckReplayEndpoint(db, 48, 4); err == nil {
		t.Fatal("malformed endpoint locator accepted")
	}
}

func TestReplaySourceReferenceWindow(t *testing.T) {
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	parent, other := common.Hash{1}, common.Hash{2}
	// H4 is the first occurrence of an endpoint whose direct link was
	// retired. H1 belongs to an older parent. H7 is still being installed.
	for h, p := range map[uint64]common.Hash{1: other, 2: parent, 3: parent, 5: parent, 6: other, 7: other} {
		if err := db.Put(ArchiveSourceKey(h), ReplaySourceKey(p, common.Hash{byte(h)})); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		base, earliest, head, stop uint64
		want                       []uint64
	}{
		{0, 2, 6, 0, []uint64{2, 3, 5, 6}},
		{2, 2, 5, 0, []uint64{3, 5}},
		{3, 2, 4, 0, nil},
		{0, 3, 6, 3, []uint64{3}},
		{0, 2, 6, 5, []uint64{2, 3, 5}},
		{0, 1, 6, 0, []uint64{1, 2, 3, 5, 6}},
	} {
		var heights []uint64
		err := VisitReplaySourceRefs(db, tc.base, tc.earliest, tc.head, func(h uint64, from, plan common.Hash) (bool, error) {
			if (h > 1 && h < 6) != (from == parent) || plan != (common.Hash{byte(h)}) {
				t.Fatal("wrong reference", h)
			}
			heights = append(heights, h)
			return h == tc.stop, nil
		})
		if err != nil || !slices.Equal(heights, tc.want) {
			t.Fatalf("%+v: visited %v, err %v", tc, heights, err)
		}
	}
}

func TestReplayEndpointOverlap(t *testing.T) {
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// A longer outstanding proposal can precede several shorter ones.
	// The next higher slot can itself point back to an even earlier one.
	for i, slot := range []uint64{40, 80, 64, 48, 56, 80, 96} {
		if err := IndexReplayEndpoint(db, db, slot, uint64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ slot, at, earliest uint64 }{
		{40, 1, 1}, {48, 4, 2}, {56, 5, 2}, {64, 3, 2}, {80, 2, 2}, {96, 7, 7},
	} {
		var seen bool
		err := VisitReplayEndpoints(db, tc.slot, tc.slot, 7, func(slot, h, earliest uint64) error {
			if seen || slot != tc.slot || h != tc.at || earliest != tc.earliest {
				t.Fatalf("slot %d: H%d, earliest H%d, expected %+v", slot, h, earliest, tc)
			}
			seen = true
			return nil
		})
		if err != nil || !seen {
			t.Fatal(tc, err)
		}
	}
	for _, bad := range []uint64{0, 1, 3, 4, 5} {
		key := binary.BigEndian.AppendUint64([]byte(replayEndpointPrefix), 48)
		if err := db.Put(key, binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, 4), bad)); err != nil {
			t.Fatal(err)
		}
		if _, err := CheckReplayEndpoint(db, 48, 5); err == nil {
			t.Fatal("accepted invalid overlap", bad)
		}
	}
}
