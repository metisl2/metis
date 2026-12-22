package p2p

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	relayproto "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/proto"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
)

// Hold both relay ACLs until both HOP streams exist. Otherwise the second
// dial can see the first Circuit and replace it before reaching its relay.
func simultaneousCircuits(t *testing.T, ctx context.Context, cores, gateways []*Host, gs []peer.AddrInfo) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, ArchiveLookupTimeout)
	defer cancel()
	results := make(chan error, 2)
	for _, g := range gateways {
		g.lock.Lock()
	}
	for i, h := range cores {
		go func() { _, err := h.dialCircuit(ctx, gs[i], cores[1-i].ID(), nil); results <- err }()
	}
	for i, g := range gateways {
		hasHop := func(c network.Conn) bool {
			return slices.ContainsFunc(c.GetStreams(), func(s network.Stream) bool { return s.Protocol() == relayproto.ProtoIDv2Hop })
		}
		for ctx.Err() == nil && !slices.ContainsFunc(g.Network().ConnsToPeer(cores[i].ID()), hasHop) {
			runtime.Gosched()
		}
	}
	for _, g := range gateways {
		g.lock.Unlock()
	}
	if err := errors.Join(<-results, <-results); err != nil {
		t.Fatal(err)
	}
}

func preferOtherCircuit(t *testing.T, ctx context.Context, cores []*Host, backup peer.ID) {
	t.Helper()
	// Make the other connection the swarm's preferred path on both ends.
	for i, h := range cores {
		remote := cores[1-i].ID()
		conns := h.Network().ConnsToPeer(remote)
		if len(conns) != 2 {
			t.Fatalf("got %d circuits", len(conns))
		}
		limited := network.WithAllowLimitedConn(ctx, "test circuits")
		for _, c := range conns {
			via, _ := c.RemoteMultiaddr().ValueForProtocol(ma.P_P2P)
			if via != backup.String() {
				continue
			}
			for range 4 {
				stream, err := c.NewStream(limited)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = stream.Reset() })
			}
		}
		probe, err := h.Network().NewStream(limited, remote)
		if err != nil {
			t.Fatal(err)
		}
		via, _ := probe.Conn().RemoteMultiaddr().ValueForProtocol(ma.P_P2P)
		_ = probe.Reset()
		if via != backup.String() {
			t.Fatal("control stream did not prefer the other path")
		}
	}
}

func testAuctionPaths(t *testing.T, ctx context.Context, cores, gateways []*Host, gs []peer.AddrInfo, routes []protocol.SignedRoute, auth consensus.RouteAuthority, cleanup *delayedDisconnectGate) {
	v, s := cores[0], cores[1]
	packet := maximumSelectionPacket()
	for _, tc := range []struct {
		name                                                    string
		backup, lateCleanup, recovery, disconnect, revoke, dual bool
	}{
		{name: "bid backup", backup: true},
		{name: "bid backup during primary cleanup", backup: true, lateCleanup: true},
		{name: "recovery backup", backup: true, recovery: true},
		{name: "disconnected", disconnect: true},
		{name: "revoked", revoke: true},
		{name: "two live circuits", dual: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				_ = v.Network().ClosePeer(s.ID())
				_ = s.Network().ClosePeer(v.ID())
			}()
			d := AuctionCircuit{Host: v, Gateways: gs, Route: routes[0]}
			var statuses, opens atomic.Int32
			s.handleStream(ctx, status, nil, func(ctx context.Context, st network.Stream) error {
				statuses.Add(1)
				via, _ := st.Conn().RemoteMultiaddr().ValueForProtocol(ma.P_P2P)
				if tc.backup && via == gs[0].ID.String() {
					cleanup.pending.Store(tc.lateCleanup)
					return errors.New("primary Status unavailable")
				}
				return s.acceptStatus(ctx, st)
			})
			defer s.handleStream(ctx, status, nil, s.acceptStatus)
			if tc.dual {
				simultaneousCircuits(t, ctx, cores, gateways, gs)
			}
			if tc.recovery {
				if err := d.PrepareRecovery(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				d.PrepareBids(ctx)
			}
			selected := d.circuit
			expectedGateway := gs[0].ID
			if tc.backup {
				expectedGateway = gs[1].ID
			}
			if tc.lateCleanup && cleanup.pending.Swap(false) {
				t.Fatal("backup dial did not run the pending primary cleanup")
			}
			if selected == nil {
				var candidates []int
				for _, routes := range d.prepared {
					candidates = append(candidates, len(routes))
				}
				t.Fatalf("no prepared circuit, Status attempts=%d candidates per gateway=%v", statuses.Load(), candidates)
			}
			via, _ := selected.RemoteMultiaddr().ValueForProtocol(ma.P_P2P)
			if d.gateway != expectedGateway || via != expectedGateway.String() || !v.isReady(selected) {
				t.Fatalf("gateway=%s via=%s want=%s ready=%v Status attempts=%d", d.gateway, via, expectedGateway, v.isReady(selected), statuses.Load())
			}
			if tc.disconnect {
				if err := selected.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.revoke {
				inactive := auth
				inactive.Sequencers = nil
				v.Update(inactive)
				defer v.Update(auth)
			}
			o := protocol.Open{NetworkInstanceID: auth.Instance, Parent: auth.Head, Height: 1, BidDeadline: routeTime() + 2}
			onSelected := func(m method) bool {
				return slices.ContainsFunc(selected.GetStreams(), func(st network.Stream) bool { return st.Protocol() == m.ID() })
			}
			receivedUpdate := make(chan error, 1)
			if tc.dual {
				preferOtherCircuit(t, ctx, cores, gs[1].ID)
				// Only the second circuit received the latest announcement.
				conns := v.Network().ConnsToPeer(s.ID())
				next := auth.Head
				next.H++
				v.observe(v.track(conns[1]), next, announcement, 0)
				if got, path, err := v.RemoteProgress(ctx, s.ID()); err != nil || got != next || path != conns[1].ID() {
					t.Fatalf("newer circuit progress hidden: H=%d path=%s err=%v", got.H, path, err)
				}
				v.ServeL1Witness(ctx, func(common.Hash) ([]byte, error) {
					if !onSelected(l1Witness) {
						return nil, errors.New("witness changed connections")
					}
					return []byte("witness"), nil
				})
				stop := d.ListenBidUpdates(ctx, o, func(_ string, read consensus.BidRead) error {
					if !onSelected(BidUpdate) {
						return errors.New("update changed connections")
					}
					_, err := read(routeTime)
					return err
				})
				defer stop()
			}
			s.ServeBids(ctx, func(ctx context.Context, id peer.ID, _ protocol.SignedRoute, _ *protocol.SignedOpen) (protocol.SignedBid, error) {
				opens.Add(1)
				if tc.dual {
					if _, err := s.FetchL1Witness(ctx, gs, id, routes[1], common.Hash{}); err != nil {
						return protocol.SignedBid{}, err
					}
				}
				return protocol.SignedBid{}, nil
			}, func(ctx context.Context, id peer.ID, _ protocol.SignedOpen, bid protocol.SignedBid) {
				if tc.dual {
					receivedUpdate <- s.SendBidUpdate(ctx, gs, id, routes[1], bid)
				}
			})
			s.ServeSelections(ctx, func(context.Context, peer.ID, protocol.SignedRoute, *SelectionPacket) (<-chan []byte, error) {
				ch := make(chan []byte, 1)
				ch <- []byte("winner")
				return ch, nil
			})
			if !tc.recovery {
				err := d.Bid(ctx, o, nil, func(_ string, read consensus.BidRead) error {
					if !tc.disconnect && !onSelected(Open) {
						return errors.New("Open changed connections")
					}
					_, err := read(routeTime)
					return err
				})
				if tc.revoke {
					if err == nil || opens.Load() != 0 {
						t.Fatal("revoked prepared route reached bidder")
					}
					return
				}
				if err != nil || opens.Load() != 1 {
					t.Fatalf("Open calls=%d err=%v", opens.Load(), err)
				}
				if tc.disconnect {
					if d.circuit.ID() == selected.ID() || !v.isReady(d.circuit) {
						t.Fatal("missing fresh verification")
					}
					return
				}
			}
			if tc.dual {
				select {
				case err := <-receivedUpdate:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if !v.isReady(selected) {
					t.Fatal("Open circuit was not ready after the reverse call")
				}
			}
			if tc.recovery || tc.dual {
				_, err := d.Reveal(ctx, consensus.DirectDelivery{Provider: string(s.ID()), Record: &packet.Record, Plan: packet.Plan, Deadline: routeTime() + 2,
					Receive: func(read func() ([]byte, error)) error {
						if !onSelected(deliveryStream) {
							return errors.New("Selection changed connections")
						}
						_, err := read()
						return err
					}, RecordExchange: func(*protocol.CircuitWindow, bool) error { return nil }})
				if err != nil {
					t.Fatal(err)
				}
			}
			if selected.IsClosed() || tc.backup && statuses.Load() != 2 {
				t.Fatalf("prepared circuit closed=%v Status attempts=%d", selected.IsClosed(), statuses.Load())
			}
		})
	}
}

func testReverseCircuitLoss(t *testing.T, ctx context.Context, cores, gateways []*Host, gs []peer.AddrInfo, route protocol.SignedRoute) {
	v, seq := cores[0], cores[1]
	for _, m := range []method{BidUpdate, l1Witness} {
		t.Run(m.name, func(t *testing.T) {
			defer func() { _ = v.Network().ClosePeer(seq.ID()); _ = seq.Network().ClosePeer(v.ID()) }()
			simultaneousCircuits(t, ctx, cores, gateways, gs)
			conns := seq.Network().ConnsToPeer(v.ID())
			if len(conns) != 2 {
				t.Fatal("missing second circuit")
			}
			original, backup := conns[0], conns[1]
			if !seq.gate.circuit(backup.RemoteMultiaddr()) {
				original, backup = backup, original
			}
			ctx := context.WithValue(ctx, openCircuitKey{}, original)
			var calls atomic.Int32
			first := make(chan []byte, 1)
			v.Handle(m, func(_ peer.ID, raw []byte) ([]byte, error) {
				if calls.Add(1) == 1 {
					if !slices.ContainsFunc(original.GetStreams(), func(st network.Stream) bool { return st.Protocol() == m.ID() }) {
						return nil, errors.New("missed original circuit")
					}
					first <- slices.Clone(raw)
					return nil, original.Close()
				}
				if !slices.Equal(raw, <-first) {
					return nil, errors.New("changed reverse request")
				}
				return []byte{bidRecorded}, nil
			})
			defer v.RemoveStreamHandler(m.ID())
			// No discovery fallback. Close the sender after receipt but before ACK.
			if m == BidUpdate {
				bid := protocol.SignedBid{Bid: protocol.Bid{Amount: 12}, Signature: protocol.NativeSignature{1, 2, 3}}
				if err := seq.SendBidUpdate(ctx, nil, v.ID(), route, bid); err != nil {
					t.Fatal(err)
				}
			} else if got, err := seq.FetchL1Witness(ctx, nil, v.ID(), route, common.Hash{1}); err != nil || !slices.Equal(got, []byte{bidRecorded}) {
				t.Fatalf("witness %x: %v", got, err)
			}
			if calls.Load() != 2 || !original.IsClosed() || backup.IsClosed() {
				t.Fatal("expected one retry on surviving circuit")
			}
		})
	}
}
