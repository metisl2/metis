package protocol

import (
	"bytes"
	"errors"
	"testing"

	dynssz "github.com/pk910/dynamic-ssz"
)

func equalInputsSSZ(a, b *PublicReplay) bool {
	left, err := a.MarshalSSZ()
	if err != nil {
		return false
	}
	right, err := b.MarshalSSZ()
	if err != nil {
		return false
	}
	return bytes.Equal(left, right)
}

func TestCanonicalCandidateComparison(t *testing.T) {
	input := CandidateInput{Transactions: [][]byte{{1, 2}, {3}}}
	raw, err := MarshalSSZ(&input)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.Clone(raw)
	changed[len(changed)-1] ^= 1
	for _, candidate := range [][]byte{raw, raw[:len(raw)-1], append(bytes.Clone(raw), 0), changed} {
		match, err := matchesSSZ(&input, candidate)
		if err != nil || match != bytes.Equal(raw, candidate) {
			t.Fatal("streaming comparison differs from canonical SSZ", match, err)
		}
	}
}

func TestReplayDecisionErrors(t *testing.T) {
	locator := func(index uint8) DecisionEvidence {
		return DecisionEvidence{Variant: KeyRevealFaultEvidenceSelector,
			Data: KeyRevealFaultLocator{Index: index, Stage: KeyRevealFaultSequence}}
	}
	for _, tc := range []struct {
		name     string
		decision AuctionDecision
	}{
		{"missing fault", AuctionDecision{Predicate: InvalidKeyRevealPredicate}},
		{"invalid locator", AuctionDecision{Predicate: InvalidKeyRevealPredicate, Evidence: locator(MaxKeyRevealsPerCandidate)}},
		{"unexpected fault", AuctionDecision{Evidence: locator(0)}},
		{"unknown selector", AuctionDecision{Evidence: DecisionEvidence{Variant: 2}}},
		{"noncomparable data", AuctionDecision{Evidence: DecisionEvidence{Data: []byte{1}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := (AuctionBuild{Decision: tc.decision}).Body(); !errors.Is(err, ErrKeyRevealFaultLocator) {
				t.Fatalf("Body() returned %v, want ErrKeyRevealFaultLocator", err)
			}
		})
	}
}

func TestReplayZeroValue(t *testing.T) {
	var p PublicReplay
	var f NativeReplay
	if p.Equal(p) || f.Equal(f) || f.EqualOriginal(nil) {
		t.Fatal("zero value equals a replay")
	}
	if _, err := p.MarshalSSZ(); err == nil {
		t.Fatal("encoded zero public record")
	}
	if _, err := f.MarshalSSZ(); err == nil {
		t.Fatal("encoded zero native record")
	}
	if _, err := p.OpenNative(nil); err == nil {
		t.Fatal("opened zero replay")
	}
}

func TestPublicReplayEqual(t *testing.T) {
	auctionReplay := func(a AuctionBuild) *PublicReplay {
		t.Helper()
		body, err := a.Body()
		if err != nil {
			t.Fatal(err)
		}
		return &PublicReplay{body: body}
	}
	zero := auctionReplay(AuctionBuild{})
	fault := func(index uint8) *PublicReplay {
		return auctionReplay(AuctionBuild{Decision: AuctionDecision{
			Predicate: InvalidKeyRevealPredicate,
			Evidence: DecisionEvidence{Variant: KeyRevealFaultEvidenceSelector,
				Data: KeyRevealFaultLocator{Index: index, Stage: KeyRevealFaultSequence}},
		}})
	}
	maxInput := make([]byte, MaxCandidateBytes)
	oversize := &PublicReplay{body: ResultBody{AuctionBuild{}}, tail: make([]byte, MaxCandidateBytes+1)}
	for _, tc := range []struct {
		name string
		a, b *PublicReplay
	}{
		{"empty input", zero, &PublicReplay{body: ResultBody{AuctionBuild{}}, tail: []byte{}}},
		{"open", zero, auctionReplay(AuctionBuild{Open: Open{Attempt: 1}})},
		{"bid", zero, auctionReplay(AuctionBuild{Winner: ReplayBid{Bid: Bid{Amount: 1}}})},
		{"descriptor", zero, auctionReplay(AuctionBuild{Winner: ReplayBid{Descriptor: ObjectDescriptor{OriginalByteLength: 1}}})},
		{"selection", zero, auctionReplay(AuctionBuild{Selection: Selection{SignedTime: 1}})},
		{"header", zero, &PublicReplay{body: ResultBody{AuctionBuild{}}, header: ResultHeader{Height: 1}}},
		{"body", zero, auctionReplay(AuctionBuild{Decision: AuctionDecision{DecisionWindowStart: 1}})},
		{"input bytes", &PublicReplay{body: ResultBody{AuctionBuild{}}, tail: []byte{1, 2}}, &PublicReplay{body: ResultBody{AuctionBuild{}}, tail: []byte{1, 3}}},
		{"max input", &PublicReplay{body: ResultBody{AuctionBuild{}}, tail: maxInput}, &PublicReplay{body: ResultBody{AuctionBuild{}}, tail: bytes.Clone(maxInput)}},
		{"same fault", fault(0), fault(0)},
		{"different fault", fault(0), fault(1)},
		{"explicit none", zero, auctionReplay(AuctionBuild{Decision: AuctionDecision{Evidence: DecisionEvidence{Data: dynssz.None{}}}})},
		{"oversize after mismatch", &PublicReplay{body: ResultBody{AuctionBuild{}}, header: ResultHeader{Height: 1}}, oversize},
		{"empty body", zero, &PublicReplay{}},
		{"both invalid", &PublicReplay{}, oversize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Self-comparison distinguishes invalid records from ordinary mismatches.
			for _, pair := range [][2]*PublicReplay{{tc.a, tc.b}, {tc.b, tc.a}, {tc.b, tc.b}} {
				a, b := pair[0], pair[1]
				ad, bd := a.body.Decision(), b.body.Decision()
				left, leftErr := HashTreeRoot(&ad)
				right, rightErr := HashTreeRoot(&bd)
				if leftErr == nil && rightErr == nil && ad.Equal(bd) != (left == right) {
					t.Fatal("body comparison differs from canonical root comparison")
				}
				want := equalInputsSSZ(a, b)
				if got := a.Equal(*b); got != want {
					t.Fatalf("Equal = %v, SSZ = %v (same record: %v)", got, want, a == b)
				}
			}
		})
	}
}

func TestPublicReplayEqualAllocations(t *testing.T) {
	left := &PublicReplay{body: ResultBody{AuctionBuild{}}, tail: make([]byte, MaxCandidateBytes)}
	right := &PublicReplay{body: ResultBody{AuctionBuild{}}, tail: bytes.Clone(left.tail)}
	allocs := testing.AllocsPerRun(5, func() {
		if !left.Equal(*right) {
			t.Fatal("identical inputs differ")
		}
	})
	if allocs != 0 {
		t.Fatalf("comparing maximum-size inputs allocated %v times per call", allocs)
	}
}

func TestValidatorProductionExcludesAuction(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Record)
	}{
		{"open", func(r *Record) { r.Open.Attempt = 1 }},
		{"bid", func(r *Record) { r.Winner.Bid.Amount = 1 }},
		{"descriptor", func(r *Record) { r.Winner.Descriptor.OriginalByteLength = 1 }},
		{"selection", func(r *Record) { r.Selection.SignedTime = 1 }},
		{"decision", func(r *Record) { r.Decision.DecisionWindowStart = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Record{Validator: &ValidatorBuild{}}
			tc.edit(&r)
			if _, err := r.NativeReplay(); !errors.Is(err, errProduction) {
				t.Fatalf("signed record: %v", err)
			}
			if _, err := MarshalSSZ(&r); !errors.Is(err, errProduction) {
				t.Fatalf("mixed production encoded: %v", err)
			}
		})
	}
	r := Record{Validator: &ValidatorBuild{}}
	r.Winner.Signature = NativeSignature{1}
	if _, err := r.NativeReplay(); !errors.Is(err, errProduction) {
		t.Fatal("dropped a winner signature from a self build", err)
	}
}
