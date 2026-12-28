package protocol

import (
	"bytes"
	"fmt"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

// These records exercise serialization, not signature authentication. Preserve
// the role witness sizes while varying the candidate independently of execution.
func benchmarkDelivery(b *testing.B, size int, predicate uint8) *Record {
	b.Helper()
	raw, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		b.Fatal(err)
	}
	r, err := DecodeRecord(raw)
	if err != nil {
		b.Fatal(err)
	}
	var candidate CandidateInput
	if predicate == InvalidTransactionPredicate {
		candidate.KeyReveals = []KeyRevealCommitment{{Sequence: 1, Algorithm: 1, KeyID: Hash{1}, PoPCommitment: Hash{2}}}
	}
	remaining := size - 8 - len(candidate.KeyReveals)*KeyRevealCommitmentBytes
	for remaining > 0 {
		n := min(remaining, 1<<20)
		candidate.Transactions = append(candidate.Transactions, make([]byte, n-4))
		remaining -= n
	}
	r.OriginalInput, err = MarshalSSZ(&candidate)
	if err != nil || len(r.OriginalInput) != size {
		b.Fatal(size, err)
	}
	if predicate == InvalidCandidateSSZPredicate {
		r.OriginalInput[0] = 255
	}
	if predicate != 0 {
		r.Header.Kind = uint8(InvalidPayload)
		r.Decision.Predicate = predicate
	}
	r.Open.MaxCandidateBytes = MaxCandidateBytes
	r.Winner.Descriptor = DescribeObject(CandidateObject, NativeSSZ, r.OriginalInput)
	id, err := r.Open.AuctionID()
	if err != nil {
		b.Fatal(err)
	}
	r.Winner.Bid.AuctionID = id
	r.Winner.Bid.Payload = PayloadCommitment(Hash(id), r.Winner.Descriptor, nil)
	r.Selection, err = r.Open.SelectBid(&r.Winner.Bid, r.Selection.SignedTime)
	if err != nil {
		b.Fatal(err)
	}
	r.Header.BodyRoot, err = r.BodyRoot()
	if err != nil {
		b.Fatal(err)
	}
	return r
}

func BenchmarkReplaySeparation(b *testing.B) {
	for _, size := range []int{256, 1 << 20, MaxCandidateBytes} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			input := make([]byte, size)
			var domain [32]byte
			copy(domain[:], "METIS_OBJECT")
			want := crypto.Keccak256Hash(append(domain[:], input...))
			b.Run("descriptor", func(b *testing.B) {
				var got ObjectDescriptor
				for b.Loop() {
					got = DescribeObject(CandidateObject, NativeSSZ, input)
				}
				if got.OriginalBytesHash != Hash(want) || got.OriginalByteLength != uint64(size) {
					b.Fatal("descriptor mismatch")
				}
			})
			for _, tc := range []struct {
				name      string
				predicate uint8
			}{{"normal", 0}, {"empty", 1}, {"reveal", 6}} {
				b.Run(tc.name, func(b *testing.B) {
					r := benchmarkDelivery(b, size, tc.predicate)
					f, err := r.ReplayInputs()
					if err != nil {
						b.Fatal(err)
					}
					p, err := f.PublicReplay()
					if err != nil {
						b.Fatal(err)
					}
					other := f
					other.OriginalInput = bytes.Clone(r.OriginalInput)
					b.Run("native", func(b *testing.B) {
						var v ReplayRecord
						for b.Loop() {
							v, err = r.ReplayInputs()
						}
						if err != nil || !v.EqualInputs(&f) {
							b.Fatal(err)
						}
					})
					b.Run("public", func(b *testing.B) {
						var v ReplayRecord
						for b.Loop() {
							v, err = r.PublicReplay()
						}
						if err != nil || !v.EqualInputs(&p) {
							b.Fatal(err)
						}
					})
					b.Run("extract", func(b *testing.B) {
						var v ReplayRecord
						for b.Loop() {
							v, err = f.PublicReplay()
						}
						if err != nil || !v.EqualInputs(&p) {
							b.Fatal(err)
						}
					})
					if tc.predicate != 0 {
						b.Run("open", func(b *testing.B) {
							var v ReplayRecord
							for b.Loop() {
								v, err = p.WithCandidate(r.OriginalInput)
							}
							if err != nil || !v.EqualInputs(&f) {
								b.Fatal(err)
							}
						})
					}
					b.Run("equal", func(b *testing.B) {
						var same bool
						for b.Loop() {
							same = f.EqualInputs(&other)
						}
						if !same {
							b.Fatal("different values")
						}
					})
					b.Run("hash", func(b *testing.B) {
						var hash [32]byte
						for b.Loop() {
							raw, e := p.MarshalSSZ()
							if e != nil {
								b.Fatal(e)
							}
							hash, err = ReplayRecordHash(r.Header.Height, raw)
						}
						if err != nil || hash == [32]byte{} {
							b.Fatal(err)
						}
					})
					b.Run("signed", func(b *testing.B) {
						sigs := r.RawSignatures()
						want, e := r.MarshalSSZ()
						if e != nil {
							b.Fatal(e)
						}
						var raw []byte
						for b.Loop() {
							s, e := f.WithWitnesses(sigs, r.SignerKeys, r.KeyRevealWitnesses)
							if e != nil {
								b.Fatal(e)
							}
							raw, err = s.MarshalSSZ()
						}
						if err != nil || !bytes.Equal(raw, want) {
							b.Fatal(err)
						}
					})
				})
			}
		})
	}
}
