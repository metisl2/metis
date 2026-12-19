package p2p

import (
	"bufio"
	"context"
	"errors"
	"iter"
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
	Host        *Host
	Gateways    []peer.AddrInfo
	Target      uint64
	Route       protocol.SignedRoute
	prepared    [][]protocol.SignedRoute
	gateway     peer.ID
	circuit     network.Conn
	onSuccess   func()
	onExhausted func()
}

// PrepareBids verifies both routes and opens the preferred available Circuit before Open.
// Circuit establishment stays serialized per target so changing relays cannot
// interrupt an active Open or its nested witness request.
func (d *AuctionCircuit) PrepareBids(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, ArchiveLookupTimeout)
	defer cancel()
	d.gateway, d.circuit = "", nil
	d.prepared = make([][]protocol.SignedRoute, len(d.Gateways))
	var wg sync.WaitGroup
	for i, g := range d.Gateways {
		if d.Host.Network().Connectedness(g.ID) == network.Connected {
			wg.Go(func() { d.prepared[i], _ = d.Host.lookupCandidates(ctx, g, protocol.SequencerRoute(d.Target)) })
		}
	}
	wg.Wait()
	d.prepare(ctx, d.prepared)
}

func (d *AuctionCircuit) PrepareRecovery(ctx context.Context) error {
	if !d.prepare(ctx, nil) {
		return errors.New("winner delivery circuit unavailable")
	}
	return nil
}

func (d *AuctionCircuit) prepare(ctx context.Context, cached [][]protocol.SignedRoute) bool {
	for i, attempt := range d.attempts(ctx, cached, "") {
		if attempt.err == nil {
			d.gateway, d.circuit = d.Gateways[i].ID, attempt.conn
			return true
		}
	}
	d.gateway, d.circuit = "", nil
	return false
}

// Preserve configured indices for route caches and fallback metrics.
func (d *AuctionCircuit) gatewayOrder(cached [][]protocol.SignedRoute) []int {
	order := make([]int, 0, len(d.Gateways))
	for i, g := range d.Gateways {
		if cached != nil && len(cached[i]) == 0 {
			continue
		}
		if d.Host.Network().Connectedness(g.ID) != network.Connected {
			continue
		}
		order = append(order, i)
		if g.ID == d.gateway && d.circuit != nil && !d.circuit.IsClosed() {
			order[0], order[len(order)-1] = i, order[0]
		}
	}
	return order
}

// Keep both budgets live through the exchange. Only Open can reuse the
// routes from preparation. Selection and recovery always look up fresh routes.
func (d *AuctionCircuit) attempts(ctx context.Context, cached [][]protocol.SignedRoute, provider peer.ID) iter.Seq2[int, candidateAttempt] {
	return func(yield func(int, candidateAttempt) bool) {
		order := d.gatewayOrder(cached)
		for pos, i := range order {
			g := d.Gateways[i]
			setup, stop := gatewayAttempt(ctx, len(order)-pos)
			routes, err := d.candidates(setup, i, cached, provider)
			attempted := false
			if err == nil {
				for attempt := range d.Host.candidateAttempts(setup, g, routes, "", d.circuit) {
					attempted = true
					if !yield(i, attempt) {
						stop()
						return
					}
				}
			}
			stop()
			// A failed lookup or an empty candidate set still counts as a failed
			// delivery attempt for the Selection journal.
			if !attempted {
				if err == nil {
					err = errors.New("no eligible sequencer endpoint")
				}
				if !yield(i, candidateAttempt{err: err}) {
					return
				}
			}
		}
	}
}

func gatewayAttempt(ctx context.Context, remaining int) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && remaining > 1 {
		return context.WithTimeout(ctx, time.Until(deadline)/time.Duration(remaining))
	}
	return context.WithCancel(ctx)
}

func (d *AuctionCircuit) candidates(ctx context.Context, i int, cached [][]protocol.SignedRoute, provider peer.ID) ([]protocol.SignedRoute, error) {
	var routes []protocol.SignedRoute
	if cached == nil {
		var err error
		routes, err = d.Host.lookupCandidates(ctx, d.Gateways[i], protocol.SequencerRoute(d.Target))
		if err != nil {
			return nil, err
		}
	} else {
		routes = slices.Clone(cached[i])
	}
	// The winning provider takes precedence over a prepared candidate.
	if provider == "" && d.circuit != nil && !d.circuit.IsClosed() {
		provider = d.circuit.RemotePeer()
	}
	if j := slices.IndexFunc(routes, func(r protocol.SignedRoute) bool { return peer.ID(r.Record.Peer) == provider }); j > 0 {
		routes[0], routes[j] = routes[j], routes[0]
	}
	return routes, nil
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
	round, err := o.AuctionID()
	if err != nil {
		return err
	}
	last := errors.New("no connected gateway")
	for i, attempt := range d.attempts(ctx, d.prepared, "") {
		if attempt.err != nil {
			last = attempt.err
			continue
		}
		if !d.Host.openAuthorized(&o, &attempt.route) {
			last = errors.New("stale Open route")
			continue
		}
		until, _ := attempt.ctx.Deadline()
		release, err := d.Host.bindAuction(attempt.ctx, attempt.conn, Open, round, until)
		if err != nil {
			last = err
			continue
		}
		// Reserve the signed window before the first Bid can arrive.
		updates := d.Host.holdUpdates(attempt.conn, round)
		_, err = d.Host.exchange(attempt.ctx, streamTarget{circuit: attempt.conn}, Open, req, func(r *bufio.Reader, scope network.StreamScope) error {
			return d.receiveBid(attempt, o, receive, r, scope)
		})
		if err != nil && updates != nil {
			updates()
		}
		release()
		if err == nil {
			d.gateway, d.circuit = d.Gateways[i].ID, attempt.conn
			if d.onSuccess != nil {
				d.onSuccess()
			}
			d.recordFallback(ctx, i, "bid")
			return nil
		}
		last = err
	}
	if d.onExhausted != nil {
		d.onExhausted()
	}
	return last
}

func (d AuctionCircuit) recordFallback(ctx context.Context, gateway int, operation string) {
	if t := d.Host.metrics.Load(); t != nil && gateway > 0 {
		t.Fallbacks.WithLabelValues(operation).Inc()
		telemetry.Log(ctx, slog.LevelInfo, "fallback gateway served auction", "operation", operation)
	}
}

func (d AuctionCircuit) Reveal(ctx context.Context, delivery consensus.DirectDelivery) (*protocol.CircuitWindow, error) {
	req, err := protocol.MarshalSSZ(&selectionRequest{Route: d.Route, Packet: SelectionPacket{Record: *delivery.Record, Plan: delivery.Plan}})
	if err != nil {
		return nil, err
	}
	cutoff := time.Unix(int64(delivery.Deadline+1), 0) // #nosec G115 -- signed reveal cutoff
	windowCtx, cancel := context.WithDeadline(ctx, cutoff)
	defer cancel()
	last := errors.New("no connected gateway")
	for i, attempt := range d.attempts(windowCtx, nil, peer.ID(delivery.Provider)) {
		var window *protocol.CircuitWindow
		err := attempt.err
		if err == nil {
			until, _ := attempt.ctx.Deadline()
			var release func()
			release, err = d.Host.bindAuction(ctx, attempt.conn, deliveryStream, delivery.Record.Selection.AuctionID, until)
			if err == nil {
				window, err = d.Host.Deliver(ctx, attempt.ctx, attempt.conn, d.Gateways[i].ID, req, delivery.Record.Selection.AuctionID, delivery.Deadline, delivery.Receive)
				release()
			}
		}
		if journalErr := delivery.RecordExchange(window, err != nil); journalErr != nil {
			return nil, journalErr
		}
		if err == nil {
			d.recordFallback(ctx, i, "reveal")
			return window, nil
		}
		last = err
	}
	return nil, last
}

// Scope the return path to this Open and its post-ACK updates. Concurrent
// Open handlers for the same Validator must not overwrite each other's path.
type openCircuitKey struct{}

// Enumerate admitted alternatives only after the Open circuit is lost.
// Never hold the connection lock across a reverse exchange.
func (h *Host) validatorCircuits(ctx context.Context, validator peer.ID) iter.Seq[network.Conn] {
	return func(yield func(network.Conn) bool) {
		open, _ := ctx.Value(openCircuitKey{}).(network.Conn)
		if open != nil && open.RemotePeer() == validator && open.LocalPeer() == h.ID() && !open.IsClosed() && !yield(open) {
			return
		}
		for _, c := range h.Network().ConnsToPeer(validator) {
			if c == open || c.IsClosed() || !h.gate.circuit(c.RemoteMultiaddr()) {
				continue
			}
			h.lock.RLock()
			st := h.connections[c.ID()]
			available := st != nil && st.admitted && !st.replacing && st.drained == nil
			h.lock.RUnlock()
			if available && !yield(c) {
				return
			}
		}
	}
}

func (h *Host) ServeBids(ctx context.Context, bid func(context.Context, peer.ID, protocol.SignedRoute, *protocol.SignedOpen) (protocol.SignedBid, error), afterAck func(context.Context, peer.ID, protocol.SignedOpen, protocol.SignedBid)) {
	h.handleStream(ctx, Open, nil, func(ctx context.Context, s network.Stream) error {
		ctx = context.WithValue(ctx, openCircuitKey{}, s.Conn())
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
		candidates, err := selected(ctx, id, req.Route, &req.Packet)
		if err == nil {
			err = h.acceptOperation(ctx, deliveryStream, req.Packet.Record.Selection.AuctionID, time.Time{})
		}
		return candidates, err
	})
}

func (h *Host) ServeRecovery(recoverDecision func(peer.ID, protocol.RecoveryRequest) ([]byte, error)) {
	h.handle(context.Background(), Recover, func(ctx context.Context, id peer.ID, raw []byte) ([]byte, error) {
		var q protocol.RecoveryRequest
		if err := Decode(raw, &q); err != nil {
			return nil, err
		}
		raw, err := recoverDecision(id, q)
		if err == nil {
			err = h.acceptOperation(ctx, Recover, q.Auction, time.Time{})
		}
		return raw, err
	})
}

func (h *Host) openAuthorized(o *protocol.Open, r *protocol.RolePeerRecord) bool {
	h.lock.RLock()
	defer h.lock.RUnlock()
	return h.authority.Head == o.Parent && h.authority.Instance == o.NetworkInstanceID && h.authority.AllowsRegisteredRoute(r, routeTime())
}

func (d *AuctionCircuit) receiveBid(attempt candidateAttempt, o protocol.Open, receive consensus.BidReceiver, r *bufio.Reader, scope network.StreamScope) error {
	return receive(string(attempt.conn.RemotePeer()), func(complete func() uint64) (bid protocol.SignedBid, err error) {
		frame, err := readObject(r, responseFrame, Open.responseLimit, Open.compressResponse, scope, complete)
		if err != nil {
			return bid, err
		}
		d.Host.lock.RLock()
		a := d.Host.authority
		d.Host.lock.RUnlock()
		if a.Head != o.Parent || a.Instance != o.NetworkInstanceID || !a.AllowsRegisteredRoute(&attempt.route, frame.at) {
			return bid, errors.New("stale bid response route")
		}
		raw, err := frame.decode()
		if err == nil {
			err = Decode(raw, &bid)
		}
		return bid, err
	})
}
