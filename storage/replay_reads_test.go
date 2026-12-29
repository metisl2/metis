package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/protocol"
)

type replayReads struct {
	ethdb.KeyValueReader
	events []string
	fail   string
	cause  error
}

func (r *replayReads) read(op string, key []byte) error {
	event := op + string(key)
	r.events = append(r.events, event)
	if event == r.fail {
		return r.cause
	}
	return nil
}
func (r *replayReads) Has(key []byte) (bool, error) {
	if err := r.read("has ", key); err != nil {
		return false, err
	}
	return r.KeyValueReader.Has(key)
}
func (r *replayReads) Get(key []byte) ([]byte, error) {
	if err := r.read("get ", key); err != nil {
		return nil, err
	}
	return r.KeyValueReader.Get(key)
}

func TestReplayReads(t *testing.T) {
	if _, err := (ReplayRow{}).RequireNative(); err == nil || errors.Is(err, protocol.ErrMissingCandidate) {
		t.Fatal("zero row treated as a stored penalty", err)
	}
	dir := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/consensus-history.tar.gz", dir, "1.ssz", "2.ssz", "3.ssz")
	for _, name := range []string{"normal", "absence", "invalid", "approved"} {
		t.Run(name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			file := "3.ssz"
			switch name {
			case "normal":
				file = "1.ssz"
			case "absence":
				file = "2.ssz"
			}
			raw, err := os.ReadFile(filepath.Join(dir, file))
			check(err)
			signed, err := protocol.DecodeRecord(raw)
			check(err)
			f, err := signed.NativeReplay()
			check(err)
			h := signed.Header.Height
			db := rawdb.NewMemoryDatabase()
			defer func() { check(db.Close()) }()
			network := protocol.NetworkInstanceID(signed.Header.NetworkInstanceID)
			store := NewPublicKeyStore(db, network)
			for _, key := range signed.SignerKeys {
				check(store.Put(key.Algorithm, key.ID(network), key.PublicKey))
			}
			check(StoreNativeReplay(db, f, signed))
			marked := name == "approved"
			if marked {
				check(db.Put(MissingCandidateKey(h), []byte{1}))
				// A stale or damaged private row cannot override explicit absence.
				check(db.Put(InvalidCandidateKey(h), []byte{0}))
			}
			reader := &replayReads{KeyValueReader: db, cause: errors.New("read interrupted")}
			want := []string{"get " + string(ReplayKey(h))}
			assertReads := func(expected ...string) {
				t.Helper()
				if !slices.Equal(reader.events, expected) {
					t.Fatalf("reads %q, want %q", reader.events, expected)
				}
				reader.events = nil
			}
			p, err := LoadPublicReplay(reader, h)
			check(err)
			if !p.Equal(f.Public()) {
				t.Fatal("public projection changed")
			}
			assertReads(want...)
			side := SignatureSidecarKey(h)
			header, err := ReadSignedHeader(reader, h)
			check(err)
			if header.Header != signed.Header || !bytes.Equal(header.Signature, signed.Signature) {
				t.Fatal("changed signed header")
			}
			assertReads(want[0], "has "+string(side), "get "+string(side))
			if name == "invalid" || marked {
				want = append(want, "has "+string(MissingCandidateKey(h)))
			}
			if name == "invalid" {
				want = append(want, "get "+string(InvalidCandidateKey(h)))
			}
			row, err := LoadReplay(reader, h)
			check(err)
			got, ok := row.Native()
			if ok == marked || ok && !got.Equal(f) || !row.Public().Equal(p) {
				t.Fatal("unexpected material")
			}
			assertReads(want...)
			native, err := LoadNativeReplay(reader, h)
			if marked && !errors.Is(err, protocol.ErrMissingCandidate) || !marked && (err != nil || !native.Equal(f)) {
				t.Fatal("native load", err)
			}
			assertReads(want...)
			recovered, err := LoadSignedRecord(reader, row)
			if marked {
				if !errors.Is(err, protocol.ErrMissingCandidate) || errors.Is(err, ErrSignedRecordUnavailable) {
					t.Fatal("wrong missing class", err)
				}
			} else {
				check(err)
				encoded, err := protocol.MarshalSSZ(recovered)
				check(err)
				if !bytes.Equal(encoded, raw) {
					t.Fatal("changed signed record")
				}
			}
			roleReads := 0
			if !marked {
				roleReads = len(signed.SignerKeys)
			}
			if len(reader.events) < 2 || reader.events[0] != "has "+string(side) || reader.events[1] != "get "+string(side) {
				t.Fatalf("sidecar order %q", reader.events)
			}
			var gets int
			for _, event := range reader.events[2:] {
				if event[:4] == "get " {
					gets++
				}
				if slices.Contains(want, event) {
					t.Fatal("reopened replay row")
				}
			}
			if gets != roleReads {
				t.Fatalf("role reads %q", reader.events)
			}
			reader.events = nil
			for i, event := range want {
				reader.fail = event
				if _, err := LoadReplay(reader, h); !errors.Is(err, reader.cause) {
					t.Fatal("masked read failure", err)
				}
				assertReads(want[:i+1]...)
			}
			reader.fail = "get " + string(side)
			if _, err := LoadSignedRecord(reader, row); !errors.Is(err, reader.cause) || errors.Is(err, ErrSignedRecordUnavailable) {
				t.Fatal("masked sidecar failure", err)
			}
			assertReads("has "+string(side), "get "+string(side))
			reader.fail = ""
			if name == "invalid" {
				for _, broken := range [][]byte{nil, {}, {0}} {
					if broken == nil {
						check(db.Delete(InvalidCandidateKey(h)))
					} else {
						check(db.Put(InvalidCandidateKey(h), broken))
					}
					if _, err := LoadReplay(reader, h); err == nil || errors.Is(err, protocol.ErrMissingCandidate) {
						t.Fatal("unmarked damaged candidate accepted")
					}
					assertReads(want...)
					if _, err := ReadSignedHeader(reader, h); err != nil {
						t.Fatal(err)
					}
					assertReads(want[0], "has "+string(side), "get "+string(side))
				}
			}
		})
	}
}
