package storage

import (
	"bytes"
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestWitnessArchiveSegments(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer func() { _ = db.Close() }()
	raw := bytes.Repeat([]byte{0xa7}, WitnessSegmentBytes+23)
	rows := db.NewBatch()
	for height := uint64(1); height <= 2; height++ {
		if err := PutWitness(rows, height, raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	index, err := ReadWitnessIndex(db, 1)
	if err != nil || index.Hash != crypto.Keccak256Hash(raw) || index.Length != uint64(len(raw)) {
		t.Fatal(index, err)
	}
	last, err := ReadWitnessPart(db, 1, 1)
	if err != nil || len(last) != 23 {
		t.Fatal("tail", len(last), err)
	}
	if w, err := ReadWitness(context.Background(), db, 1); err != nil || !bytes.Equal(w, raw) {
		t.Fatal("reassembly", err)
	}
	last[1] ^= 1
	if err := db.Put(witnessPartKey(1, 1), last); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadWitness(context.Background(), db, 1); err == nil {
		t.Fatal("corrupt archive accepted")
	}
	if err := PruneWitnesses(db, 1, 1, nil); err != nil {
		t.Fatal(err)
	}
	for _, key := range [][]byte{WitnessKey(1), append(WitnessKey(1), 'i'), witnessPartKey(1, 1)} {
		if ok, err := db.Has(key); ok || err != nil {
			t.Fatal("pruned row remains", key, err)
		}
	}
	if w, err := ReadWitness(context.Background(), db, 2); err != nil || !bytes.Equal(w, raw) {
		t.Fatal("neighbor", err)
	}
	replacement := db.NewBatch()
	defer replacement.Close()
	if err := ReplaceWitness(replacement, 2, raw[:23]); err != nil {
		t.Fatal(err)
	}
	if err := replacement.Write(); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadWitness(t.Context(), db, 2); err != nil || !bytes.Equal(got, raw[:23]) {
		t.Fatal("short replacement", err)
	}
	if ok, err := db.Has(witnessPartKey(2, 1)); ok || err != nil {
		t.Fatal("obsolete segment after replacement", err)
	}
}
