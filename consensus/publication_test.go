package consensus

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

func TestPublicationSuccessor(t *testing.T) {
	schedule, err := protocol.NewSchedule(1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	round := Round{
		Image:             &genesis.Image{Schedule: schedule},
		ParentPublication: common.Hash{1},
		Published:         l1source.Anchor{Number: 20, BeaconSlot: 40},
	}
	for _, tc := range []struct {
		number, slot uint64
		want         error
	}{
		{21, 40, l1source.ErrNotSuccessor},
		{21, 39, l1source.ErrNotSuccessor},
		{20, 48, l1source.ErrNotSuccessor},
		{19, 48, l1source.ErrNotSuccessor},
		{21, 48, nil},
	} {
		child := l1source.Anchor{Number: tc.number, BeaconSlot: tc.slot, BaseFee: big.NewInt(1), BlobFee: big.NewInt(2)}
		round.Planned = func(common.Hash) (l1source.Anchor, error) { return child, nil }
		c := protocol.BuildContext{ProtocolVersion: 1}
		c.PublicationPlan, err = round.Image.UpdateRoot(c, child)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := round.validatePlan(c, nil); !errors.Is(err, tc.want) {
			t.Errorf("UPDATE number=%d slot=%d: %v, want %v", tc.number, tc.slot, err, tc.want)
		}
	}
	round.Planned = func(common.Hash) (l1source.Anchor, error) { return round.Published, nil }
	if _, err := round.validatePlan(protocol.BuildContext{PublicationPlan: round.ParentPublication}, nil); err != nil {
		t.Fatal("INHERIT changed the existing anchor", err)
	}
}
