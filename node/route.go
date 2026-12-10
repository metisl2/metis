package node

import (
	"errors"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
)

func (n *Node) RouteAuthority() consensus.RouteAuthority {
	return n.round().RouteAuthority(n.halted)
}

func (n *Node) RecoveryRecord(req protocol.RecoveryRequest, peer []byte, now uint64) ([]byte, error) {
	if req.Height == 0 || req.Height > n.head.H {
		return nil, errors.New("decision not installed")
	}
	data, err := n.Records().InstalledRecord(req.Height)
	if err != nil {
		return nil, err
	}
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		return nil, err
	}
	// Installation authenticated these openings against the original parent.
	// Retained signed history can serve its parties after parent state rotation.
	network := protocol.NetworkInstanceID(r.Open.Instance)
	bidder, validator := r.SignerKeys[0], r.SignerKeys[1]
	profile, _ := n.image.ProfilesAt(req.Height)
	authority := consensus.RouteAuthority{
		Instance: r.Open.Instance, SignaturePolicy: protocol.SignaturePolicyFor(profile), PublicKey: n.PublicKey,
		Operators: map[uint64]protocol.KeyRecord{
			0:                           validator.Record(network),
			r.Winner.Bid.SequencerIndex: bidder.Record(network),
		},
	}
	if err := authority.VerifyRecoveryRequest(r, req, peer, now); err != nil {
		return nil, err
	}
	return data, nil
}
