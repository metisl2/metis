package protocol_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

func TestKeyRevealFaultEvidenceSchema(t *testing.T) {
	raw, err := os.ReadFile("../spec/state/key-reveal.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		FaultLocator struct {
			DecisionEvidenceUnion map[string]string
		}
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	selectors := schema.FaultLocator.DecisionEvidenceUnion
	if len(selectors) != 2 || selectors["0"] != "None" ||
		selectors[strconv.Itoa(protocol.KeyRevealFaultEvidenceSelector)] != "KeyRevealFaultLocator" {
		t.Fatalf("published fault evidence selectors differ from ResultBody: %v", selectors)
	}
}

func TestResultBodyVectors(t *testing.T) {
	encoded, err := os.ReadFile("../spec/testvectors/result-body.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Valid []struct {
			Kind      uint8
			Start     uint64
			SSZ, Root string
			BlockID   string `json:"block_id"`
		}
		Invalid map[string]string
	}
	if err := json.Unmarshal(encoded, &vectors); err != nil {
		t.Fatal(err)
	}
	hash := func(i byte) common.Hash { return common.Hash(bytes.Repeat([]byte{i}, 32)) }
	for _, v := range vectors.Valid {
		raw, err := hex.DecodeString(v.SSZ)
		if err != nil {
			t.Fatal(err)
		}
		var body protocol.ResultBody
		if err := protocol.UnmarshalSSZ(&body, raw); err != nil {
			t.Fatal(err)
		}
		if body.DecisionWindowStart != v.Start || body.OpenRoot != hash(1) || body.ExecutionHash != hash(4) {
			t.Fatal("decoded different Result fields")
		}
		actual, err := protocol.MarshalSSZ(&body)
		if err != nil || !bytes.Equal(actual, raw) {
			t.Fatal("different ResultBody wire encoding", err)
		}
		root, err := protocol.HashTreeRoot(&body)
		if err != nil || hex.EncodeToString(root[:]) != v.Root {
			t.Fatal("different ResultBody root", err)
		}
		header := protocol.ResultHeader{
			NetworkID: hash(5), Kind: v.Kind, Height: 9, Time: v.Start + 2,
			ParentID: hash(6), ConsensusRoot: hash(7), ExecutionHash: hash(4), BodyRoot: root,
		}
		headerRoot, err := protocol.HashTreeRoot(&header)
		if err != nil {
			t.Fatal(err)
		}
		var domain protocol.BlockIDDomain
		copy(domain[:], "METIS_BLOCK_ID")
		id := protocol.DeriveBlockID(protocol.HeaderRoot(headerRoot), domain)
		if hex.EncodeToString(id[:]) != v.BlockID {
			t.Fatal("different BlockID")
		}
	}
	for name, wire := range vectors.Invalid {
		t.Run(name, func(t *testing.T) {
			raw, err := hex.DecodeString(wire)
			if err != nil {
				t.Fatal(err)
			}
			if err := protocol.UnmarshalSSZ(new(protocol.ResultBody), raw); err == nil {
				t.Fatal("accepted invalid ResultBody")
			}
		})
	}
}

func TestDecisionDeadline(t *testing.T) {
	const maxTime = math.MaxUint64
	for _, tc := range []struct {
		name                                       string
		original, originalEnd, window, start, want uint64
	}{
		{"original", 10, 12, 2, 10, 12},
		{"original zero", 0, 2, 2, 0, 2},
		{"earlier", 10, 12, 2, 9, 0},
		{"original interior", 10, 12, 2, 11, 0},
		{"minimum equality", 10, 12, 2, 13, 0},
		{"first legal recovery", 10, 12, 2, 14, 16},
		{"mismatched original end", 10, 13, 2, 10, 0},
		{"original overflow", maxTime - 1, 0, 2, maxTime - 1, 0},
		{"minimum overflow", maxTime - 2, maxTime, 2, 10, 0},
		{"recovered deadline overflow", 10, 12, 2, maxTime - 1, 0},
		{"maximum original deadline", maxTime - 2, maxTime, 2, maxTime - 2, maxTime},
		{"maximum recovered deadline", 10, 12, 2, maxTime - 2, maxTime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := protocol.DecisionDeadline(protocol.Open{RevealWindow: tc.window},
				protocol.Selection{SignedTime: tc.original, RevealDeadline: tc.originalEnd}, tc.start)
			if got != tc.want || (err != nil) != (tc.want == 0) {
				t.Fatalf("deadline = %d, %v", got, err)
			}
		})
	}
}

func TestCompatibleDecisionWindow(t *testing.T) {
	open := protocol.Open{RevealWindow: 2}
	for _, tc := range []struct {
		known, result uint64
		want          bool
	}{
		{20, 20, true},
		{20, 19, false},
		{20, 22, false},
		{20, 23, false},
		{20, 24, true},
		{math.MaxUint64 - 2, math.MaxUint64, false},
	} {
		if got := protocol.CompatibleDecisionWindow(open, tc.known, tc.result); got != tc.want {
			t.Errorf("known start %d, result start %d: got %t, want %t", tc.known, tc.result, got, tc.want)
		}
	}
}

func TestResultBodyEqual(t *testing.T) {
	missing := protocol.ResultBody{Predicate: protocol.InvalidKeyRevealPredicate}
	invalid := protocol.ResultBody{
		Predicate: protocol.InvalidKeyRevealPredicate,
		Evidence: protocol.DecisionEvidence{Variant: protocol.KeyRevealFaultEvidenceSelector,
			Data: protocol.KeyRevealFaultLocator{Index: protocol.MaxKeyRevealsPerCandidate, Stage: protocol.KeyRevealFaultPoP}},
	}
	for _, body := range []protocol.ResultBody{missing, invalid} {
		if !body.Equal(body) {
			t.Fatal("identical fields compared unequal")
		}
		if _, err := body.KeyRevealFault(); !errors.Is(err, protocol.ErrKeyRevealFaultLocator) {
			t.Fatalf("invalid evidence passed validation: %v", err)
		}
		if _, err := body.MarshalSSZ(); !errors.Is(err, protocol.ErrKeyRevealFaultLocator) {
			t.Fatalf("invalid evidence passed encoding: %v", err)
		}
	}

	locator := protocol.KeyRevealFaultLocator{Stage: protocol.KeyRevealFaultPoP}
	fault := protocol.DecisionEvidence{Variant: protocol.KeyRevealFaultEvidenceSelector, Data: locator}
	unknown := protocol.DecisionEvidence{Data: []byte{1}}
	for _, tc := range []struct {
		name        string
		left, right protocol.DecisionEvidence
		want        bool
	}{
		{"same locator", fault, fault, true},
		{"different locator", fault, protocol.DecisionEvidence{Variant: fault.Variant, Data: protocol.KeyRevealFaultLocator{Stage: protocol.KeyRevealFaultSequence}}, false},
		{"different selector", fault, protocol.DecisionEvidence{Data: locator}, false},
		{"different type", fault, protocol.DecisionEvidence{Variant: fault.Variant, Data: []byte{1}}, false},
		{"unsupported slices", unknown, protocol.DecisionEvidence{Data: []byte{1}}, false},
		{"different slices", unknown, protocol.DecisionEvidence{Data: []byte{2}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := protocol.ResultBody{Evidence: tc.left}, protocol.ResultBody{Evidence: tc.right}
			if a.Equal(b) != tc.want || b.Equal(a) != tc.want {
				t.Fatalf("expected equality in both directions to be %v", tc.want)
			}
		})
	}
}
