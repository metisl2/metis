package storage

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"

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
			raw, err := ReadSignedRecord(db, height)
			if !native {
				if !errors.Is(err, ErrSignedRecordUnavailable) {
					t.Fatal("accepted history supplied native evidence", err)
				}
				return
			}
			if err != nil || !bytes.Equal(raw, original) {
				t.Fatal("signed wire reconstruction mismatch", err)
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
}

func TestWalkUnsignedHeights(t *testing.T) {
	t.Parallel()
	db := rawdb.NewMemoryDatabase()
	defer func() { _ = db.Close() }()
	for _, h := range []uint64{1, 4, 5, 7, 10} {
		if err := db.Put(SignatureSidecarKey(h), []byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	// H3 and H6 have no references at all. Multiple references at H8
	// must not cause repeated checks. H10 is prepared beyond the head.
	for _, key := range [][]byte{AuthenticatedReplayKey(2), SignatureReplayKey(8), FinalizedReplayKey(8)} {
		if err := db.Put(key, []byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name           string
		after, through uint64
		want           []uint64
	}{
		{"genesis", 0, 9, []uint64{2, 3, 6, 8, 9}},
		{"snapshot", 3, 8, []uint64{6, 8}},
		{"signed", 3, 5, nil},
		{"at snapshot", 3, 3, nil},
		{"no remaining sidecar", 10, 12, []uint64{11, 12}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []uint64
			err := WalkUnsignedHeights(t.Context(), db, tc.after, tc.through, func(h uint64) error {
				got = append(got, h)
				return nil
			})
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatal("unsigned heights", got, "want", tc.want, err)
			}
		})
	}
}

// A frozen publication may cover only part of the most recent CL-only
// interval. Never replace that observation with an older candidate.
func TestReplayCandidateCoverage(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer func() { _ = db.Close() }()
	index := func(height, slot uint64, published bool) {
		t.Helper()
		batch := db.NewBatch()
		defer batch.Close()
		if err := IndexReplayCandidate(db, batch, slot, height, published); err != nil {
			t.Fatal(err)
		}
		if err := batch.Write(); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Put(ArchiveSourceKey(2), []byte("history")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("history"), []byte("opening")); err != nil {
		t.Fatal(err)
	}
	index(2, 48, false)
	index(3, 44, false)
	index(4, 44, true)
	if got, err := ReplayCandidate(db, 44); err != nil || string(got) != "opening" {
		t.Fatal("early publication lost the newer endpoint", err)
	}
	index(5, 48, true)
	if exists, err := db.Has([]byte(replayCandidateKey)); err != nil || exists {
		t.Fatal("published interval still has a candidate reference", err)
	}
	if got, err := ReadArchiveSource(db, 2); err != nil || string(got) != "opening" {
		t.Fatal("publication removed the original replay opening", err)
	}
}
