package node

import (
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
)

func (n *Node) publishAuction(r *protocol.AuctionRecord) {
	if n.OnPublicAuction == nil {
		return
	}
	plan, err := n.PublicPlan(r.Open.PublicationPlan)
	if err != nil {
		return
	}
	n.OnPublicAuction(r.PublicAuction(plan))
}

// VerifyPublicAuction authenticates an observation against the installed parent.
// Authenticating the plan commitment does not grant permission to use it for signing.
func (n *Node) VerifyPublicAuction(a *protocol.PublicAuction) error {
	return n.ObservePublicAuction(nil, a)
}

func (n *Node) ObservePublicAuction(prior, incoming *protocol.PublicAuction) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	parent, err := n.SourceInput(n.source.parentRoot)
	if err != nil {
		return err
	}
	return n.auction().ObservePublicAuction(prior, incoming, parent)
}
