package node

import (
	"errors"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func (n *Node) RouteAuthority() consensus.RouteAuthority {
	return n.round().RouteAuthority(n.halted)
}

func (n *Node) RecoveryRecord(req protocol.RecoveryRequest, peer []byte, now uint64) ([]byte, error) {
	if req.Height == 0 || req.Height > n.head.H {
		return nil, errors.New("decision not installed")
	}
	data, err := n.cl.Get(storage.RecordKey(req.Height))
	if err != nil {
		return nil, err
	}
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		return nil, err
	}
	native, err := n.NativeAtHead(r.Open.Parent)
	if err != nil {
		return nil, err
	}
	authority := (consensus.Round{Native: &native, Image: n.image, Head: r.Open.Parent, PublicKey: n.PublicKey}).RouteAuthority(false)
	if err := authority.VerifyRecoveryRequest(r, req, peer, now); err != nil {
		return nil, err
	}
	return data, nil
}
