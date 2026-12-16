package p2p

import (
	"bufio"
	"context"
	"errors"
	"time"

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
	reads, cancel := context.WithDeadline(ctx, time.Unix(int64(o.BidDeadline+1), 0)) // #nosec G115 -- locally signed Open bounds the window
	round, _ := o.AuctionID()
	h.lock.Lock()
	h.updates = &updateWindow{round, reads}
	h.lock.Unlock()
	h.handleStream(reads, BidUpdate, nil, func(ctx context.Context, s network.Stream) error {
		if !h.allowedReverse(ctx, round) {
			return network.ErrNoConn
		}
		id := s.Conn().RemotePeer()
		err := receive(string(id), func(complete func() uint64) (protocol.SignedBid, error) {
			stop := context.AfterFunc(ctx, func() { _ = s.SetReadDeadline(time.Now()) })
			frame, err := readObject(bufio.NewReader(s), requestFrame, BidUpdate.requestLimit, false, s.Scope(), complete)
			stop()
			if err != nil {
				return protocol.SignedBid{}, err
			}
			return h.readBidUpdate(frame, id, o)
		})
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
		h.RemoveStreamHandler(BidUpdate.ID())
		h.lock.Lock()
		h.updates = nil
		h.lock.Unlock()
		cancel()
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
	if err = a.VerifyRoute(req.Route, []byte(id), frame.at); err != nil {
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
	send := func(c network.Conn) error {
		release, err := h.bindAuction(ctx, c, BidUpdate, bid.Bid.AuctionID, time.Now().Add(requestTimeout))
		if err != nil {
			return err
		}
		defer release()
		result, err := h.exchange(ctx, streamTarget{circuit: c}, BidUpdate, raw, nil)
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
	if c := h.validatorCircuit(ctx, validator); c != nil {
		err = send(c)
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
		var c network.Conn
		routes, err := h.lookupCandidates(ctx, g, protocol.ValidatorRoute())
		if err == nil {
			c, err = h.connectCandidates(ctx, g, routes, validator)
		}
		if err == nil {
			err = send(c)
		}
		if err == nil || errors.Is(err, rolesigner.ErrProposalLimit) {
			return err
		}
		last = err
	}
	return last
}
