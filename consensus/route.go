package consensus

import (
	"bytes"
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
)

const (
	maxRolePeerBytes = 64
)

// Registered operators can sync while temporarily ineligible. Only the signed
// Open and parent state can authorize participation in an auction.
type RouteAuthority struct {
	ConsensusGenesis, ExecutionGenesis common.Hash
	Instance                           common.Hash
	Head                               protocol.Head
	SignaturePolicy                    protocol.SignaturePolicy
	Validator                          protocol.KeyRecord
	Sequencers                         map[uint64]protocol.KeyRecord
	PublicKey                          func(protocol.KeyRecord) ([]byte, error)
}

// RouteAuthority derives live transport rights from the installed member state.
func (n Round) RouteAuthority(halted bool) RouteAuthority {
	a := RouteAuthority{ConsensusGenesis: n.Image.Commitments.GenesisBlockID, ExecutionGenesis: n.Image.Commitments.ExecutionBlockHash, Instance: n.Image.NetworkInstanceID(), Head: n.Head, SignaturePolicy: protocol.ImplementedAlgorithms()}
	if halted {
		return a
	}
	a.PublicKey = n.PublicKey
	a.Validator = n.Native.ValidatorKey
	a.Sequencers = make(map[uint64]protocol.KeyRecord, len(n.Native.Registered))
	for _, index := range n.Native.Registered {
		a.Sequencers[index] = n.Native.Members[index].Key
	}
	return a
}

func (a RouteAuthority) operator(id protocol.RouteIdentity) (protocol.KeyRecord, bool) {
	switch id.Role {
	case protocol.ValidatorRole:
		return a.Validator, id.SequencerIndex == 0 && a.Validator.KeyID != (protocol.Hash{})
	case protocol.SequencerRole:
		key, ok := a.Sequencers[id.SequencerIndex]
		return key, ok
	default:
		return protocol.KeyRecord{}, false
	}
}

// AllowsRegisteredRoute checks the current operator and lifetime of a previously verified route.
func (a RouteAuthority) AllowsRegisteredRoute(r *protocol.RolePeerRecord, now uint64) bool {
	key, ok := a.operator(r.Identity())
	return ok && key.KeyID == r.KeyID && a.SignaturePolicy.Allows(key.Algorithm) && r.Issued <= now && now < r.Expires
}

func (a RouteAuthority) check(r *protocol.RolePeerRecord, peer []byte, now uint64) error {
	if !a.AllowsRegisteredRoute(r, now) || r.Instance != a.Instance || len(peer) == 0 || len(peer) > maxRolePeerBytes || !bytes.Equal(r.Peer, peer) || r.Expires-r.Issued > protocol.RouteLifetimeSeconds {
		return errors.New("unauthorized role route")
	}
	return nil
}

func (a RouteAuthority) VerifyValidator(route protocol.SignedRoute, peer []byte, now uint64) error {
	if route.Record.Identity() != protocol.ValidatorRoute() {
		return errors.New("validator route required")
	}
	return a.VerifyRoute(route, peer, now)
}

func (a RouteAuthority) VerifyRoute(s protocol.SignedRoute, peer []byte, now uint64) error {
	if err := a.check(&s.Record, peer, now); err != nil {
		return err
	}
	d, err := s.Record.SigningDigest()
	if err != nil {
		return err
	}
	record, _ := a.operator(s.Record.Identity())
	key, err := record.Resolve(protocol.NetworkInstanceID(a.Instance), a.PublicKey)
	if err != nil {
		return errors.Join(protocol.ErrPublicKeyUnavailable, err)
	}
	if err = a.SignaturePolicy.VerifyDigest(protocol.SignDigest(d), s.Signature, key); err != nil {
		return errors.New("invalid role routing signature")
	}
	return nil
}

var ErrRouteSignerUnauthorized = errors.New("route signer differs from authorized operator")

func (a RouteAuthority) Sign(ctx context.Context, s *rolesigner.Signer, id protocol.RouteIdentity, peer []byte, now uint64) (protocol.SignedRoute, error) {
	key := s.Key()
	if permitted, ok := a.operator(id); !ok || permitted != key.Record(protocol.NetworkInstanceID(a.Instance)) || !a.SignaturePolicy.Allows(key.Algorithm) {
		return protocol.SignedRoute{}, ErrRouteSignerUnauthorized
	}
	return SignPeerRecord(ctx, s, a.Instance, id, peer, now)
}

// SignPeerRecord binds a transport identity for presentation to a receiver.
// Historical publication is authorized against the receiver's installed parent.
func SignPeerRecord(ctx context.Context, s *rolesigner.Signer, instance common.Hash, id protocol.RouteIdentity, peer []byte, now uint64) (protocol.SignedRoute, error) {
	if id != protocol.ValidatorRoute() && id.Role != protocol.SequencerRole {
		return protocol.SignedRoute{}, errors.New("invalid role identity")
	}
	r := protocol.RolePeerRecord{Instance: instance, Role: id.Role, SequencerIndex: id.SequencerIndex, KeyID: s.Key().ID(protocol.NetworkInstanceID(instance)), Peer: bytes.Clone(peer), Issued: now, Expires: now + protocol.RouteLifetimeSeconds}
	if len(peer) == 0 || len(peer) > maxRolePeerBytes || r.Expires <= now {
		return protocol.SignedRoute{}, errors.New("invalid peer record")
	}
	return s.SignPeerRecord(ctx, r)
}

// VerifyRecoveryRequest checks the historical parties to the installed decision.
func (a RouteAuthority) VerifyRecoveryRequest(r *protocol.Record, req protocol.RecoveryRequest, peer []byte, now uint64) error {
	selected, err := r.Selection.SelectionID()
	if err != nil || req.Height != r.Open.Height || req.Selection != selected || req.Auction != r.Selection.AuctionID {
		return errors.New("different historical responsibility")
	}
	id := req.Route.Record.Identity()
	if id != protocol.ValidatorRoute() && id != protocol.SequencerRoute(r.Winner.Bid.SequencerIndex) {
		return errors.New("not a party to this selection")
	}
	return a.VerifyRoute(req.Route, peer, now)
}
