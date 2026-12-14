package consensus

import (
	"testing"

	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
)

func TestRouteAuthorityHistoricalParties(t *testing.T) {
	v, zero, winner, replacement := validatorSigner(t, t.TempDir(), 1), validatorSigner(t, t.TempDir(), 2), validatorSigner(t, t.TempDir(), 3), validatorSigner(t, t.TempDir(), 4)
	a := RouteAuthority{SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Profile), Sequencers: map[uint64]protocol.KeyRecord{}}
	keys := map[protocol.KeyRecord][]byte{}
	a.PublicKey = func(k protocol.KeyRecord) ([]byte, error) { return keys[k], nil }
	for _, s := range []*rolesigner.Signer{v, zero, winner, replacement} {
		keys[s.Key().Record(protocol.NetworkInstanceID(a.Instance))] = s.PublicKey()
		defer func() { _ = s.Close() }()
	}
	a.Validator = v.Key().Record(protocol.NetworkInstanceID(a.Instance))
	a.Sequencers[0] = zero.Key().Record(protocol.NetworkInstanceID(a.Instance))
	a.Sequencers[64] = winner.Key().Record(protocol.NetworkInstanceID(a.Instance))
	record := &protocol.Record{Open: protocol.Open{Height: 1}}
	record.Winner.Bid.SequencerIndex = 64
	id, err := record.Selection.SelectionID()
	if err != nil {
		t.Fatal(err)
	}
	peer := []byte("historical")
	for _, tc := range []struct {
		s               *rolesigner.Signer
		identity        protocol.RouteIdentity
		accept, recover bool
	}{
		{v, protocol.ValidatorRoute(), true, true},
		{winner, protocol.SequencerRoute(64), true, true},
		{zero, protocol.SequencerRoute(0), true, false},
		{zero, protocol.ValidatorRoute(), false, false},
		{v, protocol.SequencerRoute(0), false, false},
		{v, protocol.RouteIdentity{Role: protocol.ValidatorRole, SequencerIndex: 64}, false, false},
		{replacement, protocol.SequencerRoute(64), false, false},
	} {
		// Sign even unauthorized claims to exercise identity checks separately
		// from the ability to produce a valid ML-DSA signature.
		route, err := tc.s.SignPeerRecord(t.Context(), protocol.RolePeerRecord{
			Role: tc.identity.Role, SequencerIndex: tc.identity.SequencerIndex, KeyID: tc.s.Key().ID(protocol.NetworkInstanceID(a.Instance)), Peer: peer, Issued: 1, Expires: 11,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = a.VerifyRoute(route, peer, 2); (err == nil) != tc.accept {
			t.Fatal("live route", tc.identity, err)
		}
		req := protocol.RecoveryRequest{Route: route, Height: 1, Selection: id, Auction: record.Selection.AuctionID}
		if err = a.VerifyRecoveryRequest(record, req, peer, 2); (err == nil) != tc.recover {
			t.Fatal("historical party", tc.identity, err)
		}
		if tc.recover {
			req.Selection[0] ^= 1
			if err = a.VerifyRecoveryRequest(record, req, peer, 2); err == nil {
				t.Fatal("different selection", tc.identity)
			}
		}
	}
	old, err := a.Sign(t.Context(), winner, protocol.SequencerRoute(64), peer, 1)
	if err != nil {
		t.Fatal(err)
	}
	live := a
	live.Sequencers = map[uint64]protocol.KeyRecord{0: a.Sequencers[0], 64: replacement.Key().Record(protocol.NetworkInstanceID(a.Instance))}
	if live.VerifyRoute(old, peer, 2) == nil || a.VerifyRoute(old, peer, 2) != nil {
		t.Fatal("key rotation crossed the history boundary")
	}
}
