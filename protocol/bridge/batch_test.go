package bridge

import (
	"math"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestBatchPositions(t *testing.T) {
	// Eight messages per range fill both independent limits.
	parts := make([]Segment, 32)
	for i := range parts {
		parts[i] = Segment{Root: RootInput{Identity: RootIdentity{SourceDomain: common.Hash{1}, Root: common.Hash{byte(i % 2)}}},
			Range: MessageRange{StartNonce: uint64(31-i) * 8, Envelopes: make([][]byte, 8)}}
	}
	data, err := EncodeBatch(parts)
	if err != nil {
		t.Fatal(err)
	}
	got, err := BatchInputs(ExecuteMessagesMethod(), data)
	if err != nil || len(got.Roots) != 2 || len(got.Ranges) != 32 {
		t.Fatal("wrong batch shape", err)
	}
	for i, p := range got.Ranges {
		if p.StartNonce != uint64(31-i)*8 || p.RootIndex != uint32(i%2) || len(p.Envelopes) != 8 {
			t.Fatalf("range %d lost order", i)
		}
	}
	reject := func(in []Segment) {
		t.Helper()
		if _, err := EncodeBatch(in); err == nil {
			t.Fatal("accepted invalid positions")
		}
	}
	reject(append(parts, Segment{Root: parts[0].Root, Range: MessageRange{StartNonce: 256, Envelopes: [][]byte{{1}}}}))
	parts[0].Range.Envelopes = make([][]byte, 9)
	reject(parts)
	parts[0].Range.StartNonce = math.MaxUint64
	reject(parts[:1])
	parts[0].Range.StartNonce = parts[1].Range.StartNonce
	reject(parts[:2])
	parts[0].Root.Identity.SourceDomain = common.Hash{2}
	if _, err := EncodeBatch(parts[:2]); err != nil {
		t.Fatal("independent domains collided", err)
	}
}
