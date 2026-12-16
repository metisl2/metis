package noderun

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/storage"

	"github.com/metisl2/metis/protocol"
)

func startTestGateways(t *testing.T, s *service, route protocol.SignedRoute) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	s.startGateways(ctx)
	t.Cleanup(func() { cancel(); s.workers.Wait() })
	s.updateLinks(route)
	timeout := time.After(4 * time.Second)
	for _, g := range s.gateways {
		for s.leasePath(g.ID, s.node.RouteAuthority()) == "" {
			select {
			case <-timeout:
				t.Fatal("missing Gateway lease")
			case <-s.links.changed:
			}
		}
	}
}

func TestGatewayLifecycle(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	local := serviceAtGenesis(t, "spec/genesis", "")
	local.role = ValidatorRole
	a := archivedServices(t, "consensus")[0]
	b := serviceAtGenesis(t, "spec/genesis", "")
	for _, g := range []*service{a, b} {
		local.gateways = append(local.gateways, peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()})
	}
	n, err := telemetry.New(ctx, telemetry.Config{}, "validator", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	local.host.SetTelemetry(n)
	signer, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = signer.Close() })
	local.signer = signer
	auth := local.node.RouteAuthority()
	route, err := auth.Sign(ctx, signer, protocol.ValidatorRoute(), []byte(local.host.ID()), wallClock{}.Now()-1)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	a.history.ServeSignedReplay(func(uint64) (storage.SignedReplay, error) {
		calls.Add(1)
		return storage.SignedReplay{}, errors.New("history unavailable")
	})
	startTestGateways(t, local, route)
	q := local.schedule()
	aw, bw := local.links.byPeer[a.host.ID()], local.links.byPeer[b.host.ID()]
	t.Run("C1", func(t *testing.T) {
		for range 3 {
			if !local.maintainGateways(ctx, q) {
				t.Fatal("registration lost")
			}
			if q.retry() == nil {
				t.Fatal("no history retry")
			}
			<-q.retry()
		}
		if calls.Load() != 3 || outboundCount(t, n, "routing/register") != 2 || testutil.ToFloat64(n.Reservations.WithLabelValues("create", "ok")) != 2 || testutil.ToFloat64(n.Reservations.WithLabelValues("renew", "ok")) != 0 {
			t.Fatal("lease churn", calls.Load())
		}
	})
	t.Run("C3", func(t *testing.T) {
		saved := bw.lease.Swap(nil)
		if !errors.Is(local.checkGatewayLease(q), errSyncing) {
			t.Fatal("combined A registration with B history")
		}
		bw.lease.Store(saved)
		if err := local.checkGatewayLease(q); err != nil {
			t.Fatal(err)
		}
		revoked := auth
		revoked.Validator = protocol.KeyRecord{}
		if saved.Valid(revoked, time.Now()) {
			t.Fatal("revoked role admitted")
		}
	})
	t.Run("C4", func(t *testing.T) {
		l := bw.lease.Load()
		if !l.Valid(auth, time.Now()) || l.Valid(auth, time.Unix(int64(route.Record.Expires), 0)) {
			t.Fatal("registration expiry")
		}
	})
	t.Run("C2", func(t *testing.T) {
		entered, release := make(chan struct{}, 1), make(chan struct{})
		defer close(release)
		a.host.SetStreamHandler("/metis/routing/register/1.0.0", func(st network.Stream) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			_ = st.Reset()
		})
		previous := bw.lease.Load()
		renewed, e := auth.Sign(ctx, signer, protocol.ValidatorRoute(), []byte(local.host.ID()), wallClock{}.Now())
		if e != nil {
			t.Fatal(e)
		}
		local.updateLinks(renewed)
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("renewal not started")
		}
		timeout := time.After(time.Second)
		for bw.lease.Load() == previous {
			select {
			case <-local.links.changed:
			case <-timeout:
				t.Fatal("blocked B")
			}
		}
		if !aw.lease.Load().Valid(auth, time.Now()) || !bw.lease.Load().Valid(auth, time.Now()) {
			t.Fatal("valid lease lost")
		}
		if err := local.host.Network().ClosePeer(b.host.ID()); err != nil {
			t.Fatal(err)
		}
		if previous.Valid(auth, time.Now()) {
			t.Fatal("disconnected lease reused")
		}
		local.updateLinks(renewed)
		for local.leasePath(b.host.ID(), auth) == "" {
			select {
			case <-local.links.changed:
			case <-time.After(3 * time.Second):
				t.Fatal("no new reservation")
			}
		}
	})
}
