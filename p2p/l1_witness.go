package p2p

import (
	"context"
	"errors"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/protocol"
)

type l1WitnessRequest struct {
	Route   protocol.SignedRoute
	Auction common.Hash
}

// ServeL1Witness exposes witnesses only to authorized Sequencers on a Core
// circuit. The caller supplies the proof for the currently offered auction.
func (h *Host) ServeL1Witness(ctx context.Context, witness func(common.Hash) ([]byte, error)) {
	h.handle(ctx, l1Witness, func(ctx context.Context, id peer.ID, raw []byte) ([]byte, error) {
		var req l1WitnessRequest
		if err := Decode(raw, &req); err != nil {
			return nil, err
		}
		if req.Route.Record.Role != protocol.SequencerRole {
			return nil, errors.New("L1 witness requires a sequencer route")
		}
		h.lock.RLock()
		err := h.authority.VerifyRoute(req.Route, []byte(id), routeTime())
		h.lock.RUnlock()
		if err != nil {
			return nil, err
		}
		if !h.allowedReverse(ctx, req.Auction) {
			return nil, network.ErrNoConn
		}
		return witness(req.Auction)
	})
}

// FetchL1Witness shares the caller's remaining auction window across relays.
func (h *Host) FetchL1Witness(ctx context.Context, gateways []peer.AddrInfo, validator peer.ID, route protocol.SignedRoute, id common.Hash) ([]byte, error) {
	req, err := protocol.MarshalSSZ(&l1WitnessRequest{Route: route, Auction: id})
	if err != nil {
		return nil, err
	}
	fetch := func(c network.Conn) ([]byte, error) {
		release, err := h.bindAuction(ctx, c, l1Witness, id, time.Now().Add(requestTimeout))
		if err != nil {
			return nil, err
		}
		defer release()
		return h.exchange(ctx, streamTarget{circuit: c}, l1Witness, req, nil)
	}
	last := errors.New("no available L1 witness circuit")
	// The Open already arrived over an authenticated circuit. Reuse it before
	// resolving another relay so the active Bid stream is not disturbed.
	if c := h.validatorCircuit(ctx, validator); c != nil {
		raw, err := fetch(c)
		if err == nil {
			return raw, nil
		}
		last = err
		if len(h.Network().ConnsToPeer(validator)) != 0 {
			// Resolve may close the existing circuit when switching relays.
			// Leave a live Open stream intact and let its sender retry.
			return nil, last
		}
	}
	for _, g := range gateways {
		if ctx.Err() != nil {
			break
		}
		if h.Network().Connectedness(g.ID) != network.Connected {
			continue
		}
		routes, err := h.lookupCandidates(ctx, g, protocol.ValidatorRoute())
		var c network.Conn
		if err == nil {
			c, err = h.connectCandidates(ctx, g, routes, validator)
		}
		if err == nil {
			var raw []byte
			raw, err = fetch(c)
			if err == nil {
				return raw, nil
			}
		}
		last = err
	}
	return nil, errors.Join(last, ctx.Err())
}
