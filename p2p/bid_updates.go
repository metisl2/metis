package p2p

import (
	"bufio"
	"context"
	"errors"
	"sync"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
)

const (
	bidRecorded     byte = 1
	bidLimitReached byte = 2
)

// ListenBidUpdates opens one host-wide intake for a signed Open. A response
// acknowledges a durable receipt only. Validation and selection follow intake.
func (d *AuctionCircuit) ListenBidUpdates(ctx context.Context, o protocol.Open, receive consensus.BidReceiver) func() {
	h := d.Host
	var window sync.RWMutex
	closed := false
	h.handleStream(ctx, BidUpdate, nil, func(_ context.Context, s network.Stream) error {
		frame, err := readObject(bufio.NewReader(s), requestFrame, BidUpdate.requestLimit, false, s.Scope())
		if err != nil {
			return err
		}
		id := s.Conn().RemotePeer()
		window.RLock()
		if closed {
			window.RUnlock()
			return errors.New("auction closed")
		}
		err = receive(string(id), func() (protocol.SignedBid, error) { return h.readBidUpdate(frame, id, o) })
		window.RUnlock()
		status := bidRecorded
		if errors.Is(err, rolesigner.ErrProposalLimit) {
			status = bidLimitReached
		} else if err != nil {
			return err
		}
		if err = writeFrame(s, responseFrame, []byte{status}, BidUpdate.responseLimit, false); err != nil {
			return err
		}
		return writeFrame(s, terminalFrame, nil, 0, false)
	})
	return func() {
		h.RemoveStreamHandler(h.IDFor(BidUpdate))
		window.Lock()
		closed = true
		window.Unlock()
	}
}

func (h *Host) readBidUpdate(frame *encodedObject, id peer.ID, o protocol.Open) (bid protocol.SignedBid, err error) {
	raw, err := frame.decode()
	if err != nil {
		return bid, err
	}
	var req RoleRequest
	if err = Decode(raw, &req); err != nil {
		return bid, err
	}
	if len(req.Body) > controlLimit || req.Route.Record.Role != protocol.SequencerRole {
		return bid, errors.New("invalid BidUpdate sender or size")
	}
	h.lock.RLock()
	a := h.authority
	h.lock.RUnlock()
	if a.Head != o.Parent || a.Instance != o.Instance {
		return bid, errors.New("stale auction authority")
	}
	if err = a.VerifyRoute(req.Route, []byte(id), routeTime()); err != nil {
		return bid, err
	}
	if err = Decode(req.Body, &bid); err != nil {
		return bid, err
	}
	if bid.Bid.SequencerIndex != req.Route.Record.SequencerIndex {
		return bid, errors.New("bid does not match route")
	}
	return bid, nil
}

// SendBidUpdate first reuses the Validator circuit that delivered the Open.
// Retry the same signed bytes via the authorized relays after an interruption.
func (h *Host) SendBidUpdate(ctx context.Context, gateways []peer.AddrInfo, validator peer.ID, route protocol.SignedRoute, bid protocol.SignedBid) error {
	body, err := protocol.MarshalSSZ(&bid)
	if err != nil {
		return err
	}
	if len(body) > controlLimit {
		return errors.New("oversized bid")
	}
	raw, err := protocol.MarshalSSZ(&RoleRequest{Route: route, Body: body})
	if err != nil {
		return err
	}
	send := func() error {
		result, err := h.Call(ctx, validator, BidUpdate, raw)
		if err != nil {
			return err
		}
		if len(result) == 1 {
			switch result[0] {
			case bidRecorded:
				return nil
			case bidLimitReached:
				return rolesigner.ErrProposalLimit
			}
		}
		return errors.New("unknown BidUpdate response")
	}
	if h.Network().Connectedness(validator) != network.NotConnected {
		err = send()
		if err == nil || errors.Is(err, rolesigner.ErrProposalLimit) {
			return err
		}
		if len(h.Network().ConnsToPeer(validator)) != 0 {
			// Avoid replacing a live Open or Reveal circuit.
			return err
		}
	}
	last := errors.New("no active validator circuit")
	for _, g := range gateways {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		routes, err := h.lookupCandidates(ctx, g, protocol.ValidatorRoute())
		if err == nil {
			_, err = h.connectCandidates(ctx, g, routes, validator)
		}
		if err == nil {
			err = send()
		}
		if err == nil || errors.Is(err, rolesigner.ErrProposalLimit) {
			return err
		}
		last = err
	}
	return last
}
