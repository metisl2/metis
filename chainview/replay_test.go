package chainview

import (
	"bytes"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Heights outside the retained history are rejected before any row is read.
func TestReplayInputRange(t *testing.T) {
	base := protocol.Head{H: 5}
	view := New(NewRecords(protocol.Head{H: 10}, nil, &base, nil, common.Hash{}, nil), execution.Chain{}, nil, nil, nil, nil, nil)

	for _, tc := range []struct {
		height uint64
		want   error
	}{{0, ErrNoReplayInput}, {11, ErrUnpublished}} {
		if _, err := view.ReplayInput(t.Context(), tc.height); !errors.Is(err, tc.want) {
			t.Fatalf("height %d: %v", tc.height, err)
		}
	}

	for _, height := range []uint64{1, 5} {
		_, err := view.ReplayInput(t.Context(), height)
		var unavailable rpc.Error
		if !errors.As(err, &unavailable) || unavailable.ErrorCode() != -32001 {
			t.Fatalf("height %d before history base: %v", height, err)
		}
		if _, err := view.ReplayWitnessPart(t.Context(), height, 0, 1); !errors.As(err, &unavailable) {
			t.Fatalf("witness at height %d before history base: %v", height, err)
		}
	}
}

// Parts of a segmented Witness are cut from single stored rows and reassemble it.
func TestReplayWitnessSegments(t *testing.T) {
	db := memorydb.New()
	witness := make([]byte, 2*storage.WitnessSegmentBytes+12345)
	for i := range witness {
		witness[i] = byte(i * 7)
	}
	rows := db.NewBatch()
	if err := storage.PutWitness(rows, 3, witness); err != nil {
		t.Fatal(err)
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	view := New(NewRecords(protocol.Head{H: 10}, nil, nil, db, common.Hash{}, nil), execution.Chain{}, nil, nil, nil, nil, nil)
	got, err := view.replayWitness(t.Context(), 3)
	if err != nil || got.Length != uint64(len(witness)) || got.Hash != crypto.Keccak256Hash(witness) {
		t.Fatalf("witness index %v: %v", got, err)
	}
	const part = 4 << 20
	var joined []byte

	for offset := uint64(0); offset < got.Length; offset += part {
		raw, err := view.ReplayWitnessPart(t.Context(), 3, offset, part)
		if err != nil {
			t.Fatal(err)
		}
		joined = append(joined, raw...)
	}

	if !bytes.Equal(joined, witness) {
		t.Fatal("segmented witness parts differ")
	}
	if _, err := view.ReplayWitnessPart(t.Context(), 3, got.Length, part); !errors.Is(err, ErrWitnessPartSpan) {
		t.Fatalf("part past witness: %v", err)
	}
}

// A Witness whose index is lost and whose first row is one segment is
// incomplete unless that row is the whole Witness; a missing segment is
// missing history too.
func TestReplayWitnessIncomplete(t *testing.T) {
	viewOf := func(db *memorydb.Database) *View {
		return New(NewRecords(protocol.Head{H: 10}, nil, nil, db, common.Hash{}, nil), execution.Chain{}, nil, nil, nil, nil, nil)
	}
	missing := func(t *testing.T, err error) {
		t.Helper()
		var unavailable rpc.Error
		if !errors.As(err, &unavailable) || unavailable.ErrorCode() != -32001 {
			t.Fatalf("not missing history: %v", err)
		}
	}
	store := func(t *testing.T, h uint64, raw []byte) *memorydb.Database {
		t.Helper()
		db := memorydb.New()
		rows := db.NewBatch()
		if err := storage.PutWitness(rows, h, raw); err != nil {
			t.Fatal(err)
		}
		if err := rows.Write(); err != nil {
			t.Fatal(err)
		}
		return db
	}

	t.Run("index lost", func(t *testing.T) {
		// A whole Witness of three segments: the first row alone declares a
		// list longer than itself.
		row, err := rlp.EncodeToBytes([][]byte{make([]byte, 2*storage.WitnessSegmentBytes)})
		if err != nil {
			t.Fatal(err)
		}
		db := store(t, 3, row)
		if err := db.Delete(append(storage.WitnessKey(3), 'i')); err != nil {
			t.Fatal(err)
		}
		view := viewOf(db)
		_, err = view.replayWitness(t.Context(), 3)
		missing(t, err)
		_, err = view.ReplayWitnessPart(t.Context(), 3, 0, 16)
		missing(t, err)
	})

	t.Run("segment gone", func(t *testing.T) {
		db := store(t, 3, make([]byte, storage.WitnessSegmentBytes+7))
		if err := db.Delete(storage.WitnessKey(3)); err != nil {
			t.Fatal(err)
		}
		_, err := viewOf(db).ReplayWitnessPart(t.Context(), 3, 0, 16)
		missing(t, err)
	})

	t.Run("empty row", func(t *testing.T) {
		db := memorydb.New()
		if err := db.Put(storage.WitnessKey(3), []byte{}); err != nil {
			t.Fatal(err)
		}
		_, err := viewOf(db).replayWitness(t.Context(), 3)
		missing(t, err)
	})

	t.Run("not a list", func(t *testing.T) {
		db := memorydb.New()
		if err := db.Put(storage.WitnessKey(3), []byte{0x80}); err != nil {
			t.Fatal(err)
		}
		_, err := viewOf(db).replayWitness(t.Context(), 3)
		if !errors.Is(err, rlp.ErrExpectedList) {
			t.Fatalf("row that is not a list: %v", err)
		}
	})

	t.Run("trailing bytes", func(t *testing.T) {
		row, err := rlp.EncodeToBytes([][]byte{{1}})
		if err != nil {
			t.Fatal(err)
		}
		row = append(row, 0x00)
		db := memorydb.New()
		if err := db.Put(storage.WitnessKey(3), row); err != nil {
			t.Fatal(err)
		}
		_, err = viewOf(db).replayWitness(t.Context(), 3)
		if err == nil {
			t.Fatal("row with trailing bytes is a Witness")
		}
		if _, unavailable := errors.AsType[rpc.Error](err); unavailable {
			t.Fatalf("trailing bytes reported as unavailable history: %v", err)
		}
	})

	t.Run("one segment whole", func(t *testing.T) {
		row, err := rlp.EncodeToBytes([][]byte{make([]byte, storage.WitnessSegmentBytes-8)})
		if err != nil {
			t.Fatal(err)
		}
		if len(row) != storage.WitnessSegmentBytes {
			t.Fatalf("row is %d bytes", len(row))
		}
		got, err := viewOf(store(t, 3, row)).replayWitness(t.Context(), 3)
		if err != nil || got.Length != uint64(len(row)) || got.Hash != crypto.Keccak256Hash(row) {
			t.Fatalf("single-row witness %v: %v", got, err)
		}
	})
}
