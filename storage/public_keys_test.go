package storage

import (
	"bytes"
	"crypto/mldsa"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"

	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/protocol"
)

func TestPublicKeyStore(t *testing.T) {
	dir := t.TempDir()
	db, err := pebble.New(dir, 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	network := protocol.NetworkInstanceID{1}
	store := NewPublicKeyStore(db, network)
	const algorithm = protocol.MLDSA65Algorithm
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	pub := key.PublicKey().Bytes()
	id := protocol.ConsensusKeyID(network, algorithm, pub)
	if _, err := store.Get(algorithm, id); !errors.Is(err, ErrPublicKeyUnavailable) {
		t.Fatalf("missing key error %v", err)
	}
	if err := store.Put(algorithm, id, pub); err != nil {
		t.Fatal(err)
	}
	witness, err := protocol.NewKeyRevealSidecar(network, 1, algorithm, pub, []byte{1, 2})
	if err != nil {
		t.Fatal(err)
	}
	const installHeight = 2
	if _, err := ReadArchivedKeyRevealPoP(db, network, witness.Reveal, installHeight); !errors.Is(err, protocol.ErrKeyRevealUnavailable) {
		t.Fatalf("missing PoP: %v", err)
	}
	if err := ArchiveKeyRevealPoP(db, network, witness.Reveal, installHeight, witness.Proof); err != nil {
		t.Fatal(err)
	}
	if err := db.SyncKeyValue(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadArchivedKeyRevealPoP(db, network, witness.Reveal, installHeight-1); !errors.Is(err, protocol.ErrKeyRevealUnavailable) {
		t.Fatalf("unpublished PoP: %v", err)
	}
	bad := bytes.Clone(pub)
	bad[0] ^= 1
	for _, tc := range []struct {
		algorithm uint16
		raw       []byte
	}{
		{algorithm, bad},
		{algorithm, pub[:len(pub)-1]},
		{algorithm + 1, pub},
	} {
		if err := store.Put(tc.algorithm, id, tc.raw); err == nil {
			t.Fatal("stored invalid public key preimage")
		}
	}
	if _, err := NewPublicKeyStore(db, protocol.NetworkInstanceID{2}).Get(algorithm, id); !errors.Is(err, ErrPublicKeyUnavailable) {
		t.Fatalf("read key from a foreign instance: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = pebble.New(dir, 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	store = NewPublicKeyStore(db, network)
	if raw, err := store.Get(algorithm, id); err != nil || !bytes.Equal(raw, pub) {
		t.Fatalf("public key after reopen: %v", err)
	}
	if raw, err := ReadArchivedKeyRevealPoP(db, network, witness.Reveal, installHeight); err != nil || !bytes.Equal(raw, witness.Proof) {
		t.Fatalf("installed PoP after reopen: %v", err)
	}
	if err := ArchiveKeyRevealPoP(db, network, witness.Reveal, installHeight, []byte{3}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadArchivedKeyRevealPoP(db, network, witness.Reveal, installHeight); !errors.Is(err, protocol.ErrKeyRevealUnavailable) {
		t.Fatalf("corrupt PoP: %v", err)
	}
	if _, err := store.Get(algorithm+1, id); !errors.Is(err, ErrPublicKeyUnavailable) {
		t.Fatalf("lookup with the wrong algorithm: %v", err)
	}
	if err := db.Put(publicKeyKey(store.network, id), bad); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(algorithm, id); !errors.Is(err, ErrPublicKeyUnavailable) {
		t.Fatalf("corrupt stored preimage: %v", err)
	}
	if err := store.Put(algorithm, id, pub); err != nil {
		t.Fatal(err)
	}
	if raw, err := store.Get(algorithm, id); err != nil || !bytes.Equal(raw, pub) {
		t.Fatalf("repair with correct preimage: %v", err)
	}
}

func TestReleaseKeyRevealLastUse(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer func() { _ = db.Close() }()
	network := protocol.NetworkInstanceID{1}
	proof := []byte{1, 2}
	commitment, err := protocol.KeyRevealPoPCommitment(proof)
	if err != nil {
		t.Fatal(err)
	}
	ref := protocol.KeyRevealCommitment{Sequence: 1, Algorithm: 1, KeyID: protocol.Hash{3}, PoPCommitment: commitment}
	for _, h := range []uint64{2, 9} {
		if err := ArchiveKeyRevealPoP(db, network, ref, h, proof); err != nil {
			t.Fatal(err)
		}
	}
	want := append([]byte("key-reveal-pop/"), network[:]...)
	want = binary.LittleEndian.AppendUint64(want, 1)
	want = binary.LittleEndian.AppendUint16(want, 1)
	want = append(want, ref.KeyID[:]...)
	want = append(want, commitment[:]...)
	stored, err := db.Get(want)
	if err != nil || !bytes.Equal(stored, append(binary.LittleEndian.AppendUint64(nil, 9), proof...)) {
		t.Fatal("unexpected physical PoP identity or last use", err)
	}
	rows := db.NewBatch()
	defer rows.Close()
	for _, h := range []uint64{2, 8, 10} {
		if n, err := ReleaseKeyRevealPoP(db, rows, network, ref, h); err != nil || n != 0 {
			t.Fatal(n, err)
		}
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	rows.Reset()
	if got, err := ReadArchivedKeyRevealPoP(db, network, ref, 9); err != nil || !bytes.Equal(got, proof) {
		t.Fatal("earlier release lost shared opening", err)
	}
	other := ref
	other.PoPCommitment[0]++
	if n, err := ReleaseKeyRevealPoP(db, rows, network, other, 9); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if n, err := ReleaseKeyRevealPoP(db, rows, network, ref, 9); err != nil || n != 10 {
		t.Fatal(n, err)
	}
	if exists, err := db.Has(keyRevealPoPKey(network, ref)); err != nil || !exists {
		t.Fatal("premature deletion")
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	if exists, err := db.Has(keyRevealPoPKey(network, ref)); err != nil || exists {
		t.Fatal("committed PoP still present", err)
	}
}
