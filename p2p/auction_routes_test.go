package p2p

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
)

func testWarmRoutes(t *testing.T, ctx context.Context, cores, gateways []*Host, gs []peer.AddrInfo, routes []protocol.SignedRoute, auth consensus.RouteAuthority) {
	v, s := cores[0], cores[1]
	defer func() { _ = v.Network().ClosePeer(s.ID()); _ = s.Network().ClosePeer(v.ID()) }()
	var cache AuctionRoutes
	defer cache.Close()
	cache.Roster(auth.Sequencers)
	prepare := func() *AuctionCircuit {
		d := &AuctionCircuit{Host: v, Gateways: gs, Route: routes[0]}
		cache.Prepare(ctx, d)
		return d
	}
	var opens atomic.Int32
	s.ServeBids(ctx, func(context.Context, peer.ID, protocol.SignedRoute, *protocol.SignedOpen) (protocol.SignedBid, error) {
		opens.Add(1)
		return protocol.SignedBid{}, nil
	}, nil)
	send := func(d *AuctionCircuit) error {
		o := protocol.Open{NetworkInstanceID: auth.Instance, Parent: auth.Head, Height: 1, BidDeadline: routeTime() + 2}
		return d.Bid(ctx, o, nil, func(_ string, read consensus.BidRead) error { _, err := read(routeTime); return err })
	}
	first := prepare()
	if first.circuit == nil || first.gateway != gs[0].ID || len(first.prepared[1]) == 0 {
		t.Fatal("cold discovery")
	}
	backup := gateways[1]
	defer backup.Handle(lookup, backup.lookupRoute)
	l := cache.targets[0].gateways[backup.ID()]
	t.Run("D1", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		backup.Handle(lookup, func(id peer.ID, body []byte) ([]byte, error) {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return backup.lookupRoute(id, body)
		})
		l.next = time.Time{}
		start := time.Now()
		hot := prepare()
		select {
		case <-entered:
		case <-time.After(time.Second):
			close(release)
			t.Fatal("no backup lookup")
		}
		err := send(hot)
		elapsed := time.Since(start)
		close(release)
		cache.workers.Wait()
		if err != nil || hot.circuit != first.circuit || opens.Load() != 1 {
			t.Fatal("hot path", err)
		}
		t.Log("Open before backup release", elapsed)
		backup.Handle(lookup, func(id peer.ID, body []byte) ([]byte, error) {
			time.Sleep(500 * time.Millisecond)
			return backup.lookupRoute(id, body)
		})
		l.next = time.Time{}
		start = time.Now()
		hot = prepare()
		if err = send(hot); err != nil {
			t.Fatal(err)
		}
		elapsed = time.Since(start)
		cache.workers.Wait()
		t.Log("Open with 500 ms backup", elapsed)
		if elapsed >= 500*time.Millisecond {
			t.Fatal("waited for backup")
		}
	})
	t.Run("D1 cold timeout retains completed routes", func(t *testing.T) {
		var cold AuctionRoutes
		cold.Roster(auth.Sequencers)
		defer cold.Close()
		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		backup.Handle(lookup, func(id peer.ID, body []byte) ([]byte, error) {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return backup.lookupRoute(id, body)
		})
		// A previous lookup is still pending when this preparation starts.
		cold.mu.Lock()
		pending := &routeLookup{}
		cold.targets[0].gateways[backup.ID()] = pending
		cold.lookup(ctx, v, gs[1], 0, pending)
		cold.mu.Unlock()
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		d := &AuctionCircuit{Host: v, Gateways: gs, Route: routes[0]}
		budget, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		cold.Prepare(budget, d)
		cold.mu.Lock()
		ready := len(cold.targets[0].gateways[gs[0].ID].routes)
		cold.mu.Unlock()
		if ready == 0 {
			t.Fatal("primary lookup did not complete")
		}
		if err := send(d); err != nil || d.gateway != gs[0].ID {
			t.Fatal("lost completed primary", err)
		}
	})
	t.Run("D5", func(t *testing.T) {
		for _, mode := range []string{"error", "empty", "expired"} {
			l.next = time.Time{}
			if mode == "expired" {
				l.routes = []protocol.SignedRoute{routes[1]}
				l.routes[0].Record.Expires = routeTime()
			}
			backup.Handle(lookup, func(peer.ID, []byte) ([]byte, error) {
				if mode == "empty" {
					return protocol.MarshalSSZ(&roleRoutes{})
				}
				return nil, errors.New("unavailable")
			})
			hot := prepare()
			if err := send(hot); err != nil || hot.circuit != first.circuit {
				t.Fatal(mode, err)
			}
			if mode == "expired" && len(hot.prepared[1]) > 0 {
				t.Fatal("expired fallback")
			}
			cache.workers.Wait()
		}
		release, err := v.bindAuction(ctx, first.circuit, Open, [32]byte{1}, time.Now().Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if _, err = v.dialCircuit(ctx, gs[1], s.ID(), nil); err == nil || first.circuit.IsClosed() {
			t.Fatal("replaced busy circuit")
		}
	})
	t.Run("D2", func(t *testing.T) {
		backup.Handle(lookup, backup.lookupRoute)
		l.next = time.Time{}
		prepare()
		cache.workers.Wait()
		if len(l.routes) == 0 {
			t.Fatal("no backup routes")
		}
		if err := v.Network().ClosePeer(gs[0].ID); err != nil {
			t.Fatal(err)
		}
		hot := prepare()
		if err := send(hot); err != nil || hot.gateway != gs[1].ID || hot.circuit.RemotePeer() != s.ID() || hot.circuit.ID() == first.circuit.ID() {
			t.Fatal("backup", err)
		}
		t.Log(hot.gateway, hot.circuit.RemotePeer(), hot.circuit.ID())
		if err := (Reservations{}).Ensure(ctx, v, gs[0], routes[0]); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("E4 frozen update window", func(t *testing.T) {
		hot := prepare()
		o := protocol.Open{NetworkInstanceID: auth.Instance, Parent: auth.Head, Height: 1, BidDeadline: routeTime() + 5}
		round, err := o.AuctionID()
		if err != nil {
			t.Fatal(err)
		}
		readBid := func(_ string, read consensus.BidRead) error { _, err := read(routeTime); return err }
		stop := hot.ListenBidUpdates(ctx, o, readBid)
		defer stop()
		if err := hot.Bid(ctx, o, nil, readBid); err != nil {
			t.Fatal(err)
		}
		st := v.track(hot.circuit)
		v.lock.RLock()
		epoch, count := st.confirmations, len(st.uses)
		v.lock.RUnlock()
		if count != 1 {
			t.Fatal("missing independent update duty", count)
		}
		if err := v.Network().ClosePeer(gs[0].ID); err != nil {
			t.Fatal(err)
		}
		v.refreshFailed(st, epoch)
		v.refreshFailed(st, epoch)
		if err := s.SendBidUpdate(ctx, gs, v.ID(), routes[1], protocol.SignedBid{Bid: protocol.Bid{AuctionID: round}}); err != nil {
			t.Fatal(err)
		}
		v.lock.RLock()
		remaining := len(st.uses)
		v.lock.RUnlock()
		if remaining != 1 {
			t.Fatal("extended or lost frozen window")
		}
		if err := v.Network().ClosePeer(gs[1].ID); err != nil {
			t.Fatal(err)
		}
		select {
		case <-st.ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("carrier loss left inner circuit live")
		}
		if !v.drainConnection(st) {
			t.Fatal("lost drain state")
		}
		for i := range gs {
			if err := (Reservations{}).Ensure(ctx, v, gs[i], routes[0]); err != nil {
				t.Fatal(err)
			}
		}
	})
	for _, before := range []bool{true, false} {
		name := "E4 after READY"
		if before {
			name = "E4 before READY"
		}
		t.Run(name, func(t *testing.T) {
			testFrozenSelection(t, ctx, v, s, gs[0], routes[0], before)
		})
	}
	t.Run("D3", func(t *testing.T) {
		hot := prepare()
		inactive := auth
		inactive.Sequencers = nil
		v.Update(inactive)
		defer v.Update(auth)
		if err := send(hot); err == nil {
			t.Fatal("revoked route")
		}
	})
	t.Run("D4", func(t *testing.T) {
		cache.Roster(nil)
		cache.Close()
		if len(cache.targets) != 0 || len(cache.slots) != 0 {
			t.Fatal("retained work")
		}
	})
}

func testEndpointReplacement(t *testing.T, ctx context.Context, cores []*Host, gateway *Host, gs []peer.AddrInfo, routes []protocol.SignedRoute, old protocol.SignedRoute, auth consensus.RouteAuthority) {
	v, seq := cores[0], cores[1]
	defer func() { _ = v.Network().ClosePeer(seq.ID()); _ = seq.Network().ClosePeer(v.ID()) }()
	defer gateway.Handle(lookup, gateway.lookupRoute)
	var calls atomic.Int32
	gateway.Handle(lookup, func(id peer.ID, raw []byte) ([]byte, error) {
		if calls.Add(1) == 1 {
			return protocol.MarshalSSZ(&roleRoutes{Routes: []protocol.SignedRoute{old}})
		}
		return gateway.lookupRoute(id, raw)
	})
	var cache AuctionRoutes
	cache.Roster(auth.Sequencers)
	defer cache.Close()
	prepare := func() *AuctionCircuit {
		d := &AuctionCircuit{Host: v, Gateways: gs, Route: routes[0]}
		cache.Prepare(ctx, d)
		cache.workers.Wait()
		return d
	}
	if d := prepare(); d.circuit != nil || len(d.prepared[0]) != 1 || calls.Load() != 1 {
		t.Fatal("expected only the unreachable signed endpoint")
	}
	if addrs := v.Peerstore().Addrs(peer.ID(old.Record.Peer)); len(addrs) != 0 {
		t.Fatalf("failed dial retained circuit addresses %v", addrs)
	}
	prepare()
	if calls.Load() != 2 {
		t.Fatal("exhausted routes did not trigger discovery")
	}
	d := prepare()
	if d.circuit == nil || d.circuit.RemotePeer() != seq.ID() || calls.Load() != 2 {
		t.Fatal("replacement not reused or redundant lookup")
	}
	if addrs := v.Peerstore().Addrs(seq.ID()); len(addrs) != 0 {
		t.Fatalf("successful dial retained circuit addresses %v", addrs)
	}
	seq.ServeBids(ctx, func(context.Context, peer.ID, protocol.SignedRoute, *protocol.SignedOpen) (protocol.SignedBid, error) {
		return protocol.SignedBid{}, errors.New("signer unavailable")
	}, nil)
	o := protocol.Open{NetworkInstanceID: auth.Instance, Parent: auth.Head, Height: 1, BidDeadline: routeTime() + 2}
	if err := d.Bid(ctx, o, nil, func(_ string, read consensus.BidRead) error { _, err := read(routeTime); return err }); err == nil || d.circuit.IsClosed() || calls.Load() != 2 {
		t.Fatal("expected Bid failure on a live circuit without inline discovery")
	}
	if next := prepare(); calls.Load() != 3 || next.circuit != d.circuit {
		t.Fatal("expected background discovery without losing the live circuit")
	}
}
