package bridge

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
)

func TestMessageStatus(t *testing.T) {
	v, err := jsonfile.Read[struct {
		MessageID, Slot common.Hash
		Status          struct{ None, Succeeded, CancelledByRecipient, CancelledByRetirement, Disabled MessageStatus }
		Terminal        []MessageStatus
	}]("../../spec/testvectors/bridge/message-status.json")
	if err != nil {
		t.Fatal(err)
	}
	if got := MessageStatusSlot(v.MessageID); got != v.Slot {
		t.Fatal("incorrect proof key", got)
	}
	if v.Status.None != StatusNone || v.Status.Succeeded != StatusSucceeded || v.Status.CancelledByRecipient != StatusCancelledByRecipient || v.Status.CancelledByRetirement != StatusCancelledByRetirement || v.Status.Disabled != StatusDisabled {
		t.Fatal(v.Status)
	}
	for word := int64(0); word <= 4; word++ {
		packed := word
		if MessageStatus(word) == StatusCancelledByRetirement {
			packed |= 42 << 8
		}
		status, err := DecodeMessageStatus(big.NewInt(packed))
		if err != nil || int64(status) != word || status.IsTerminal() != (status == v.Terminal[0] || status == v.Terminal[1] || status == v.Terminal[2]) {
			t.Fatal(word, status, err)
		}
	}
	for _, n := range []uint64{1, 42, ^uint64(0)} {
		packed := new(big.Int).Lsh(new(big.Int).SetUint64(n), 8)
		packed.Or(packed, big.NewInt(3))
		r, err := DecodeResult(packed)
		if err != nil || r.Code != StatusCancelledByRetirement || r.Cutoff != n {
			t.Fatal(n, r, err)
		}
	}
	for _, bad := range []*big.Int{nil, big.NewInt(-1), big.NewInt(3), big.NewInt(5), big.NewInt(257), new(big.Int).Lsh(big.NewInt(1), 128)} {
		if _, err := DecodeMessageStatus(bad); err == nil {
			t.Fatal("invalid status accepted", bad)
		}
	}
}
