package p2p

import (
	"context"
	"errors"
	"log/slog"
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
			wg.Go(func() { d.prepared[i], _ = d.Host.lookupCandidates(ctx, g, d.Target) })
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

func (d AuctionCircuit) Bid(ctx context.Context, o protocol.Open, sig protocol.NativeSignature, receive func(func() (protocol.SignedBid, error)) error) error {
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
		attempt := ctx
		stop := func() {}
		for j := i + 1; j < len(d.Gateways); j++ {
			if d.canBidThrough(j) {
				deadline, _ := ctx.Deadline()
				attempt, stop = context.WithTimeout(ctx, time.Until(deadline)/2)
				break
			}
		}
		var id peer.ID
		if d.prepared == nil {
			id, err = d.Host.Resolve(attempt, g, d.Target)
		} else {
			id, err = d.Host.connectCandidates(attempt, g, d.prepared[i], "")
		}
		if err == nil {
			_, err = d.Host.Exchange(attempt, id, Open, req, func(read func() ([]byte, error)) error {
				return receive(func() (protocol.SignedBid, error) {
					var bid protocol.SignedBid
					raw, err := read()
					if err != nil {
						return bid, err
					}
					err = Decode(raw, &bid)
					return bid, err
				})
			})
		}
		stop()
		if err == nil {
			if t := d.Host.metrics.Load(); t != nil && i > 0 {
				t.Fallbacks.WithLabelValues("bid").Inc()
				telemetry.Log(ctx, slog.LevelInfo, "fallback gateway served auction", "operation", "bid")
			}
			return nil
		}
		last = err
	}
	return last
}
func (d AuctionCircuit) PrepareRecovery(ctx context.Context) error {
	for _, g := range d.Gateways {
		if d.Host.Network().Connectedness(g.ID) == network.Connected {
			if _, err := d.Host.Resolve(ctx, g, d.Target); err == nil {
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
	var last error
	for i, g := range d.Gateways {
		if d.Host.Network().Connectedness(g.ID) != network.Connected {
			continue
		}
		var window *protocol.CircuitWindow
		id, err := d.Host.Resolve(ctx, g, d.Target)
		if err == nil {
			window, err = d.Host.Deliver(ctx, id, g.ID, req, delivery.Deadline, delivery.Receive)
		}
		if journalErr := delivery.RecordExchange(window, err != nil); journalErr != nil {
			return nil, journalErr
		}
		if err != nil {
			last = err
			continue
		}
		if t := d.Host.metrics.Load(); t != nil && i > 0 {
			t.Fallbacks.WithLabelValues("reveal").Inc()
			telemetry.Log(ctx, slog.LevelInfo, "fallback gateway served auction", "operation", "reveal")
		}
		return window, nil
	}
	if last == nil {
		last = errors.New("no connected gateway")
	}
	return nil, last
}

func (h *Host) ServeBids(ctx context.Context, bid func(context.Context, peer.ID, protocol.SignedRoute, *protocol.SignedOpen) (protocol.SignedBid, error)) {
	h.handle(ctx, Open, func(ctx context.Context, id peer.ID, data []byte) ([]byte, error) {
		var req RoleRequest
		if err := Decode(data, &req); err != nil {
			return nil, err
		}
		var open protocol.SignedOpen
		if err := Decode(req.Body, &open); err != nil {
			return nil, err
		}
		signed, err := bid(ctx, id, req.Route, &open)
		if err != nil {
			return nil, err
		}
		return protocol.MarshalSSZ(&signed)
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
