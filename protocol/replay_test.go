package protocol

import (
	"bytes"
	"errors"
	"testing"

	dynssz "github.com/pk910/dynamic-ssz"
)

func equalInputsSSZ(a, b *ReplayRecord) bool {
	left, err := MarshalSSZ(a)
	if err != nil {
		return false
	}
	right, err := MarshalSSZ(b)
	if err != nil {
		return false
	}
	return bytes.Equal(left, right)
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

func TestReplayRecordEqualInputsNil(t *testing.T) {
	invalid := &ReplayRecord{OriginalInput: []byte{1}}
	for _, tc := range []struct {
		name string
		a, b *ReplayRecord
		want bool
	}{
		{"both nil", nil, nil, true},
		{"nil and zero", nil, &ReplayRecord{}, false},
		{"zero and nil", &ReplayRecord{}, nil, false},
		{"nil and invalid", nil, invalid, false},
		{"invalid and nil", invalid, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.a.EqualInputs(tc.b); got != tc.want {
				t.Fatalf("EqualInputs = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReplayRecordEqualInputs(t *testing.T) {
	auctionReplay := func(a AuctionBuild) *ReplayRecord {
		t.Helper()
		body, err := a.Body()
		if err != nil {
			t.Fatal(err)
		}
		return &ReplayRecord{ResultBody: body}
	}
	zero := auctionReplay(AuctionBuild{})
	fault := func(index uint8) *ReplayRecord {
		return auctionReplay(AuctionBuild{Decision: AuctionDecision{
			Predicate: InvalidKeyRevealPredicate,
			Evidence: DecisionEvidence{Variant: KeyRevealFaultEvidenceSelector,
				Data: KeyRevealFaultLocator{Index: index, Stage: KeyRevealFaultSequence}},
		}})
	}
	maxInput := make([]byte, MaxCandidateBytes)
	oversize := &ReplayRecord{ResultBody: ResultBody{AuctionBuild{}}, OriginalInput: make([]byte, MaxCandidateBytes+1)}
	for _, tc := range []struct {
		name string
		a, b *ReplayRecord
	}{
		{"empty input", zero, &ReplayRecord{ResultBody: ResultBody{AuctionBuild{}}, OriginalInput: []byte{}}},
		{"open", zero, auctionReplay(AuctionBuild{Open: Open{Attempt: 1}})},
		{"bid", zero, auctionReplay(AuctionBuild{Winner: ReplayBid{Bid: Bid{Amount: 1}}})},
		{"descriptor", zero, auctionReplay(AuctionBuild{Winner: ReplayBid{Descriptor: ObjectDescriptor{OriginalByteLength: 1}}})},
		{"selection", zero, auctionReplay(AuctionBuild{Selection: Selection{SignedTime: 1}})},
		{"header", zero, &ReplayRecord{ResultBody: ResultBody{AuctionBuild{}}, Header: ResultHeader{Height: 1}}},
		{"body", zero, auctionReplay(AuctionBuild{Decision: AuctionDecision{DecisionWindowStart: 1}})},
		{"input bytes", &ReplayRecord{ResultBody: ResultBody{AuctionBuild{}}, OriginalInput: []byte{1, 2}}, &ReplayRecord{ResultBody: ResultBody{AuctionBuild{}}, OriginalInput: []byte{1, 3}}},
		{"max input", &ReplayRecord{ResultBody: ResultBody{AuctionBuild{}}, OriginalInput: maxInput}, &ReplayRecord{ResultBody: ResultBody{AuctionBuild{}}, OriginalInput: bytes.Clone(maxInput)}},
		{"same fault", fault(0), fault(0)},
		{"different fault", fault(0), fault(1)},
		{"explicit none", zero, auctionReplay(AuctionBuild{Decision: AuctionDecision{Evidence: DecisionEvidence{Data: dynssz.None{}}}})},
		{"oversize after mismatch", &ReplayRecord{ResultBody: ResultBody{AuctionBuild{}}, Header: ResultHeader{Height: 1}}, oversize},
		{"empty body", zero, &ReplayRecord{}},
		{"both invalid", &ReplayRecord{}, oversize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Self-comparison distinguishes invalid records from ordinary mismatches.
			for _, pair := range [][2]*ReplayRecord{{tc.a, tc.b}, {tc.b, tc.a}, {tc.b, tc.b}} {
				a, b := pair[0], pair[1]
				ad, bd := a.Decision(), b.Decision()
				left, leftErr := HashTreeRoot(&ad)
				right, rightErr := HashTreeRoot(&bd)
				if leftErr == nil && rightErr == nil && ad.Equal(bd) != (left == right) {
					t.Fatal("body comparison differs from canonical root comparison")
				}
				want := equalInputsSSZ(a, b)
				if got := a.EqualInputs(b); got != want {
					t.Fatalf("EqualInputs = %v, SSZ = %v (same record: %v)", got, want, a == b)
				}
			}
		})
	}
}

func TestReplayRecordEqualInputsAllocations(t *testing.T) {
	left := &ReplayRecord{ResultBody: ResultBody{AuctionBuild{}}, OriginalInput: make([]byte, MaxCandidateBytes)}
	right := &ReplayRecord{ResultBody: ResultBody{AuctionBuild{}}, OriginalInput: bytes.Clone(left.OriginalInput)}
	allocs := testing.AllocsPerRun(5, func() {
		if !left.EqualInputs(right) {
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
			if _, err := r.ReplayInputs(); !errors.Is(err, errProduction) {
				t.Fatalf("signed record: %v", err)
			}
			if _, err := MarshalSSZ(&r); !errors.Is(err, errProduction) {
				t.Fatalf("mixed production encoded: %v", err)
			}
		})
	}
	r := Record{Validator: &ValidatorBuild{}}
	r.Winner.Signature = NativeSignature{1}
	if _, err := r.ReplayInputs(); !errors.Is(err, errProduction) {
		t.Fatal("dropped a winner signature from a self build", err)
	}
}
