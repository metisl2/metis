package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/protocol"
)

func TestCanonicalHistoryStorage(t *testing.T) {
	original, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(original)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := record.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := protocol.MarshalSSZ(&replay)
	if err != nil {
		t.Fatal(err)
	}
	height := record.Header.Height
	expected := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_REPLAY_RECORD_V1")),
		binary.BigEndian.AppendUint64(nil, height), binary.BigEndian.AppendUint32(nil, uint32(len(canonical))), canonical)
	for _, native := range []bool{true, false} {
		name := "accepted"
		if native {
			name = "native"
		}
		t.Run(name, func(t *testing.T) {
			db := rawdb.NewMemoryDatabase()
			defer func() { _ = db.Close() }()
			batch := db.NewBatch()
			defer batch.Close()
			var signed *protocol.Record
			network := protocol.NetworkInstanceID(replay.BuildContext().NetworkInstanceID)
			if native {
				signed = record
				store := NewPublicKeyStore(db, network)
				for _, key := range record.SignerKeys {
					if err := store.Put(key.Algorithm, key.ID(network), key.PublicKey); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := StoreReplay(batch, &replay, signed); err != nil {
				t.Fatal(err)
			}
			if err := batch.Write(); err != nil {
				t.Fatal(err)
			}
			saved, err := db.Get(ReplayKey(height))
			if err != nil || !bytes.Equal(saved, canonical) {
				t.Fatal("canonical replay mismatch", err)
			}
			loaded, digest, err := LoadReplay(db, height)
			if err != nil || digest != expected || !replay.EqualInputs(loaded) {
				t.Fatalf("replay identity %x: %v", digest, err)
			}
			if err := CheckInstalledReplay(db, loaded); err == nil {
				t.Fatal("unpublished replay treated as committed")
			}
			obligations, err := replay.Obligations()
			if err != nil {
				t.Fatal(err)
			}
			id := obligations.BlockID()
			if err := db.Put(CommitKey(height), id[:]); err != nil {
				t.Fatal(err)
			}
			if err := CheckInstalledReplay(db, loaded); err != nil {
				t.Fatal(err)
			}
			changed := *loaded
			changed.Header.Time++
			if err := CheckInstalledReplay(db, &changed); err == nil {
				t.Fatal("changed header opened an installed BlockID")
			}
			changed = *loaded
			a, ok := changed.Auction()
			if !ok {
				t.Fatal("expected an auction-backed normal")
			}
			a.Selection.AuctionID[0] ^= 1
			changed.ResultBody, err = a.Body()
			if err != nil {
				t.Fatal(err)
			}
			if err := CheckInstalledReplay(db, &changed); err == nil {
				t.Fatal("changed body opened an installed header")
			}
			if err := db.Put(ReplayKey(height+1), canonical); err != nil {
				t.Fatal(err)
			}
			if _, _, err := LoadReplay(db, height+1); err == nil {
				t.Fatal("accepted replay under wrong height")
			}
			raw, err := ReadSignedRecord(db, height)
			if !native {
				if !errors.Is(err, ErrSignedRecordUnavailable) {
					t.Fatal("accepted history supplied native evidence", err)
				}
				ref, err := db.Get(AuthenticatedReplayKey(height))
				if err != nil || !bytes.Equal(ref, expected[:]) {
					t.Fatal("missing unsigned record binding", err)
				}
				return
			}
			if err != nil || !bytes.Equal(raw, original) {
				t.Fatal("signed wire reconstruction mismatch", err)
			}
			if _, err := LoadSignedRecord(db, loaded, common.Hash{1}); err == nil {
				t.Fatal("accepted a substituted record hash")
			}
			key := record.SignerKeys[0]
			if err := db.Delete(publicKeyKey(network, key.ID(network))); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadSignedRecord(db, height); !errors.Is(err, ErrPublicKeyUnavailable) || !errors.Is(err, ErrSignedRecordUnavailable) {
				t.Fatal("expected missing role opening", err)
			}
			header, err := ReadSignedHeader(db, height)
			if err != nil || header.Header != record.Header || !bytes.Equal(header.Signature, record.Signature) {
				t.Fatal("header depends on detached role opening", err)
			}
			saved[len(saved)-1] ^= 1
			if err := db.Put(ReplayKey(height), saved); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadSignedHeader(db, height); err == nil {
				t.Fatal("substituted replay opened retained sidecar")
			}
		})
	}

	for _, tc := range []struct {
		name   string
		step   int
		inline bool
	}{
		{"TestRejectedKeyRevealReplay", 1, false},
		{"TestInvalidKeyReveal", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := testarchive.Records(t, "../spec/testvectors/requests/"+tc.name+".json")[tc.step]
			record, err := protocol.DecodeRecord(original)
			if err != nil || len(record.KeyRevealWitnesses) < 2 {
				t.Fatal("expected multiple openings", err)
			}
			replay, err := record.ReplayInputs()
			if err != nil {
				t.Fatal(err)
			}
			db := rawdb.NewMemoryDatabase()
			defer func() { _ = db.Close() }()
			network := protocol.NetworkInstanceID(replay.BuildContext().NetworkInstanceID)
			keys := NewPublicKeyStore(db, network)
			for _, key := range record.SignerKeys {
				if err := keys.Put(key.Algorithm, key.ID(network), key.PublicKey); err != nil {
					t.Fatal(err)
				}
			}
			h := record.Header.Height
			batch := db.NewBatch()
			defer batch.Close()
			if err := StoreReplay(batch, &replay, record); err != nil {
				t.Fatal(err)
			}
			for _, s := range record.KeyRevealWitnesses {
				if ok, err := db.Has(keyRevealPoPKey(network, s.Reveal)); ok || err != nil {
					t.Fatal("PoP before batch write", err)
				}
			}
			if err := batch.Write(); err != nil {
				t.Fatal(err)
			}
			raw, err := db.Get(SignatureSidecarKey(h))
			var side storedSignatures
			if err != nil || protocol.UnmarshalSSZ(&side, raw) != nil {
				t.Fatal("invalid signature storage", err)
			}
			want := 0
			if tc.inline {
				want = len(record.KeyRevealWitnesses)
			}
			if len(side.Sidecar.KeyRevealWitnesses) != want {
				t.Fatal("unexpected number of inline openings")
			}
			for i, s := range record.KeyRevealWitnesses {
				pub, err := readOptional(db, publicKeyKey(network, s.Reveal.KeyID))
				if err != nil {
					t.Fatal(err)
				}
				pop, err := readOptional(db, keyRevealPoPKey(network, s.Reveal))
				if err != nil {
					t.Fatal(err)
				}
				if tc.inline {
					if pub != nil || pop != nil || !s.Equal(side.Sidecar.KeyRevealWitnesses[i]) {
						t.Fatal("fault opening escaped its sidecar", i)
					}
				} else if !bytes.Equal(pub, s.PublicKey) || !bytes.Equal(pop, append(binary.LittleEndian.AppendUint64(nil, h), s.Proof...)) {
					t.Fatal("missing detached opening", i)
				}
			}
			got, err := ReadSignedRecord(db, h)
			if err != nil || !bytes.Equal(got, original) {
				t.Fatal("signed carrier changed", err)
			}
			if tc.inline {
				w := side.Sidecar.KeyRevealWitnesses
				w[0], w[1] = w[1], w[0]
				bad, err := protocol.MarshalSSZ(&side)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Put(SignatureSidecarKey(h), bad); err != nil {
					t.Fatal(err)
				}
			} else if err := db.Delete(keyRevealPoPKey(network, record.KeyRevealWitnesses[0].Reveal)); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadSignedRecord(db, h); !errors.Is(err, protocol.ErrKeyRevealUnavailable) {
				t.Fatal("accepted incomplete or reordered witnesses", err)
			}
			if _, err := ReadSignedHeader(db, h); err != nil {
				t.Fatal("signature header depends on reveal openings", err)
			}
		})
	}
}

func BenchmarkReplaySeparationStorage(b *testing.B) {
	for _, tc := range []struct {
		name  string
		index int
	}{{"TestMaximumEvidenceRecord", 3}, {"TestInvalidTransactionReveal", 1}, {"TestConsecutiveKeyRotations", 1}} {
		b.Run(tc.name, func(b *testing.B) {
			raw := testarchive.Records(b, "../spec/testvectors/requests/"+tc.name+".json")[tc.index]
			r, err := protocol.DecodeRecord(raw)
			if err != nil {
				b.Fatal(err)
			}
			f, err := r.ReplayInputs()
			if err != nil {
				b.Fatal(err)
			}
			db := rawdb.NewMemoryDatabase()
			defer func() { _ = db.Close() }()
			if err := StoreReplay(db, &f, nil); err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(len(r.OriginalInput)))
			var got *protocol.ReplayRecord
			for b.Loop() {
				got, _, err = LoadReplay(db, r.Header.Height)
			}
			if err != nil || !f.EqualInputs(got) {
				b.Fatal(err)
			}
		})
	}
}
