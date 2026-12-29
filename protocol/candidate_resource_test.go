package protocol

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"

	sample "github.com/metisl2/metis/internal/testcandidate"
)

// Sized, structurally valid SSZ. These envelopes are never executed.
func sizedCandidate(t testing.TB, count, size, commitments int) []byte {
	t.Helper()
	c := CandidateInput{Transactions: make([][]byte, count), KeyReveals: make([]KeyRevealCommitment, commitments)}
	remaining := size - 8 - count*4 - commitments*KeyRevealCommitmentBytes
	for i := range c.Transactions {
		n := remaining / (count - i)
		c.Transactions[i] = make([]byte, n)
		remaining -= n
	}
	raw, err := MarshalSSZ(&c)
	sample.Check(t, err)
	if len(raw) != size {
		t.Fatal(len(raw), size)
	}
	return raw
}

func resizeRecord(t testing.TB, r *Record, raw []byte) {
	t.Helper()
	r.OriginalInput = raw
	r.Winner.Descriptor = DescribeObject(CandidateObject, NativeSSZ, raw)
	r.Winner.Bid.Payload = PayloadCommitment(Hash(r.Winner.Bid.AuctionID), r.Winner.Descriptor, nil)
	var err error
	r.Selection, err = r.Open.SelectBid(&r.Winner.Bid, r.Selection.SignedTime)
	sample.Check(t, err)
	r.Header.BodyRoot, err = r.BodyRoot()
	sample.Check(t, err)
}

func BenchmarkCandidateOwnership(b *testing.B) {
	for _, size := range []int{256, 1 << 20, MaxCandidateBytes} {
		r := benchmarkDelivery(b, 256, 0)
		resizeRecord(b, r, sizedCandidate(b, 8, size, 1))
		f, err := r.NativeReplay()
		sample.Check(b, err)
		p := f.Public()
		wire, err := f.MarshalSSZ()
		sample.Check(b, err)
		for _, op := range []string{"external", "owned", "wire", "open", "public"} {
			b.Run(fmt.Sprintf("normal/8/%d/%s", size, op), func(b *testing.B) {
				var got NativeReplay
				var public PublicReplay
				for b.Loop() {
					switch op {
					case "external":
						got, err = r.NativeReplay()
					case "owned":
						b.StopTimer()
						h, body, original, e := decodeReplayWire(wire)
						sample.Check(b, e)
						first := &original[0]
						b.StartTimer()
						got, err = projectNative(h, body, original, wire)
						if err != nil || &got.original()[0] != first {
							b.Fatal("copied decoded field", err)
						}
					case "wire":
						got, err = DecodeNativeReplay(wire)
					case "open":
						got, err = p.OpenNative(nil)
					case "public":
						got = f
					}
					if err != nil {
						b.Fatal(err)
					}
					public = got.Public()
				}
				if !public.Equal(p) || !got.EqualOriginal(r.OriginalInput) {
					b.Fatal("candidate changed")
				}
			})
		}
	}
}

// Return from a separate frame before collecting so only deliberately retained
// references can keep the large candidate allocations live.
func retainedPenalties(t *testing.T, predicate uint8, keep int) ([]PublicReplay, [][]byte) {
	var public []PublicReplay
	var originals [][]byte
	for i := range 4 {
		r := benchmarkDelivery(t, MaxCandidateBytes, predicate)
		r.OriginalInput[64] = byte(i + 1)
		resizeRecord(t, r, r.OriginalInput)
		f, err := r.NativeReplay()
		sample.Check(t, err)
		p := f.Public()
		if p.TailLen() > KeyRevealCommitmentBytes || (p.TailLen() == 0) != (predicate == InvalidCandidateSSZPredicate) {
			t.Fatal("unexpected tail")
		}
		if keep >= 0 {
			public = append(public, p)
		}
		if i < keep {
			originals = append(originals, f.original())
		}
	}
	return public, originals
}

func TestCandidateRetention(t *testing.T) {
	root := os.Getenv("METIS_CANDIDATE_HEAP_DIR")
	if root == "" {
		t.Skip("requires heap snapshot directory")
	}
	for _, tc := range []struct {
		name      string
		predicate uint8
	}{{"empty", InvalidCandidateSSZPredicate}, {"prefix", InvalidTransactionPredicate}} {
		dir := filepath.Join(root, tc.name)
		sample.Check(t, os.MkdirAll(dir, 0700))
		retainedPenalties(t, tc.predicate, -1)
		var base int64
		for _, s := range []struct {
			name string
			keep int
		}{{"empty", -1}, {"public", 0}, {"control", 1}, {"original", 4}} {
			p, raw := retainedPenalties(t, tc.predicate, s.keep)
			runtime.GC()
			runtime.GC()
			var stats runtime.MemStats
			runtime.ReadMemStats(&stats)
			live := int64(stats.HeapAlloc)
			if s.keep < 0 {
				base = live
			}
			delta := live - base
			want := int64(max(0, s.keep)) * MaxCandidateBytes
			t.Log(tc.name, s.name, "live delta", delta)
			if delta < want-MaxCandidateBytes/2 || delta > want+MaxCandidateBytes/2 {
				t.Fatalf("live bytes %d want %d", delta, want)
			}
			out, err := os.Create(filepath.Join(dir, s.name+".pprof"))
			sample.Check(t, err)
			sample.Check(t, pprof.WriteHeapProfile(out))
			sample.Check(t, out.Close())
			runtime.KeepAlive(p)
			runtime.KeepAlive(raw)
		}
	}
}

func TestCandidateProjectionTrace(t *testing.T) {
	for _, name := range []string{"normal", "malformed", "tail", "wire", "metadata"} {
		pred := map[string]uint8{"malformed": 1, "tail": 6}[name]
		raw := sample.Input(t, name+".record", func() []byte {
			r := benchmarkDelivery(t, 256, pred)
			encoded, err := r.MarshalSSZ()
			sample.Check(t, err)
			return encoded
		})
		r, err := DecodeRecord(raw)
		sample.Check(t, err)
		want, err := r.NativeReplay()
		sample.Check(t, err)
		wire, err := want.MarshalSSZ()
		sample.Check(t, err)
		var got NativeReplay
		sample.Begin(name)
		switch name {
		case "wire":
			got, err = DecodeNativeReplay(wire)
		case "metadata":
			_, err = DecodeRecord(raw)
			got = want
		default:
			got, err = r.NativeReplay()
		}
		p := got.Public()
		sample.End()
		sample.Check(t, err)
		if !got.Equal(want) {
			t.Fatal("projection mismatch")
		}
		tail, err := p.MarshalSSZ()
		sample.Check(t, err)
		sample.Save(t, name, []any{p.RecordHash(), tail, wire, r.Winner.Descriptor, r.Decision})
	}
}

func TestCandidateTraceControl(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/normal.ssz")
	sample.Check(t, err)
	r, err := DecodeRecord(raw)
	sample.Check(t, err)
	tx := types.NewTx(&types.LegacyTx{Nonce: 17})
	item, err := tx.MarshalBinary()
	sample.Check(t, err)
	candidate, err := MarshalSSZ(&CandidateInput{Transactions: [][]byte{item}})
	sample.Check(t, err)
	resizeRecord(t, r, candidate)
	raw, err = r.MarshalSSZ()
	sample.Check(t, err)
	wire, err := MarshalSSZ(&CandidateDelivery{OriginalInput: candidate})
	sample.Check(t, err)
	for _, id := range []string{"none", "record", "delivery", "geth", "scan", "signature", "key", "reveal"} {
		sample.Begin("control-" + id)
		switch id {
		case "signature":
			_ = (SignedHeader{Signature: make(NativeSignature, 37)}).Clone()
		case "key":
			_ = (SigningKey{PublicKey: make([]byte, 43)}).Clone()
		case "reveal":
			_ = CloneKeyRevealWitnesses([]KeyRevealSidecar{{PublicKey: make([]byte, 47), Proof: make([]byte, 53)}})
		case "record":
			_, err = DecodeRecord(raw)
		case "delivery":
			_, err = DecodeCandidateDelivery(wire, r.Winner.Descriptor)
		case "scan":
			_, err = scanCandidate(candidate)
		case "geth":
			err = new(types.Transaction).UnmarshalBinary(item)
		}
		sample.End()
		sample.Check(t, err)
	}
}

func TestCandidateViewTrace(t *testing.T) {
	raw := sample.Input(t, "view.record", func() []byte {
		r := benchmarkDelivery(t, 256, 0)
		tx, err := types.NewTx(&types.LegacyTx{Nonce: 17, Data: []byte{1, 2, 3}}).MarshalBinary()
		sample.Check(t, err)
		candidate, err := MarshalSSZ(&CandidateInput{Transactions: [][]byte{tx, {}, tx}})
		sample.Check(t, err)
		resizeRecord(t, r, candidate)
		out, err := r.MarshalSSZ()
		sample.Check(t, err)
		return out
	})
	r, err := DecodeRecord(raw)
	sample.Check(t, err)
	sample.Begin("view")
	f, err := r.NativeReplay()
	sample.Check(t, err)
	c, err := f.Candidate().View()
	sample.Check(t, err)
	n, err := c.TransactionCount()
	sample.Check(t, err)
	tx, err := c.DecodeTransaction(2)
	sample.End()
	sample.Check(t, err)
	if !bytes.Equal(tx.Data(), []byte{1, 2, 3}) {
		t.Fatal("wrong transaction")
	}
	sample.Save(t, "view", []any{tx.Hash(), n, f.Public().RecordHash()})
}
