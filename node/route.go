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
	network := protocol.NetworkInstanceID(r.Open.NetworkInstanceID)
	bidder, validator := r.SignerKeys[0], r.SignerKeys[1]
	version := n.image.Schedule.VersionAt(r.Open.ExecutionTime)
	authority := consensus.RouteAuthority{
		Instance: r.Open.NetworkInstanceID, SignaturePolicy: n.image.Schedule.Rules(version).Signing, PublicKey: n.PublicKey,
		Validator: validator.Record(network), Sequencers: map[uint64]protocol.KeyRecord{
			r.Winner.Bid.SequencerIndex: bidder.Record(network),
		},
	}
	if err := authority.VerifyRecoveryRequest(r, req, peer, now); err != nil {
		return nil, err
	}
	return data, nil
}
