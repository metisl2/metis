package p2p

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

type SelectionPacket struct {
	Record protocol.AuctionRecord
	Plan   []byte `ssz-max:"1024"`
}

type selectionRequest struct {
	Route  protocol.SignedRoute
	Packet SelectionPacket
}

type RoleRequest struct {
	Route protocol.SignedRoute
	Body  []byte `ssz-max:"65536"`
}

type AuctionRef struct {
	Height    uint64
	Auction   common.Hash
	Selection common.Hash
	Round     uint64
}

type AuctionEnvelope struct {
	Route   protocol.SignedRoute
	Auction protocol.PublicAuction
}

type ActiveAuctionInventory struct {
	RecoveryRoot common.Hash
	Refs         []AuctionRef `ssz-max:"3"`
}

func AuctionReference(a *protocol.PublicAuction) (AuctionRef, error) {
	id, selection, err := a.Identities()
	return AuctionRef{Height: a.Open.Height, Auction: id, Selection: selection, Round: a.Recovery.DecisionRecoveryRound}, err
}
