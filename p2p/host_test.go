package p2p

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha3"
	"errors"
	"io"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	relayproto "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/proto"

	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/sec"
	"github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/state"
)

func TestCoreGatewayEndpoints(t *testing.T) {
	peers := make([]peer.AddrInfo, 2)
	for i := range peers {
		key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		peers[i].ID, err = peer.IDFromPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
	}
	peers[0].Addrs = []ma.Multiaddr{ma.StringCast("/ip6/::1/udp/4100/quic-v1"), ma.StringCast("/ip6/::1/tcp/4100")}
	for _, tc := range []struct {
		name, endpoint string
		valid          bool
	}{
		{"IPv4 TCP", "/ip4/127.0.0.1/tcp/4200", true},
		{"missing endpoint", "", false},
		{"wildcard", "/ip4/0.0.0.0/tcp/4200", false},
		{"unassigned port", "/ip6/::1/udp/0/quic-v1", false},
		{"DNS", "/dns4/localhost/tcp/4200", false},
		{"relay instead of direct endpoint", "/ip4/127.0.0.1/tcp/4200/p2p/" + peers[0].ID.String() + "/p2p-circuit", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peers[1].Addrs = nil
			if tc.endpoint != "" {
				peers[1].Addrs = []ma.Multiaddr{ma.StringCast(tc.endpoint)}
			}
			_, err := newCoreGate(peers)
			if (err == nil) != tc.valid {
				t.Fatalf("endpoint %q: %v", tc.endpoint, err)
			}
		})
	}
}

// InterceptPeerDial runs after Connect publishes the route and before the
// swarm reads it. Finish the previous connection's Identify cleanup here.
type delayedDisconnectGate struct {
	coreGate
	store   peerstore.AddrBook
	pending atomic.Bool
}

func (g *delayedDisconnectGate) InterceptPeerDial(p peer.ID) bool {
	if _, gateway := g.coreGate[p]; !gateway && g.pending.Swap(false) {
		// A disconnect can already have promoted the new addresses. Identify
		// expires these too when the hidden peer announces no listen addresses.
		g.store.UpdateAddrs(p, peerstore.RecentlyConnectedAddrTTL, peerstore.TempAddrTTL)
		g.store.UpdateAddrs(p, peerstore.TempAddrTTL, 0)
	}
	return g.coreGate.InterceptPeerDial(p)
}

func TestDedicatedRelays(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	image := testgenesis.Approved(t)
	native, err := image.BidState()
	if err != nil {
		t.Fatal(err)
	}
	round := consensus.Round{Image: image, Native: &native}
	keys := make(map[protocol.KeyRecord][]byte)
	round.PublicKey = func(ref protocol.KeyRecord) ([]byte, error) { return keys[ref], nil }
	auth := round.RouteAuthority(false)
	var signers []*rolesigner.Signer
	for i := range 2 {
		k, err := ethcrypto.ToECDSA(common.LeftPadBytes([]byte{byte(i + 1)}, 32))
		if err != nil {
			t.Fatal(err)
		}
		key := (testkeys.Key{Private: k}).PublicKey()
		ref := key.Record(protocol.NetworkInstanceID(auth.Instance))
		keys[ref] = key.PublicKey
		s, err := testkeys.Open(t.TempDir(), k, l1source.Reference{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		signers = append(signers, s)
	}
	create := func(addr ma.Multiaddr, gs []peer.AddrInfo) *Host {
		k, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		var tcpListen ma.Multiaddr
		if addr != nil {
			tcpListen = ma.StringCast("/ip4/127.0.0.1/tcp/0")
		}
		h, err := NewHost(k, auth, addr, tcpListen, gs, addr != nil)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	t.Run("C2 reservation stream on two live transports", func(t *testing.T) {
		listen := ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1")
		core, relay := create(listen, nil), create(listen, nil)
		defer func() { _ = core.Close() }()
		defer func() { _ = relay.Close() }()
		g := peer.AddrInfo{ID: relay.ID(), Addrs: relay.Addrs()}
		r, e := auth.Sign(ctx, signers[0], protocol.ValidatorRoute(), []byte(core.ID()), routeTime())
		if e != nil {
			t.Fatal(e)
		}
		held := Reservations{}
		if e = held.Ensure(ctx, core, g, r); e != nil {
			t.Fatal(e)
		}
		l := held[g.ID]
		backup, e := New(relay.Peerstore().PrivKey(g.ID), auth, listen, nil)
		if e != nil {
			t.Fatal(e)
		}
		defer func() { _ = backup.Close() }()
		if e = backup.Connect(ctx, peer.AddrInfo{ID: core.ID(), Addrs: core.Addrs()}); e != nil {
			t.Fatal(e)
		}
		deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		for len(core.ProgressPaths(g.ID)) != 2 {
			select {
			case <-deadline.Done():
				t.Fatal("missing secondary connection")
			case <-core.Progress():
			}
		}
		l.renewAt = time.Now()
		held[g.ID] = l
		relay.lock.Lock()
		done := make(chan error, 1)
		go func() { done <- held.Ensure(deadline, core, g, r) }()
		actual := ""
		for actual == "" && deadline.Err() == nil {
			for _, c := range core.Network().ConnsToPeer(g.ID) {
				for _, stream := range c.GetStreams() {
					if stream.Protocol() == relayproto.ProtoIDv2Hop {
						actual = c.ID()
					}
				}
			}
			runtime.Gosched()
		}
		relay.lock.Unlock()
		if e = <-done; e != nil || actual != l.Connection() || len(core.ProgressPaths(g.ID)) != 2 {
			t.Fatal(actual, l.Connection(), e)
		}
	})
	var gs []peer.AddrInfo
	var gateways []*Host
	for i := range 2 {
		h := create(ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"), nil)
		gateways = append(gateways, h)
		addrs := h.Addrs()
		if i == 1 {
			// Only the configured TCP endpoint is reachable at the backup.
			addrs = []ma.Multiaddr{ma.StringCast("/ip4/127.0.0.1/udp/1/quic-v1")}
			for _, a := range h.Addrs() {
				if _, err := a.ValueForProtocol(ma.P_TCP); err == nil {
					addrs = append(addrs, a)
				}
			}
		}
		gs = append(gs, peer.AddrInfo{ID: h.ID(), Addrs: addrs})
	}
	t.Cleanup(func() {
		if gateways[1] != nil {
			_ = gateways[1].Close()
		}
	})
	t.Run("TCP fallback requires the configured address and authenticated peer", func(t *testing.T) {
		a, b := gs[0].ID, gs[1].ID
		var tcpA ma.Multiaddr
		for _, addr := range gateways[0].Addrs() {
			if _, err := addr.ValueForProtocol(ma.P_TCP); err == nil {
				tcpA = addr
			}
		}
		if tcpA == nil {
			t.Fatal("gateway A has no TCP listener")
		}
		// Only B is configured at this TCP endpoint. The listener actually belongs to A.
		core := create(nil, []peer.AddrInfo{
			{ID: a, Addrs: []ma.Multiaddr{gs[1].Addrs[0]}},
			{ID: b, Addrs: []ma.Multiaddr{tcpA}},
		})
		defer func() { _ = core.Close() }()
		if len(core.Addrs()) != 0 || slices.ContainsFunc(core.Network().ListenAddresses(), func(addr ma.Multiaddr) bool {
			return !addr.Equal(ma.StringCast("/p2p-circuit"))
		}) {
			t.Fatal("hidden core listens or advertises a direct endpoint")
		}
		peerAt := func(id peer.ID) peer.AddrInfo { return peer.AddrInfo{ID: id, Addrs: []ma.Multiaddr{tcpA}} }
		err := core.Connect(ctx, peerAt(a))
		if !errors.Is(err, swarm.ErrGaterDisallowedConnection) {
			t.Fatalf("expected the gate to reject A at B's configured TCP address: %v", err)
		}
		err = core.Connect(ctx, peerAt(b))
		var mismatch sec.ErrPeerIDMismatch
		if !errors.As(err, &mismatch) || mismatch.Expected != b || mismatch.Actual != a {
			t.Fatalf("expected TCP Noise identity mismatch: %v", err)
		}
		if len(core.Network().Peers()) != 0 {
			t.Fatal("a rejected TCP connection reached the swarm")
		}
	})
	var cores []*Host
	var routes []protocol.SignedRoute
	var cleanup delayedDisconnectGate
	for i := range 2 {
		h := create(nil, gs)
		cores = append(cores, h)
		defer func() { _ = h.Close() }()
		if i == 0 {
			// Install before the hidden validator opens its first connection.
			cleanup.coreGate, cleanup.store = h.gate, h.Peerstore()
			if err := swarm.WithConnectionGater(&cleanup)(h.Network().(*swarm.Swarm)); err != nil {
				t.Fatal(err)
			}
		}
		id := protocol.ValidatorRoute()
		if i > 0 {
			id = protocol.SequencerRoute(uint64(i - 1))
		}
		r, err := auth.Sign(t.Context(), signers[i], id, []byte(h.ID()), uint64(time.Now().Unix()))
		if err != nil {
			t.Fatal(err)
		}
		metrics, err := telemetry.New(ctx, telemetry.Config{}, "sequencer", io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		h.SetTelemetry(metrics)
		routes = append(routes, r)
		held := make(Reservations)
		invalid := r
		invalid.Record.Peer = nil
		if err := held.Ensure(ctx, h, gs[0], invalid); err == nil || testutil.CollectAndCount(metrics.Reservations) != 0 {
			t.Fatal("failed route registration counted as a reservation")
		}
		for _, g := range gs {
			if err = held.Ensure(ctx, h, g, r); err != nil {
				t.Fatal(err)
			}
		}
		if testutil.ToFloat64(metrics.Reservations.WithLabelValues("create", "ok")) != 2 {
			t.Fatal("missing relay reservations")
		}
		t.Run("C4 independent expirations", func(t *testing.T) {
			g := gs[0]
			l := held[g.ID]
			now := time.Now()
			if !l.Valid(auth, now) || !l.renewAt.Before(l.expires) {
				t.Fatal("reservation TTL")
			}
			l.renewAt = now.Add(-time.Second)
			l.expires = now.Add(time.Second)
			held[g.ID] = l
			canceled, stop := context.WithCancel(ctx)
			stop()
			if err := held.Ensure(canceled, h, g, r); err == nil {
				t.Fatal("canceled renewal succeeded")
			}
			saved := held[g.ID]
			if saved.expires != l.expires || !saved.Valid(auth, now) || saved.Valid(auth, l.expires) {
				t.Fatal("failed renewal extended or revoked capacity")
			}
			if err := held.Ensure(ctx, h, g, r); err != nil || !held[g.ID].expires.After(l.expires) {
				t.Fatal("relay renewal failed", err)
			}
			l = held[g.ID]
			l.route.Record.Expires = routeTime()
			held[g.ID] = l
			if l.Valid(auth, time.Now()) {
				t.Fatal("expired route admitted")
			}
			if err := held.Ensure(ctx, h, g, r); err != nil || held[g.ID].expires != l.expires || !held[g.ID].Valid(auth, time.Now()) {
				t.Fatal("registration changed reservation", err)
			}
		})
	}
	for i, want := range []string{"quic-v1", "tcp"} {
		conns := cores[0].Network().ConnsToPeer(gs[i].ID)
		if len(conns) == 0 || conns[0].ConnState().Transport != want {
			t.Fatalf("relay %d transport, wanted %s: %v", i, want, conns)
		}
	}
	tcp := cores[0].Network().ConnsToPeer(gs[1].ID)[0]
	connState := tcp.ConnState()
	if tcp.RemotePeer() != gs[1].ID || !tcp.RemoteMultiaddr().Equal(gs[1].Addrs[1]) || connState.Security != noise.ID || connState.StreamMultiplexer != yamux.ID {
		t.Fatalf("unexpected TCP fallback endpoint or negotiation: %s %s %+v", tcp.RemotePeer(), tcp.RemoteMultiaddr(), connState)
	}
	t.Run("warm routes", func(t *testing.T) { testWarmRoutes(t, ctx, cores, gateways, gs, routes, auth) })
	t.Run("auction paths", func(t *testing.T) { testAuctionPaths(t, ctx, cores, gateways, gs, routes, auth, &cleanup) })
	t.Run("TestBidUpdateCircuitLossDuringExchange", func(t *testing.T) { testReverseCircuitLoss(t, ctx, cores, gateways, gs, routes[1]) })
	t.Run("TestWarmRouteEndpointReplacement", func(t *testing.T) {
		old := create(nil, gs)
		defer func() { _ = old.Close() }()
		route, err := auth.Sign(ctx, signers[1], protocol.SequencerRoute(0), []byte(old.ID()), routes[1].Record.Issued-1)
		if err != nil {
			t.Fatal(err)
		}
		testEndpointReplacement(t, ctx, cores, gateways[0], gs[:1], routes, route, auth)
	})
	t.Run("slow connected primary", func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		defer close(release)
		o := protocol.Open{NetworkInstanceID: auth.Instance, Height: 1, BidDeadline: routeTime() + 2}
		cores[1].ServeBids(ctx, func(_ context.Context, _ peer.ID, _ protocol.SignedRoute, packet *protocol.SignedOpen) (protocol.SignedBid, error) {
			if packet.Open != o {
				return protocol.SignedBid{}, errors.New("changed Open on retry")
			}
			if calls.Add(1) == 1 {
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return protocol.SignedBid{}, nil
		}, nil)
		circuit := AuctionCircuit{Host: cores[0], Gateways: gs, Target: 0, Route: routes[0]}
		circuit.PrepareBids(ctx)
		if conns := cores[0].Network().ConnsToPeer(cores[1].ID()); len(conns) != 1 || !cores[0].isReady(conns[0]) {
			t.Fatal("primary circuit did not complete Status before Open")
		}
		receipts := 0
		err := circuit.Bid(ctx, o, nil, func(provider string, read consensus.BidRead) error {
			_, err := read(routeTime)
			if err == nil {
				receipts++
			}
			return err
		})
		if err != nil || receipts != 1 || calls.Load() != 2 || cores[0].Network().Connectedness(gs[0].ID) != network.Connected {
			t.Fatalf("bid calls=%d receipts=%d err=%v", calls.Load(), receipts, err)
		}
	})
	t.Run("prepare recovery on fresh circuit", func(t *testing.T) {
		if err := cores[0].Network().ClosePeer(cores[1].ID()); err != nil {
			t.Fatal(err)
		}
		circuit := AuctionCircuit{Host: cores[0], Gateways: gs, Target: 0, Route: routes[0]}
		if err := circuit.PrepareRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		if conns := cores[0].Network().ConnsToPeer(cores[1].ID()); len(conns) != 1 || !cores[0].isReady(conns[0]) {
			t.Fatal("recovery circuit did not complete Status")
		}
	})
	t.Run("BidUpdate route, reconnect and response codes", func(t *testing.T) {
		v, seq := cores[0], cores[1]
		circuit := AuctionCircuit{Host: v, Gateways: gs, Target: 0, Route: routes[0]}
		const rejectedPrice = 13
		var accepted atomic.Int32
		closeWindow := circuit.ListenBidUpdates(ctx, protocol.Open{NetworkInstanceID: auth.Instance, BidDeadline: routeTime() + 10}, func(provider string, read consensus.BidRead) error {
			packet, err := read(routeTime)
			if err != nil {
				return err
			}
			if provider != string(seq.ID()) {
				return errors.New("wrong provider")
			}
			if packet.Bid.Amount == rejectedPrice {
				return rolesigner.ErrProposalLimit
			}
			accepted.Add(1)
			return nil
		})
		defer closeWindow()
		send := func(r protocol.SignedRoute, index, price uint64) error {
			return seq.SendBidUpdate(ctx, gs, v.ID(), r, protocol.SignedBid{Bid: protocol.Bid{SequencerIndex: index, Amount: price}})
		}
		if err := send(routes[1], 0, 10); err != nil {
			t.Fatal(err)
		}
		if err := send(routes[0], 0, 11); err == nil {
			t.Fatal("Validator route admitted as Sequencer zero")
		}
		if err := send(routes[1], 64, 11); err == nil {
			t.Fatal("wrong bid index")
		}
		if err := seq.Network().ClosePeer(v.ID()); err != nil {
			t.Fatal(err)
		}
		if err := send(routes[1], 0, 12); err != nil {
			t.Fatal("disconnected update", err)
		}
		if err := send(routes[1], 0, rejectedPrice); !errors.Is(err, rolesigner.ErrProposalLimit) {
			t.Fatal("missing budget response", err)
		}
		if accepted.Load() != 2 {
			t.Fatal("unexpected admissions", accepted.Load())
		}
	})
	t.Run("multiple peer IDs for one role", func(t *testing.T) {
		// The replacement is registered but has no reservation yet.
		standby := create(nil, gs)
		defer func() { _ = standby.Close() }()
		g := gs[0]
		if err := standby.Connect(ctx, g); err != nil {
			t.Fatal(err)
		}
		issued := routes[1].Record.Issued - 1
		registerPeer := func(h *Host) error {
			r, err := auth.Sign(ctx, signers[1], protocol.SequencerRoute(0), []byte(h.ID()), issued)
			if err != nil {
				return err
			}
			raw, err := protocol.MarshalSSZ(&r)
			if err != nil {
				return err
			}
			_, err = h.Call(ctx, g.ID, register, raw)
			return err
		}
		if err := registerPeer(standby); err != nil {
			t.Fatal(err)
		}
		if err := registerPeer(standby); err != nil {
			t.Fatal("renewal", err)
		}
		list, err := cores[0].lookupCandidates(ctx, g, protocol.SequencerRoute(0))
		if err != nil || len(list) != 2 {
			t.Fatalf("candidate count %d: %v", len(list), err)
		}
		if peer.ID(list[0].Record.Peer) != standby.ID() {
			list[0], list[1] = list[1], list[0]
		}
		p, err := cores[0].connectCandidates(ctx, g, list, "")
		if err != nil || p.RemotePeer() != cores[1].ID() {
			t.Fatalf("reachable candidate %v: %v", p, err)
		}
		// Both candidates now have a Circuit. The preferred one has no bid.
		if _, err := client.Reserve(ctx, standby.Host, g); err != nil {
			t.Fatal(err)
		}
		cores[0].Network().(*swarm.Swarm).Backoff().Clear(standby.ID())
		var unavailable, wrongWinner atomic.Int32
		standby.ServeBids(ctx, func(context.Context, peer.ID, protocol.SignedRoute, *protocol.SignedOpen) (protocol.SignedBid, error) {
			unavailable.Add(1)
			return protocol.SignedBid{}, errors.New("signer offline")
		}, nil)
		standby.ServeSelections(ctx, func(context.Context, peer.ID, protocol.SignedRoute, *SelectionPacket) (<-chan []byte, error) {
			wrongWinner.Add(1)
			return nil, errors.New("no matching durable bid")
		})
		packet := maximumSelectionPacket()
		cores[1].ServeBids(ctx, func(context.Context, peer.ID, protocol.SignedRoute, *protocol.SignedOpen) (protocol.SignedBid, error) {
			return packet.Record.Winner, nil
		}, nil)
		cores[1].ServeSelections(ctx, func(context.Context, peer.ID, protocol.SignedRoute, *SelectionPacket) (<-chan []byte, error) {
			ready := make(chan []byte, 1)
			ready <- []byte("winner")
			return ready, nil
		})
		c := AuctionCircuit{Host: cores[0], Gateways: []peer.AddrInfo{g}, Target: 0, Route: routes[0], prepared: [][]protocol.SignedRoute{list}}
		o := packet.Record.Open
		o.Parent, o.NetworkInstanceID = auth.Head, auth.Instance
		o.BidDeadline = routeTime() + 2
		readBid := func(_ string, read consensus.BidRead) error { _, err := read(routeTime); return err }
		// The first candidate recovered after preparation. The second
		// candidate still owns the verified Circuit and should go first.
		warm := c
		warm.gateway, warm.circuit = g.ID, p
		if err := warm.Bid(ctx, o, nil, readBid); err != nil || unavailable.Load() != 0 || warm.circuit.ID() != p.ID() {
			t.Fatalf("prepared endpoint lost priority: %v, attempts %d", err, unavailable.Load())
		}
		// An unprepared caller must still retry a refused application request.
		err = c.Bid(ctx, o, nil, readBid)
		if err != nil || unavailable.Load() != 1 {
			t.Fatalf("connected candidate prevented bid: %v, attempts %d", err, unavailable.Load())
		}
		// A new auction initially discovers the working provider first. Renew
		// the standby after Bid so a fresh lookup reverses that ordering.
		c.prepared = nil
		current, err := cores[0].lookupCandidates(ctx, g, protocol.SequencerRoute(0))
		if err != nil || len(current) != 2 || peer.ID(current[0].Record.Peer) != cores[1].ID() {
			t.Fatalf("unexpected route order before Bid: %v, %v", current, err)
		}
		var source string
		if err := c.Bid(ctx, o, nil, func(provider string, read consensus.BidRead) error {
			source = provider
			_, err := read(routeTime)
			return err
		}); err != nil || unavailable.Load() != 1 {
			t.Fatalf("new auction did not reach preferred provider: %v", err)
		}
		issued = routeTime()
		if err := registerPeer(standby); err != nil {
			t.Fatal(err)
		}
		var lookups atomic.Int32
		gateways[0].Handle(lookup, func(id peer.ID, data []byte) ([]byte, error) {
			lookups.Add(1)
			return gateways[0].lookupRoute(id, data)
		})
		defer gateways[0].Handle(lookup, gateways[0].lookupRoute)
		var failures []bool
		deliver := consensus.DirectDelivery{Provider: source, Record: &packet.Record, Plan: packet.Plan, Deadline: routeTime() + 2,
			Receive: func(read func() ([]byte, error)) error {
				raw, err := read()
				if err == nil && string(raw) != "winner" {
					return errors.New("unexpected reveal")
				}
				return err
			},
			RecordExchange: func(w *protocol.CircuitWindow, failed bool) error {
				failures = append(failures, failed)
				if w == nil || !bytes.Equal(w.Gateway, []byte(g.ID)) || failed != (w.ReadyNanos == 0) {
					return errors.New("missing or incorrect delivery evidence")
				}
				return nil
			},
		}
		// Recovery may have prepared a different authorized endpoint.
		// The provider recorded for this Bid must still take precedence.
		c.circuit, err = cores[0].dialCircuit(ctx, g, standby.ID(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Reveal(ctx, deliver); err != nil || wrongWinner.Load() != 0 {
			t.Fatalf("did not prefer bid provider: %v", err)
		}
		if lookups.Load() != 1 || !slices.Equal(failures, []bool{false}) {
			t.Fatal("selection discovery and attempts", lookups.Load(), failures)
		}
		failures = nil
		// A fresh process has no provider hint and must retry the actual exchange.
		deliver.Provider = ""
		fresh := AuctionCircuit{Host: c.Host, Gateways: c.Gateways, Target: c.Target, Route: c.Route}
		if _, err := fresh.Reveal(ctx, deliver); err != nil || wrongWinner.Load() != 1 {
			t.Fatalf("recovery did not try both candidates: %v (%d rejected selections)", err, wrongWinner.Load())
		}
		if lookups.Load() != 2 || !slices.Equal(failures, []bool{true, false}) {
			t.Fatal("recovery discovery and attempts", lookups.Load(), failures)
		}
		third := create(nil, gs)
		defer func() { _ = third.Close() }()
		if err := third.Connect(ctx, g); err != nil {
			t.Fatal(err)
		}
		if err := registerPeer(third); err == nil {
			t.Fatal("third endpoint obtained a role slot")
		}
	})
	// Keep most of the candidate incompressible so the relay path must
	// accommodate both the encoded frame and the maximum decoded delivery.
	delivery := make([]byte, protocol.MaxCandidateDeliveryBytes)
	copy(delivery, sha3.SumSHAKE256([]byte("delivery"), protocol.MaxCandidateBytes))
	packet := maximumSelectionPacket()
	cores[1].ServeSelections(ctx, func(_ context.Context, _ peer.ID, _ protocol.SignedRoute, got *SelectionPacket) (<-chan []byte, error) {
		if !bytes.Equal(got.Record.Winner.Signature, packet.Record.Winner.Signature) || got.Record.Recovery.RecoveryRound != 1 || !bytes.Equal(got.Plan, packet.Plan) {
			return nil, errors.New("incomplete selection packet")
		}
		ready := make(chan []byte, 1)
		ready <- delivery
		return ready, nil
	})
	dial := func(t *testing.T, g peer.AddrInfo) {
		t.Helper()
		p, err := cores[0].Resolve(ctx, g, protocol.SequencerRoute(0))
		if err != nil {
			t.Fatal(err)
		}
		var raw []byte
		circuit := AuctionCircuit{Host: cores[0], Gateways: []peer.AddrInfo{g}, Target: 0, Route: routes[0]}
		_, err = circuit.Reveal(ctx, consensus.DirectDelivery{
			Record: &packet.Record, Plan: packet.Plan, Deadline: routeTime() + 2,
			Receive: func(read func() ([]byte, error)) error {
				var err error
				raw, err = read()
				return err
			},
			RecordExchange: func(*protocol.CircuitWindow, bool) error { return nil },
		})
		if err != nil || !bytes.Equal(raw, delivery) {
			t.Fatalf("delivery: %v", err)
		}
		for _, c := range cores[0].Network().ConnsToPeer(p.RemotePeer()) {
			if !cores[0].gate.circuit(c.RemoteMultiaddr()) {
				t.Fatal("direct core connection")
			}
		}
	}
	dial(t, gs[0])
	t.Run("established QUIC reconnects over approved TCP", func(t *testing.T) {
		g := gateways[0]
		for _, addr := range g.Network().ListenAddresses() {
			if _, err := addr.ValueForProtocol(ma.P_QUIC_V1); err == nil {
				g.Network().(*swarm.Swarm).ListenClose(addr)
			}
		}
		for i, core := range cores {
			if err := core.Network().ClosePeer(g.ID()); err != nil {
				t.Fatal(err)
			}
			if err := (Reservations{}).Ensure(ctx, core, gs[0], routes[i]); err != nil {
				t.Fatal(err)
			}
			conns := core.Network().ConnsToPeer(g.ID())
			if len(conns) != 1 || conns[0].ConnState().Transport != "tcp" || !slices.ContainsFunc(gs[0].Addrs, conns[0].RemoteMultiaddr().Equal) {
				t.Fatal("gateway did not reconnect at its configured TCP endpoint")
			}
		}
		dial(t, gs[0])
	})
	if err := gateways[0].Close(); err != nil {
		t.Fatal(err)
	}
	dial(t, gs[1])
	payload := bytes.Repeat([]byte{23}, 4096)
	auction := common.Hash{3}
	cores[0].ServeL1Witness(ctx, func(id common.Hash) ([]byte, error) {
		if id != auction {
			return nil, errors.New("auction witness unavailable")
		}
		return payload, nil
	})
	if witness, err := cores[1].FetchL1Witness(ctx, gs, cores[0].ID(), routes[1], auction); err != nil || !bytes.Equal(witness, payload) {
		t.Fatalf("sequencer did not retrieve its exact witness through the surviving relay: %v", err)
	}
	circuit := cores[1].Network().ConnsToPeer(cores[0].ID())[0]
	if _, err := cores[1].FetchL1Witness(ctx, gs, cores[0].ID(), routes[1], common.Hash{4}); err == nil {
		t.Fatal("validator served evidence for an unknown auction")
	}
	if _, err := cores[1].FetchL1Witness(ctx, gs, cores[0].ID(), routes[0], auction); err == nil {
		t.Fatal("validator route authorized a sequencer witness request")
	}
	if circuit.IsClosed() {
		t.Fatal("failed witness request closed the active auction circuit")
	}
	apply := func(height uint64, requests ...protocol.HubRequest) {
		t.Helper()
		next, _, err := native.BeginNormal(&protocol.Bid{SequencerIndex: 1, Amount: 0}, height)
		if err != nil {
			t.Fatal(err)
		}
		for i := range requests {
			requests[i].Instance = auth.Instance
			requests[i].EnqueuedHeight = height
			requests[i].Sequence = native.ConsumedSequence + uint64(i) + 1
		}
		if _, err = next.EndNormal(state.RequestContext{Parent: &native, Instance: auth.Instance, Height: height, ExecutionHeight: height, Time: height}, &protocol.Bid{SequencerIndex: 1, Amount: 0}, requests); err != nil {
			t.Fatal(err)
		}
		native = next
		gateways[1].Update(round.RouteAuthority(false))
	}
	admin := common.Address{4}
	apply(1, protocol.HubRequest{Kind: protocol.RevokeSequencer, Applicant: admin})
	if native.Members[0].Permission || !native.IsRegistered(0) || native.ValidateBid(0, 0) == nil {
		t.Fatal("RevokeSequencer must disable bidding while retaining registration")
	}
	if !gateways[1].AllowReserve(cores[1].ID(), nil) || !gateways[1].AllowConnect(cores[0].ID(), nil, cores[1].ID()) {
		t.Fatal("registered sequencer lost relay access")
	}
	if id, err := cores[0].Resolve(ctx, gs[1], protocol.SequencerRoute(0)); err != nil || id.RemotePeer() != cores[1].ID() {
		t.Fatal("registered route", id, err)
	}
	member := native.Members[0]
	owner := common.Address(member.Owner)
	apply(2, protocol.HubRequest{Kind: protocol.WithdrawPrincipal, Applicant: owner, Recipient: owner, GweiAmount: member.ActiveGwei}, protocol.HubRequest{Kind: protocol.ForceRemoveSequencer, Applicant: admin})
	if native.IsRegistered(0) || !gateways[1].AllowReserve(cores[0].ID(), nil) {
		t.Fatal("unexpected registration after ForceRemoveSequencer")
	}
	if gateways[1].AllowReserve(cores[1].ID(), nil) || gateways[1].AllowConnect(cores[0].ID(), nil, cores[1].ID()) {
		t.Fatal("removed peer retains access")
	}
	if _, err := cores[0].Resolve(ctx, gs[1], protocol.SequencerRoute(0)); err == nil {
		t.Fatal("removed route available")
	}
	if err := gateways[1].Close(); err != nil {
		t.Fatal(err)
	}
	gateways[1] = nil
	for _, c := range cores[0].Network().ConnsToPeer(cores[1].ID()) {
		_ = c.Close()
	}
	for _, addr := range gs[1].Addrs {
		if cores[0].gate.InterceptAddrDial(cores[1].ID(), addr) || cores[0].gate.InterceptAddrDial(gs[0].ID, addr) {
			t.Fatalf("core permits unconfigured direct route to %s", addr)
		}
	}
	closed, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := cores[0].Call(closed, cores[1].ID(), History, nil); err == nil {
		t.Fatal("core reachable with both relays down")
	}
}
