package bridge

import (
	"math"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestBatchPositions(t *testing.T) {
	// 257 positions in 32 descending ranges, including nonce 256.
	parts := make([]Segment, 32)
	raw := vectors(t, "generic")[0].Canonical
	for i := range parts {
		count := uint64(257 + i%2)
		r := RootIdentity{BridgeVersion: 1, EpochCapacity: 300, EpochCount: count, RootGlobalCount: count, SourceDomain: common.Hash{1}, Root: common.Hash{byte(i % 2)}}
		parts[i] = Segment{Root: RootInput{Identity: r, AuthenticationEvidence: []byte{1}}, Range: RangeInput{StartNonce: uint64(31-i) * 8}}
		for range 8 {
			parts[i].Range.Envelopes = append(parts[i].Range.Envelopes, raw)
		}
	}
	parts[0].Range.Envelopes = append(parts[0].Range.Envelopes, raw)

	data, err := EncodeBatch(parts)
	if err != nil {
		t.Fatal(err)
	}
	got, err := BatchInputs(ExecuteMessagesMethod(), data)
	if err != nil || len(got.Ranges) != 32 {
		t.Fatal("wrong batch shape", err)
	}
	for i, p := range got.Ranges {
		if p.StartNonce != uint64(31-i)*8 || p.RootCount != uint64(257+i%2) || (i < 2) != (len(p.RootProof) > 0) || len(p.Messages) != len(parts[i].Range.Envelopes) {
			t.Fatalf("range %d lost order", i)
		}
	}
	got.Ranges[0].RootCount = 1
	if got.CheckPositions() == nil {
		t.Fatal("range beyond root")
	}
	if _, err := BatchInputs(ExecuteMessagesMethod(), append(data, 0)); err == nil {
		t.Fatal("trailing data")
	}

	reject := func(in []Segment) {
		t.Helper()
		if _, err := EncodeBatch(in); err == nil {
			t.Fatal("accepted invalid positions")
		}
	}
	reject(append(parts, Segment{Root: parts[0].Root, Range: RangeInput{StartNonce: 257, Envelopes: [][]byte{raw}}}))
	saved := parts[0].Range.Envelopes
	parts[0].Range.Envelopes = nil
	reject(parts)
	parts[0].Range.Envelopes = saved
	parts[0].Range.StartNonce = math.MaxUint64
	reject(parts[:1])
	parts[0].Range.StartNonce = parts[1].Range.StartNonce
	reject(parts[:2])
	parts[0].Root.Identity.SourceDomain = common.Hash{2}
	reject(parts[:2])
}
