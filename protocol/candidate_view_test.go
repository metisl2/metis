package protocol

import (
	"bytes"
	"errors"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	sample "github.com/metisl2/metis/internal/testcandidate"
)

func TestCandidateOwnership(t *testing.T) {
	var empty CandidateView
	if _, err := empty.EncodedSize(); err == nil {
		t.Fatal("zero size")
	}
	if _, err := empty.TransactionCount(); err == nil {
		t.Fatal("zero count")
	}
	if _, err := empty.KeyRevealCount(); err == nil {
		t.Fatal("zero reveal count")
	}
	if _, err := empty.KeyReveals(); err == nil {
		t.Fatal("zero reveals")
	}
	if _, err := empty.DecodeTransaction(0); err == nil {
		t.Fatal("zero reader")
	}
	if _, err := TakeCandidate(nil); !errors.Is(err, ErrMissingCandidate) {
		t.Fatal(err)
	}
	if _, err := TakeCandidate(make([]byte, MaxCandidateBytes+1)); err == nil || errors.Is(err, errCandidateEncoding) {
		t.Fatal(err)
	}
	bad, err := TakeCandidate([]byte{0xff})
	sample.Check(t, err)
	if _, err = bad.View(); !errors.Is(err, errCandidateEncoding) {
		t.Fatal(err)
	}
	for _, size := range []int{0, 4097, 65536} {
		raw := layoutFixture(size, 0, 0)
		c, err := TakeCandidate(raw)
		sample.Check(t, err)
		v, err := c.View()
		sample.Check(t, err)
		if n, e := v.TransactionCount(); e != nil || n != size {
			t.Fatal(n, e)
		}
		if n, e := v.EncodedSize(); e != nil || n != 8+4*size {
			t.Fatal(n, e)
		}
	}
	for _, predicate := range []uint8{0, InvalidCandidateSSZPredicate, InvalidTransactionPredicate, InvalidKeyRevealPredicate, InvalidTransactionCountPredicate} {
		r := benchmarkDelivery(t, 256, 0)
		if predicate != 0 {
			r.Header.Kind = uint8(InvalidPayload)
			r.Decision.Predicate = predicate
		}
		raw := layoutFixture(4097, 0, 3)
		if predicate == InvalidCandidateSSZPredicate {
			raw[0] = 0
		}
		if predicate == InvalidKeyRevealPredicate {
			r.Decision.Evidence = DecisionEvidence{Variant: KeyRevealFaultEvidenceSelector, Data: KeyRevealFaultLocator{Index: 1, Stage: KeyRevealFaultSequence}}
		}
		resizeRecord(t, r, raw)
		original := bytes.Clone(raw)
		f, err := r.NativeReplay()
		sample.Check(t, err)
		p, err := r.PublicReplay()
		sample.Check(t, err)
		clear(raw)
		if !f.EqualOriginal(original) || !p.Equal(f.Public()) {
			t.Fatal("mutable external input retained")
		}
		encoded, err := f.MarshalSSZ()
		sample.Check(t, err)
		other, err := DecodeNativeReplay(encoded)
		sample.Check(t, err)
		clear(encoded)
		if !other.Equal(f) {
			t.Fatal("wire retained")
		}
		if predicate != 0 {
			transferred := bytes.Clone(original)
			first := &transferred[0]
			got, e := p.OpenNativeOwned(transferred)
			sample.Check(t, e)
			if !got.Equal(f) || &got.original()[0] != first {
				t.Fatal("opening copied")
			}
			if p.TailLen() > 0 && &p.tail[0] == &got.original()[len(original)-3*74] {
				t.Fatal("retained tail alias")
			}
		}
		v, e := f.Candidate().View()
		if predicate == InvalidCandidateSSZPredicate {
			if !errors.Is(e, errCandidateEncoding) {
				t.Fatal(e)
			}
			continue
		}
		sample.Check(t, e)
		if n, e := v.KeyRevealCount(); e != nil || n != 3 {
			t.Fatal(n, e)
		}
		if predicate == InvalidKeyRevealPredicate && p.TailLen() != 74 {
			t.Fatal("exposed uninspected commitments")
		}
		list, e := v.KeyReveals()
		sample.Check(t, e)
		saved := list[0]
		list[0].Sequence++
		list, e = v.KeyReveals()
		if e != nil || list[0] != saved {
			t.Fatal("aliased commitments")
		}
	}
}

func TestCandidateViewIsolation(t *testing.T) {
	data := []byte{1, 2, 3}
	access := types.AccessList{{Address: common.Address{1}, StorageKeys: []common.Hash{{2}}}}
	side := types.NewBlobTxSidecar(0, []kzg4844.Blob{{1}}, []kzg4844.Commitment{{2}}, []kzg4844.Proof{{3}})
	input := CandidateInput{}
	for _, item := range []types.TxData{
		&types.LegacyTx{Data: data}, &types.AccessListTx{Data: data, AccessList: access}, &types.DynamicFeeTx{Data: data, AccessList: access},
		&types.SetCodeTx{Data: data, AccessList: access, AuthList: []types.SetCodeAuthorization{{Nonce: 3}}},
		&types.BlobTx{Data: data, AccessList: access, BlobHashes: []common.Hash{{1}}, Sidecar: side},
	} {
		raw, e := types.NewTx(item).MarshalBinary()
		sample.Check(t, e)
		input.Transactions = append(input.Transactions, raw)
	}
	input.Transactions = append(input.Transactions, nil, []byte{0x7f})
	raw, err := MarshalSSZ(&input)
	sample.Check(t, err)
	r := benchmarkDelivery(t, 256, 0)
	resizeRecord(t, r, raw)
	r.Header.Kind = 0
	c, err := NewCandidate(r.OriginalInput)
	sample.Check(t, err)
	v, err := c.View()
	sample.Check(t, err)
	isEncoding := func(err error) bool { var target *TransactionEncodingError; return errors.As(err, &target) }
	for _, i := range []int{-1, len(input.Transactions)} {
		if _, err := v.DecodeTransaction(i); err == nil || isEncoding(err) {
			t.Fatal(i, err)
		}
	}
	var wg sync.WaitGroup
	for i, rawTx := range input.Transactions {
		for range 3 {
			wg.Go(func() {
				var direct types.Transaction
				refErr := direct.UnmarshalBinary(rawTx)
				tx, e := v.DecodeTransaction(i)
				if refErr != nil {
					if tx != nil || !isEncoding(e) {
						t.Error(i, e)
					}
					return
				}
				if e != nil || tx.Hash() != direct.Hash() {
					t.Error(i, e)
					return
				}
				tx.Data()[0]++
				if al := tx.AccessList(); len(al) > 0 {
					al[0].Address[0]++
					al[0].StorageKeys[0][0]++
				}
				if auth := tx.SetCodeAuthorizations(); len(auth) > 0 {
					auth[0].Nonce++
				}
				if b := tx.BlobTxSidecar(); b != nil {
					b.Blobs[0][0]++
					b.Commitments[0][0]++
					b.Proofs[0][0]++
					tx.BlobHashes()[0][0]++
				}
				_, rr, _ := tx.RawSignatureValues()
				rr.SetUint64(123)
				again, e := v.DecodeTransaction(i)
				if e != nil || again.Hash() != direct.Hash() {
					t.Error(i, e)
					return
				}
				wire, e := again.MarshalBinary()
				if e != nil || !bytes.Equal(wire, rawTx) {
					t.Error("aliased transaction", i, e)
				}
			})
		}
	}
	wg.Wait()
	if !c.EqualOriginal(raw) {
		t.Fatal("decoder changed candidate")
	}
}
