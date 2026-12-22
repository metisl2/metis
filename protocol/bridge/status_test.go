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
		Status          struct{ None, Succeeded, Failed, Disabled MessageStatus }
		Terminal        []MessageStatus
	}]("../../spec/testvectors/bridge/message-status.json")
	if err != nil {
		t.Fatal(err)
	}
	if got := (RefundEntitlement{MessageID: v.MessageID}).Slots()[0]; got != v.Slot {
		t.Fatal("incorrect proof key", got)
	}
	if v.Status.None != StatusNone || v.Status.Succeeded != StatusSucceeded || v.Status.Failed != StatusFailed || v.Status.Disabled != StatusDisabled {
		t.Fatal(v.Status)
	}
	for word := int64(0); word <= 3; word++ {
		status, err := DecodeMessageStatus(big.NewInt(word))
		if err != nil || int64(status) != word || status.IsTerminal() != (status == v.Terminal[0] || status == v.Terminal[1]) {
			t.Fatal(word, status, err)
		}
	}
	for _, bad := range []*big.Int{nil, big.NewInt(-1), big.NewInt(4), big.NewInt(257), new(big.Int).Lsh(big.NewInt(1), 128)} {
		if _, err := DecodeMessageStatus(bad); err == nil {
			t.Fatal("invalid status accepted", bad)
		}
	}
}
