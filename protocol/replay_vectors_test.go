package protocol

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/metisl2/metis/internal/testarchive"
)

// Read the unsigned subcontainer directly from each signed V1 fixture. For
// penalties the public tail is the inspected prefix of the original SSZ list.
// These expectations do not use either replay encoder or projection.
func TestReplayCarriers(t *testing.T) {
	const root = "../spec/testvectors/"
	dir := t.TempDir()
	testarchive.Extract(t, root+"consensus-history.tar.gz", dir, "1.ssz", "2.ssz", "3.ssz", "5.ssz")
	read := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join(dir, name+".ssz"))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	zipped := func(name string, step int) []byte {
		f, err := os.Open(root + name + ".json.gz")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		z, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = z.Close() }()
		type entry struct{ Record hexutil.Bytes }
		var v struct {
			entry
			Steps []entry
		}
		if err = json.NewDecoder(z).Decode(&v); err != nil {
			t.Fatal(err)
		}
		if step == 0 {
			return v.Record
		}
		return v.Steps[step-1].Record
	}
	req := func(name string, h int) []byte { return testarchive.Records(t, root+"requests/"+name+".json")[h-1] }
	for _, tc := range []struct {
		name      string
		raw       []byte
		kind      CommitResult
		predicate uint8
		reveals   int
	}{
		{"auction", read("1"), Normal, 0, 0},
		{"validator", req("TestJailExpiryOpen", 4), Normal, 0, 0},
		{"absence", read("2"), NoReveal, 0, 0},
		{"malformed", read("3"), InvalidPayload, 1, 0},
		{"count", zipped("requests/TestMaximumCountPenalty", 2), InvalidPayload, 4, 0},
		{"locator", req("TestInvalidKeyReveal", 3), InvalidPayload, 3, 16},
		{"transaction", req("TestInvalidTransactionReveal", 2), InvalidPayload, 6, 1},
		{"size", zipped("execution-parameters/oversized", 0), InvalidPayload, 5, 0},
		{"hash", read("5"), InvalidPayload, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := DecodeRecord(tc.raw)
			if err != nil || CommitResult(r.Header.Kind) != tc.kind || r.Decision.Predicate != tc.predicate || (r.Validator != nil) != (tc.name == "validator") {
				t.Fatal("wrong fixture", err)
			}
			offset := binary.LittleEndian.Uint32
			native := tc.raw[offset(tc.raw):offset(tc.raw[4:])]
			public := native
			if tc.kind == InvalidPayload {
				start := offset(native[189:])
				public = bytes.Clone(native[:start])
				if tc.reveals != 0 {
					original := native[start:]
					begin := offset(original[4:])
					public = append(public, original[begin:int(begin)+74*tc.reveals]...)
				}
			}
			f, err := r.ReplayInputs()
			if err != nil {
				t.Fatal(err)
			}
			full, err := f.MarshalSSZ()
			if err != nil || !bytes.Equal(full, native) {
				t.Fatal("native SSZ", err)
			}
			projected, err := f.PublicSSZ()
			if err != nil || !bytes.Equal(projected, public) {
				t.Fatal("public SSZ", len(projected), len(public), err)
			}
			for _, raw := range [][]byte{public, native} {
				want := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_REPLAY_RECORD_V1")), binary.BigEndian.AppendUint64(nil, r.Header.Height), binary.BigEndian.AppendUint32(nil, uint32(len(raw))), raw)
				got, err := ReplayRecordHash(r.Header.Height, raw)
				if err != nil || got != want {
					t.Fatal("record identity", err)
				}
				t.Logf("H%d %d bytes %x", r.Header.Height, len(raw), want)
			}
			s, err := f.WithWitnesses(r.RawSignatures(), r.SignerKeys, r.KeyRevealWitnesses)
			if err != nil {
				t.Fatal(err)
			}
			signed, err := s.MarshalSSZ()
			if err != nil || !bytes.Equal(signed, tc.raw) {
				t.Fatal("signed SSZ", err)
			}
		})
	}
}

// A live auction has a frozen build and delivery before judgment. A signed
// carrier also needs to be decodable before checking that delivery.
func TestUndecidedRecord(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	r, err := DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := r.Header
	r.Header.Kind = 0
	body, err := r.Body()
	if err != nil || body.BuildContext() != r.Open.Context() {
		t.Fatal("draft production", err)
	}
	if root, err := r.BodyRoot(); err != nil || root != want.BodyRoot {
		t.Fatal("draft commitment", err)
	}
	if payload, err := r.CheckPayload(); err != nil || payload != r.Winner.Bid.Payload {
		t.Fatal("draft delivery", err)
	}
	if r.Header.Kind != 0 {
		t.Fatal("draft was decided")
	}
	r.Header = want
	r.OriginalInput[0] ^= 1
	broken, err := r.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeRecord(broken)
	if err != nil || decoded.Header != want || !bytes.Equal(decoded.Signature, r.Signature) {
		t.Fatal("lost conflict evidence", err)
	}
	if _, err := decoded.CheckPayload(); err == nil {
		t.Fatal("unbound delivery")
	}
}
