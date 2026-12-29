package protocol

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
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
			f, err := r.NativeReplay()
			if err != nil {
				t.Fatal(err)
			}
			full, err := f.MarshalSSZ()
			if err != nil || !bytes.Equal(full, native) {
				t.Fatal("native SSZ", err)
			}
			projected, err := f.Public().MarshalSSZ()
			if err != nil || !bytes.Equal(projected, public) {
				t.Fatal("public SSZ", len(projected), len(public), err)
			}
			p := f.Public()
			publicBuf, nativeBuf := bytes.Clone(public), bytes.Clone(native)
			q, err := DecodePublicReplay(publicBuf)
			if err != nil {
				t.Fatal(err)
			}
			other, err := DecodeNativeReplay(nativeBuf)
			if err != nil {
				t.Fatal(err)
			}
			clear(publicBuf)
			clear(nativeBuf)
			if !p.Equal(q) || !f.Equal(other) {
				t.Fatal("borrowed decoding buffer")
			}
			var opening []byte
			if tc.kind == InvalidPayload {
				opening = bytes.Clone(r.OriginalInput)
				if _, err = q.OpenNative(nil); !errors.Is(err, ErrMissingCandidate) {
					t.Fatal("missing original", err)
				}
				bad := bytes.Clone(opening)
				bad[0] ^= 1
				if _, err = q.OpenNative(bad); err == nil {
					t.Fatal("wrong original")
				}
				if _, err = DecodeNativeReplay(public); err == nil {
					t.Fatal("public penalty as native")
				}
				if _, err = DecodePublicReplay(native); err == nil {
					t.Fatal("native penalty as public")
				}
			} else if _, err = q.OpenNative([]byte{1}); err == nil {
				t.Fatal("unexpected original")
			}
			opened, err := q.OpenNative(opening)
			clear(opening)
			if err != nil || !opened.Equal(f) {
				t.Fatal("open", err)
			}
			if n := testing.AllocsPerRun(10, func() {
				if !f.Public().Equal(q) || !f.Equal(other) || !f.EqualOriginal(r.OriginalInput) || f.Public().RecordHash() != q.RecordHash() {
					t.Fatal("comparison")
				}
			}); n != 0 {
				t.Fatal("allocated", n)
			}
			for i, raw := range [][]byte{public, native} {
				want := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_REPLAY_RECORD_V1")), binary.BigEndian.AppendUint64(nil, r.Header.Height), binary.BigEndian.AppendUint32(nil, uint32(len(raw))), raw)
				got, err := HashNativeRecord(r.Header.Height, raw)
				if i == 0 && p.RecordHash() != PublicRecordHash(want) || i == 1 && (err != nil || got != NativeRecordHash(want)) {
					t.Fatal("record identity", err)
				}
				t.Logf("H%d %d bytes %x", r.Header.Height, len(raw), want)
			}
			direct, err := f.MarshalSignedSSZ(r.RawSignatures(), r.SignerKeys, r.KeyRevealWitnesses)
			if err != nil || !bytes.Equal(direct, tc.raw) {
				t.Fatal("direct signed SSZ", err)
			}
			clear(direct)
			s, err := f.WithWitnesses(r.RawSignatures(), r.SignerKeys, r.KeyRevealWitnesses)
			if err != nil {
				t.Fatal(err)
			}
			signed, err := s.MarshalSSZ()
			if err != nil || !bytes.Equal(signed, tc.raw) {
				t.Fatal("signed SSZ", err)
			}
			clear(s.OriginalInput)
			clear(s.Signature)
			clear(s.SignerKeys[0].PublicKey)
			if len(s.KeyRevealWitnesses) > 0 {
				clear(s.KeyRevealWitnesses[0].Proof)
				clear(s.KeyRevealWitnesses[0].PublicKey)
			}
			if check, err := r.MarshalSSZ(); err != nil || !bytes.Equal(check, tc.raw) {
				t.Fatal("mutable witness alias", err)
			}
			clear(p.AppendTail(nil))
			clear(f.AppendOriginal(nil))
			clear(r.OriginalInput)
			if check, err := p.MarshalSSZ(); err != nil || !bytes.Equal(check, public) {
				t.Fatal("mutable public alias", err)
			}
			if check, err := f.MarshalSSZ(); err != nil || !bytes.Equal(check, native) {
				t.Fatal("mutable native alias", err)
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
	if _, err := r.NativeReplay(); err == nil {
		t.Fatal("draft became history")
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

func TestPenaltyOpeningBinding(t *testing.T) {
	raw := testarchive.Records(t, "../spec/testvectors/requests/TestInvalidKeyReveal.json")[2]
	r, err := DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*ObjectDescriptor)
	}{
		{"object", func(d *ObjectDescriptor) { d.ObjectType++ }},
		{"codec", func(d *ObjectDescriptor) { d.CodecVersion++ }},
		{"length", func(d *ObjectDescriptor) { d.OriginalByteLength++ }},
		{"digest", func(d *ObjectDescriptor) { d.OriginalBytesHash[0] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := *r
			tc.change(&changed.Winner.Descriptor)
			// Commit the new descriptor throughout. Only the delivery is stale.
			bid := &changed.Winner.Bid
			bid.Payload = PayloadCommitment(Hash(bid.AuctionID), changed.Winner.Descriptor, nil)
			var err error
			changed.Selection, err = changed.Open.SelectBid(bid, changed.Selection.SignedTime)
			if err != nil {
				t.Fatal(err)
			}
			changed.Header.BodyRoot, err = changed.BodyRoot()
			if err != nil {
				t.Fatal(err)
			}
			carrier, err := changed.MarshalSSZ()
			if err != nil {
				t.Fatal(err)
			}
			record, err := DecodeRecord(carrier)
			if err != nil {
				t.Fatal("structural decode", err)
			}
			if _, err := record.NativeReplay(); err == nil {
				t.Fatal("accepted stale descriptor")
			}
			if _, err := record.PublicReplay(); err == nil {
				t.Fatal("projected stale descriptor")
			}
		})
	}
	p, err := r.PublicReplay()
	if err != nil {
		t.Fatal(err)
	}
	wire, err := p.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	const size = 74
	start := len(wire) - 16*size
	for _, bad := range [][]byte{wire[:len(wire)-size], append(bytes.Clone(wire), wire[start:start+size]...)} {
		if _, err := DecodePublicReplay(bad); err == nil {
			t.Fatal("accepted wrong prefix count")
		}
	}
	// Reordering is structurally valid. The complete private opening fixes order.
	reordered := bytes.Clone(wire)
	copy(reordered[start:], wire[start+size:start+2*size])
	copy(reordered[start+size:], wire[start:start+size])
	other, err := DecodePublicReplay(reordered)
	if err != nil || other.Equal(p) || other.RecordHash() == p.RecordHash() {
		t.Fatal("changed projection", err)
	}
	if _, err := other.OpenNative(r.OriginalInput); err == nil {
		t.Fatal("accepted reordered commitments")
	}
	owned, err := p.OpenNativeOwned(bytes.Clone(r.OriginalInput))
	if err != nil || !owned.EqualOriginal(r.OriginalInput) {
		t.Fatal("owned delivery", err)
	}
	view, err := owned.Candidate().View()
	if err != nil {
		t.Fatal(err)
	}
	commitments, err := view.KeyReveals()
	if err != nil {
		t.Fatal(err)
	}
	clear(commitments)
	if !owned.EqualOriginal(r.OriginalInput) {
		t.Fatal("mutable decode aliased the original")
	}
}

func TestStreamedPublicRecordHash(t *testing.T) {
	for _, size := range []int{0, -1, MaxRecordBytes + 1} {
		if _, err := replayHashFields(1, size); err == nil {
			t.Fatalf("accepted length %d", size)
		}
	}
	for _, predicate := range []uint8{0, InvalidCandidateSSZPredicate, InvalidTransactionPredicate} {
		r := benchmarkDelivery(t, MaxCandidateBytes, predicate)
		f, err := r.NativeReplay()
		if err != nil {
			t.Fatal(err)
		}
		p := f.Public()
		raw, err := p.MarshalSSZ()
		if err != nil {
			t.Fatal(err)
		}
		prefix := crypto.Keccak256([]byte("METIS_REPLAY_RECORD_V1"))
		prefix = binary.BigEndian.AppendUint64(prefix, r.Header.Height)
		prefix = binary.BigEndian.AppendUint32(prefix, uint32(len(raw)))
		want := PublicRecordHash(crypto.Keccak256Hash(prefix, raw))
		decoded, err := DecodePublicReplay(raw)
		if err != nil || p.RecordHash() != want || decoded.RecordHash() != want || p.SizeSSZ() != len(raw) {
			t.Fatalf("predicate %d, size %d: %v", predicate, len(raw), err)
		}
	}
}

func TestSignedReplayWitnessLimits(t *testing.T) {
	r := benchmarkDelivery(t, 256, 0)
	f, err := r.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	oversized := r.RawSignatures()
	oversized[0] = make([]byte, MaxRecordBytes)
	for _, tc := range []struct {
		name string
		sigs []NativeSignature
		keys []SigningKey
	}{
		{"missing signature", r.RawSignatures()[1:], r.SignerKeys},
		{"missing role", r.RawSignatures(), r.SignerKeys[1:]},
		{"excess signature", append(r.RawSignatures(), nil), r.SignerKeys},
		{"oversized", oversized, r.SignerKeys},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if f.CheckWitnesses(tc.sigs, tc.keys, nil) == nil {
				t.Fatal("advertised invalid witnesses")
			}
			if _, err := f.WithWitnesses(tc.sigs, tc.keys, nil); err == nil {
				t.Fatal("reconstructed invalid witnesses")
			}
			if _, err := f.MarshalSignedSSZ(tc.sigs, tc.keys, nil); err == nil {
				t.Fatal("encoded invalid witnesses")
			}
		})
	}
}
