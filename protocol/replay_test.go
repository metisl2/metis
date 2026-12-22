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

func TestReplayRecordEqualInputsNil(t *testing.T) {
	invalid := &ReplayRecord{Decision: AuctionDecision{Predicate: InvalidKeyRevealPredicate}}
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
	zero := &ReplayRecord{}
	fault := func(index uint8) *ReplayRecord {
		return &ReplayRecord{Decision: AuctionDecision{
			Predicate: InvalidKeyRevealPredicate,
			Evidence: DecisionEvidence{Variant: KeyRevealFaultEvidenceSelector,
				Data: KeyRevealFaultLocator{Index: index, Stage: KeyRevealFaultSequence}},
		}}
	}
	maxInput := make([]byte, MaxCandidateBytes)
	oversize := &ReplayRecord{OriginalInput: make([]byte, MaxCandidateBytes+1)}
	missing := &ReplayRecord{Decision: AuctionDecision{Predicate: InvalidKeyRevealPredicate}}
	for _, tc := range []struct {
		name string
		a, b *ReplayRecord
	}{
		{"empty input", zero, &ReplayRecord{OriginalInput: []byte{}}},
		{"open", zero, &ReplayRecord{Open: Open{Attempt: 1}}},
		{"bid", zero, &ReplayRecord{Winner: ReplayBid{Bid: Bid{Amount: 1}}}},
		{"descriptor", zero, &ReplayRecord{Winner: ReplayBid{Descriptor: ObjectDescriptor{OriginalByteLength: 1}}}},
		{"selection", zero, &ReplayRecord{Selection: Selection{SignedTime: 1}}},
		{"header", zero, &ReplayRecord{Header: ResultHeader{Height: 1}}},
		{"body", zero, &ReplayRecord{Decision: AuctionDecision{DecisionWindowStart: 1}}},
		{"input bytes", &ReplayRecord{OriginalInput: []byte{1, 2}}, &ReplayRecord{OriginalInput: []byte{1, 3}}},
		{"max input", &ReplayRecord{OriginalInput: maxInput}, &ReplayRecord{OriginalInput: bytes.Clone(maxInput)}},
		{"same fault", fault(0), fault(0)},
		{"different fault", fault(0), fault(1)},
		{"missing fault", zero, missing},
		{"invalid locator", zero, fault(MaxKeyRevealsPerCandidate)},
		{"unexpected fault", zero, &ReplayRecord{Decision: AuctionDecision{Evidence: fault(0).Decision.Evidence}}},
		{"unknown selector", zero, &ReplayRecord{Decision: AuctionDecision{Evidence: DecisionEvidence{Variant: 2}}}},
		{"explicit none", zero, &ReplayRecord{Decision: AuctionDecision{Evidence: DecisionEvidence{Data: dynssz.None{}}}}},
		{"noncomparable data", zero, &ReplayRecord{Decision: AuctionDecision{Evidence: DecisionEvidence{Data: []byte{1}}}}},
		{"oversize after mismatch", &ReplayRecord{Header: ResultHeader{Height: 1}}, oversize},
		{"both invalid", missing, oversize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Self-comparison distinguishes invalid records from ordinary mismatches.
			for _, pair := range [][2]*ReplayRecord{{tc.a, tc.b}, {tc.b, tc.a}, {tc.b, tc.b}} {
				a, b := pair[0], pair[1]
				left, leftErr := HashTreeRoot(&a.Decision)
				right, rightErr := HashTreeRoot(&b.Decision)
				if leftErr == nil && rightErr == nil && a.Decision.Equal(b.Decision) != (left == right) {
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
	left := &ReplayRecord{OriginalInput: make([]byte, MaxCandidateBytes)}
	right := &ReplayRecord{OriginalInput: bytes.Clone(left.OriginalInput)}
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
			replay := ReplayRecord{Validator: r.Validator, Open: r.Open, Winner: ReplayBid{r.Winner.Bid, r.Winner.Descriptor}, Selection: r.Selection, Decision: r.Decision}
			if _, err := replay.ResultBody(); !errors.Is(err, errProduction) {
				t.Fatalf("replay record: %v", err)
			}
		})
	}
	r := Record{Validator: &ValidatorBuild{}}
	r.Winner.Signature = NativeSignature{1}
	if _, err := r.ReplayInputs(); !errors.Is(err, errProduction) {
		t.Fatal("dropped a winner signature from a self build", err)
	}
}
