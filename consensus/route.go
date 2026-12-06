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
	roleSignatureProfile = 1
	maxRolePeerBytes     = 64
)

// Index zero denotes the single Validator. Sequencer indices start at one.
type RouteAuthority struct {
	ConsensusGenesis, ExecutionGenesis common.Hash
	Instance                           common.Hash
	Head                               protocol.Head
	Operators                          map[uint64]protocol.NativePublicKey
}

// RouteAuthority derives live transport rights from the installed member state.
func (n Round) RouteAuthority(halted bool) RouteAuthority {
	a := RouteAuthority{ConsensusGenesis: n.Image.Commitments.GenesisBlockID, ExecutionGenesis: n.Image.Commitments.ExecutionBlockHash, Instance: n.Image.ConsensusProfile().Instance, Head: n.Head}
	if halted {
		return a
	}
	a.Operators = map[uint64]protocol.NativePublicKey{0: n.Native.ValidatorKey}
	for index, m := range n.Native.Members {
		if m.Permission && !m.Exiting && !m.Exited {
			a.Operators[index] = m.Key
		}
	}
	return a
}

// AllowsRegisteredRoute checks the current operator and lifetime of a previously verified route.
func (a RouteAuthority) AllowsRegisteredRoute(r *protocol.RolePeerRecord, now uint64) bool {
	key, ok := a.Operators[r.Index]
	return ok && key == r.Operator && r.Issued <= now && now < r.Expires
}

func (a RouteAuthority) check(r *protocol.RolePeerRecord, peer []byte, now uint64) error {
	if !a.AllowsRegisteredRoute(r, now) || r.Instance != a.Instance || r.SignatureProfile != roleSignatureProfile || r.Role != protocol.RouteRole(r.Index) || len(peer) == 0 || len(peer) > maxRolePeerBytes || !bytes.Equal(r.Peer, peer) || r.Expires-r.Issued > protocol.RouteLifetimeSeconds {
		return errors.New("unauthorized role route")
	}
	return nil
}

func (a RouteAuthority) VerifyValidator(route protocol.SignedRoute, peer []byte, now uint64) error {
	if route.Record.Index != 0 {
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
	if err = protocol.VerifyNativeDigest(d[:], s.Signature[:], s.Record.Operator[:]); err != nil {
		return errors.New("invalid role routing signature")
	}
	return nil
}

var ErrRouteSignerUnauthorized = errors.New("route signer differs from authorized operator")

func (a RouteAuthority) Sign(ctx context.Context, s *rolesigner.Signer, index uint64, peer []byte, now uint64) (protocol.SignedRoute, error) {
	key := protocol.NativePublicKey(s.PublicKey())
	if permitted, ok := a.Operators[index]; !ok || permitted != key {
		return protocol.SignedRoute{}, ErrRouteSignerUnauthorized
	}
	return SignPeerRecord(ctx, s, a.Instance, index, peer, now)
}

// SignPeerRecord binds a transport identity for presentation to a receiver.
// Historical publication is authorized against the receiver's installed parent.
func SignPeerRecord(ctx context.Context, s *rolesigner.Signer, instance common.Hash, index uint64, peer []byte, now uint64) (protocol.SignedRoute, error) {
	r := protocol.RolePeerRecord{Instance: instance, Role: protocol.RouteRole(index), Index: index, Operator: protocol.NativePublicKey(s.PublicKey()), SignatureProfile: roleSignatureProfile, Peer: bytes.Clone(peer), Issued: now, Expires: now + protocol.RouteLifetimeSeconds}
	if len(peer) == 0 || len(peer) > maxRolePeerBytes || r.Expires <= now {
		return protocol.SignedRoute{}, errors.New("invalid peer record")
	}
	return s.SignPeerRecord(ctx, r)
}

// VerifyRecoveryRequest checks the historical parties to the installed decision.
func (a RouteAuthority) VerifyRecoveryRequest(r *protocol.Record, req protocol.RecoveryRequest, peer []byte, now uint64) error {
	selected, err := r.Selection.SelectionID()
	if err != nil || req.Selection != selected || req.Auction != r.Selection.AuctionID {
		return errors.New("different historical responsibility")
	}
	index := req.Route.Record.Index
	if index != 0 && index != r.Bid.SequencerIndex {
		return errors.New("not a party to this selection")
	}
	return a.VerifyRoute(req.Route, peer, now)
}
