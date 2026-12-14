package p2p

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
)

// AuctionCircuit delivers one sequencer's auction messages through its authorized gateways.
type AuctionCircuit struct {
	Host     *Host
	Gateways []peer.AddrInfo
	Target   uint64
	Route    protocol.SignedRoute
	prepared [][]protocol.SignedRoute
}

// PrepareBids verifies both routes and opens the preferred available Circuit before Open.
// Circuit establishment stays serialized per target so changing relays cannot
// interrupt an active Open or its nested witness request.
func (d *AuctionCircuit) PrepareBids(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, ArchiveLookupTimeout)
	defer cancel()
	d.prepared = make([][]protocol.SignedRoute, len(d.Gateways))
	var wg sync.WaitGroup
	for i, g := range d.Gateways {
		if d.Host.Network().Connectedness(g.ID) == network.Connected {
			wg.Go(func() { d.prepared[i], _ = d.Host.lookupCandidates(ctx, g, protocol.SequencerRoute(d.Target)) })
		}
	}
	wg.Wait()
	for i, g := range d.Gateways {
		if len(d.prepared[i]) > 0 {
			if _, err := d.Host.connectCandidates(ctx, g, d.prepared[i], ""); err == nil {
				break
			}
		}
	}
}

func (d AuctionCircuit) canBidThrough(i int) bool {
	return (d.prepared == nil || len(d.prepared[i]) > 0) && d.Host.Network().Connectedness(d.Gateways[i].ID) == network.Connected
}

// Keep time for the next eligible gateway inside the same signed cutoff.
func (d AuctionCircuit) gatewayAttempt(ctx context.Context, i int, available func(int) bool) (context.Context, context.CancelFunc) {
	for j := i + 1; j < len(d.Gateways); j++ {
		if available(j) {
			deadline, _ := ctx.Deadline()
			return context.WithTimeout(ctx, time.Until(deadline)/2)
		}
	}
	return context.WithCancel(ctx)
}

func (d *AuctionCircuit) Bid(ctx context.Context, o protocol.Open, sig protocol.NativeSignature, receive consensus.BidReceiver) error {
	ctx, cancel := context.WithDeadline(ctx, time.Unix(int64(o.BidDeadline+1), 0)) // #nosec G115 -- locally signed Open bounds the window
	defer cancel()
	body, err := protocol.MarshalSSZ(&protocol.SignedOpen{Open: o, Signature: sig})
	if err != nil {
		return err
	}
	req, err := protocol.MarshalSSZ(&RoleRequest{Route: d.Route, Body: body})
	if err != nil {
		return err
	}
	last := errors.New("no connected gateway")
	for i, g := range d.Gateways {
		if !d.canBidThrough(i) {
			continue
		}
		attempt, stop := d.gatewayAttempt(ctx, i, d.canBidThrough)
		err = nil
		var routes []protocol.SignedRoute
		if d.prepared == nil {
			routes, err = d.Host.lookupCandidates(attempt, g, protocol.SequencerRoute(d.Target))
		} else {
			routes = d.prepared[i]
		}
		if err == nil {
			err = d.exchangeBids(attempt, g, routes, req, o, receive)
		}
		stop()
		if err == nil {
			d.recordFallback(ctx, i, "bid")
			return nil
		}
		last = err
	}
	return last
}

func (d AuctionCircuit) recordFallback(ctx context.Context, gateway int, operation string) {
	if t := d.Host.metrics.Load(); t != nil && gateway > 0 {
		t.Fallbacks.WithLabelValues(operation).Inc()
		telemetry.Log(ctx, slog.LevelInfo, "fallback gateway served auction", "operation", operation)
	}
}

func (d *AuctionCircuit) exchangeBids(ctx context.Context, g peer.AddrInfo, routes []protocol.SignedRoute, req []byte, o protocol.Open, receive consensus.BidReceiver) error {
	last := errors.New("no reachable bid provider")
	for attempt := range d.Host.candidateAttempts(ctx, g, routes, "") {
		if attempt.err != nil {
			last = attempt.err
			continue
		}
		_, err := d.Host.exchange(attempt.ctx, attempt.id, Open, req, func(r *bufio.Reader, scope network.StreamScope) error {
			return receive(string(attempt.id), func(complete func() uint64) (bid protocol.SignedBid, err error) {
				frame, err := readObject(r, responseFrame, Open.responseLimit, Open.compressResponse, scope, complete)
				if err != nil {
					return bid, err
				}
				d.Host.lock.RLock()
				a := d.Host.authority
				d.Host.lock.RUnlock()
				if a.Head != o.Parent || a.Instance != o.Instance || !a.AllowsRegisteredRoute(&attempt.route, frame.at) {
					return bid, errors.New("stale bid response route")
				}
				raw, err := frame.decode()
				if err == nil {
					err = Decode(raw, &bid)
				}
				return bid, err
			})
		})
		if err == nil {
			return nil
		}
		last = err
	}
	return last
}

func (d AuctionCircuit) PrepareRecovery(ctx context.Context) error {
	for _, g := range d.Gateways {
		if d.Host.Network().Connectedness(g.ID) == network.Connected {
			if _, err := d.Host.Resolve(ctx, g, protocol.SequencerRoute(d.Target)); err == nil {
				return nil
			}
		}
	}
	return errors.New("winner delivery circuit unavailable")
}

func (d AuctionCircuit) Reveal(ctx context.Context, delivery consensus.DirectDelivery) (*protocol.CircuitWindow, error) {
	req, err := protocol.MarshalSSZ(&selectionRequest{Route: d.Route, Packet: SelectionPacket{Record: *delivery.Record, Plan: delivery.Plan}})
	if err != nil {
		return nil, err
	}
	cutoff := time.Unix(int64(delivery.Deadline+1), 0) // #nosec G115 -- signed reveal cutoff
	windowCtx, cancel := context.WithDeadline(ctx, cutoff)
	defer cancel()
	connected := func(i int) bool { return d.Host.Network().Connectedness(d.Gateways[i].ID) == network.Connected }
	var last error
	for i, g := range d.Gateways {
		if !connected(i) {
			continue
		}
		setup, stop := d.gatewayAttempt(windowCtx, i, connected)
		routes, err := d.Host.lookupCandidates(setup, g, protocol.SequencerRoute(d.Target))
		if err != nil {
			stop()
			if journalErr := delivery.RecordExchange(nil, true); journalErr != nil {
				return nil, journalErr
			}
			last = err
			continue
		}
		// Prefer the endpoint whose bid was received, even if a new route
		// was registered before Selection. Resolve again on every recovery.
		preferred := peer.ID(delivery.Provider)
		if j := slices.IndexFunc(routes, func(r protocol.SignedRoute) bool { return peer.ID(r.Record.Peer) == preferred }); j > 0 {
			routes[0], routes[j] = routes[j], routes[0]
		}
		attempted := false
		for attempt := range d.Host.candidateAttempts(setup, g, routes, "") {
			attempted = true
			var window *protocol.CircuitWindow
			err := attempt.err
			if err == nil {
				window, err = d.Host.Deliver(ctx, attempt.ctx, attempt.id, g.ID, req, delivery.Deadline, delivery.Receive)
			}
			if journalErr := delivery.RecordExchange(window, err != nil); journalErr != nil {
				stop()
				return nil, journalErr
			}
			if err != nil {
				last = err
				continue
			}
			stop()
			d.recordFallback(ctx, i, "reveal")
			return window, nil
		}
		stop()
		if !attempted {
			last = errors.New("no eligible winner endpoint before reveal cutoff")
			if err := delivery.RecordExchange(nil, true); err != nil {
				return nil, err
			}
		}
	}
	if last == nil {
		last = errors.New("no connected gateway")
	}
	return nil, last
}

func (h *Host) ServeBids(ctx context.Context, bid func(context.Context, peer.ID, protocol.SignedRoute, *protocol.SignedOpen) (protocol.SignedBid, error), afterAck func(context.Context, peer.ID, protocol.SignedOpen, protocol.SignedBid)) {
	h.handleStream(ctx, Open, nil, func(ctx context.Context, s network.Stream) error {
		var open protocol.SignedOpen
		var signed protocol.SignedBid
		err := h.serve(ctx, s, Open, func(ctx context.Context, id peer.ID, data []byte) ([]byte, error) {
			var req RoleRequest
			if err := Decode(data, &req); err != nil {
				return nil, err
			}
			if err := Decode(req.Body, &open); err != nil {
				return nil, err
			}
			var err error
			signed, err = bid(ctx, id, req.Route, &open)
			if err != nil {
				return nil, err
			}
			return protocol.MarshalSSZ(&signed)
		})
		if err == nil && afterAck != nil {
			afterAck(ctx, s.Conn().RemotePeer(), open, signed)
		}
		return err
	})
}

func (h *Host) ServeSelections(ctx context.Context, selected func(context.Context, peer.ID, protocol.SignedRoute, *SelectionPacket) (<-chan []byte, error)) {
	h.HandleDelivery(ctx, func(ctx context.Context, id peer.ID, data []byte) (<-chan []byte, error) {
		var req selectionRequest
		if err := Decode(data, &req); err != nil {
			return nil, err
		}
		return selected(ctx, id, req.Route, &req.Packet)
	})
}

func (h *Host) ServeRecovery(recoverDecision func(peer.ID, protocol.RecoveryRequest) ([]byte, error)) {
	h.Handle(Recover, func(id peer.ID, raw []byte) ([]byte, error) {
		var q protocol.RecoveryRequest
		if err := Decode(raw, &q); err != nil {
			return nil, err
		}
		return recoverDecision(id, q)
	})
}
