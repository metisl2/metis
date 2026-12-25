package chainview

import (
	"bytes"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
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
