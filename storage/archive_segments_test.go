package storage

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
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
}

type boundedConflictStore struct {
	ethdb.KeyValueStore
	interrupt bool
	writes    int
}

func (db *boundedConflictStore) Put(key, value []byte) error {
	if len(value) > 8<<20 {
		return errors.New("oversized conflict write")
	}
	db.writes++
	if db.interrupt && db.writes == 2 {
		return errors.New("interrupted page")
	}
	return db.KeyValueStore.Put(key, value)
}

func TestConflictEvidencePages(t *testing.T) {
	for _, size := range []int{37, 8 << 20, 16 << 20, (16 << 20) + 7} {
		db := &boundedConflictStore{KeyValueStore: rawdb.NewMemoryDatabase()}
		raw := bytes.Repeat([]byte{0x5a}, size)
		raw[size-1]++
		if size > 8<<20 {
			db.interrupt = true
			if err := StoreConflictEvidence(db, raw); err == nil || db.writes != 2 {
				t.Fatal("expected interruption on second page", err)
			}
			if ok, err := HasConflictEvidence(db); err != nil || ok {
				t.Fatal("incomplete evidence published", err)
			}
			db.interrupt = false
		}
		if err := StoreConflictEvidence(db, raw); err != nil {
			t.Fatal(err)
		}
		if ok, err := HasConflictEvidence(db); err != nil || !ok {
			t.Fatal("missing durable halt", err)
		}
		got, err := ReadConflictEvidence(db)
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("evidence differs for %d bytes: %v", size, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
