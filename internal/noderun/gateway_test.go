package noderun

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/p2p"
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

func TestDedicatedHistoryAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	local := serviceAtGenesis(t, testGenesis, "")
	local.role, local.syncMode = GatewayRole, "dedicated"
	defer func() { cancel(); local.workers.Wait() }()
	pending := serviceAtGenesis(t, testGenesis, "")
	equal := serviceAtGenesis(t, testGenesis, "")
	ahead := archivedServices(t, "consensus")[0]
	entered, release := make(chan struct{}), make(chan struct{})
	notify := sync.OnceFunc(func() { close(entered) })
	defer close(release)
	pending.host.SetStreamHandler("/metis/status/1.0.0", func(st network.Stream) {
		notify()
		<-release
		_ = st.Reset()
	})
	requested := make(chan struct{})
	first := sync.OnceFunc(func() { close(requested) })
	ahead.history.ServeSignedReplay(func(uint64) (storage.SignedReplay, error) {
		first()
		return storage.SignedReplay{}, errors.New("history unavailable")
	})
	var peers []peer.AddrInfo
	for _, s := range []*service{pending, equal, ahead} {
		info := peer.AddrInfo{ID: s.host.ID(), Addrs: s.host.Addrs()}
		if err := local.host.Connect(ctx, info); err != nil {
			t.Fatal(err)
		}
		if s != pending {
			awaitRemoteHead(t, local.host, info.ID, s.commonHead())
		}
		peers = append(peers, info)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no initial Status")
	}
	local.startGatewayHistory(ctx, peers)
	select {
	case <-requested:
	case <-time.After(time.Second):
		t.Fatal("pending Status blocked a ready history source")
	}
	wait := func(state string) localStatus {
		t.Helper()
		deadline := time.After(5 * time.Second)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			status := readLocalStatus(t, local)
			if status.State == state {
				return status
			}
			select {
			case <-deadline:
				t.Fatalf("waiting for %s, got %+v at H%d", state, status.syncProgress, status.Head.H)
			case <-tick.C:
			}
		}
	}
	if status := wait(blockedHistory); status.Source != ahead.host.ID() || status.Reason == "" || status.Head.H != 0 {
		t.Fatal("equal peer obscured unavailable higher history", status.syncProgress)
	}
	ahead.history.ServeSignedReplay(ahead.node.ExportSignedReplay)
	if status := wait(waitingHeader); status.Head != ahead.commonHead() || status.Reason != "" {
		t.Fatal("missing recovery after replay became available", status.syncProgress)
	}
}

func TestGatewayLifecycle(t *testing.T) {
	ctx := t.Context()
	local := serviceAtGenesis(t, testGenesis, "")
	local.role = ValidatorRole
	a := archivedServices(t, "consensus")[0]
	b := serviceAtGenesis(t, testGenesis, "")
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

func TestPendingAuctionStatus(t *testing.T) {
	for _, tc := range []struct {
		purpose protocol.SigningPurpose
		duty    string
	}{
		{protocol.OpenSigning, "open"},
		{protocol.SelectionSigning, "selection"},
	} {
		t.Run(tc.duty, func(t *testing.T) {
			s := serviceAtGenesis(t, testGenesis, "")
			s.role = ValidatorRole
			parent := s.node.Head()
			anchor := s.image.Anchor()
			facts := l1source.ArchivedFacts{anchor.Finality: anchor}
			v, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, facts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = v.Close() }()
			s.signer = v
			seq, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 2).Private, facts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = seq.Close() }()
			clock := nativeSigningClock(parent.Time)
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == tc.purpose && stage == "signature" {
					panic("interrupt after durable signature")
				}
			}
			func() {
				defer func() {
					if failure := recover(); failure != "interrupt after durable signature" {
						t.Fatalf("did not reach %s: %v", tc.duty, failure)
					}
				}()
				_, _ = s.node.Produce(t.Context(), &clock, v, seq, protocol.Quote{BidGwei: 30})
			}()
			check := func(s *service, stage, duty string) {
				t.Helper()
				got := readLocalStatus(t, s).Production
				if got.Stage != stage || got.Duty != duty || got.ParentH != parent.H || got.ParentBlockID != parent.BlockID ||
					got.FreshOpen != nil || (got.Reason != "") != (stage == "blocked") {
					t.Fatalf("want %s, %s at original parent without fresh authorization, got %+v", stage, duty, got)
				}
			}
			s.maintainGateways(t.Context(), newSyncSchedule())
			check(s, "blocked", tc.duty)
			if tc.purpose == protocol.SelectionSigning {
				bidder := serviceAtGenesis(t, testGenesis, "")
				bidder.role, bidder.signer = SequencerRole, seq
				bidder.maintainGateways(t.Context(), newSyncSchedule())
				check(bidder, "blocked", "bid")
			}

			// Read the admin snapshot while replaying the original Open under
			// the production coordinator and the signer lock.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			defer s.routes.Close()
			observed := false
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == protocol.OpenSigning && stage == "intent" {
					check(s, "recovering_"+tc.duty, tc.duty)
					observed = true
					cancel()
				}
			}
			err = s.produce(ctx, protocol.SignedRoute{}, newSyncSchedule())
			if !observed || readLocalStatus(t, s).Production.FreshOpen != nil {
				t.Fatalf("expected journal recovery without fresh Open check: %v", err)
			}
		})
	}
}

func TestRecoverPersistedResultWithoutGatewayLease(t *testing.T) {
	dir, journal := t.TempDir(), t.TempDir()
	ctx := t.Context()
	nChain, img, err := openNodeWithMaterials(ctx, dir, testGenesis, developmentArtifacts)
	if err != nil {
		t.Fatal(err)
	}
	n := nChain.node
	anchor := img.Anchor()
	facts := l1source.ArchivedFacts{anchor.Finality: anchor}
	v, err := testkeys.Open(journal, auctionFixtureKey(t, 1).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	seq, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 2).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = seq.Close() }()
	clock := nativeSigningClock(n.Head().Time)
	raw, err := n.Produce(ctx, &clock, v, seq, protocol.Quote{BidGwei: 30})
	if err = errors.Join(err, v.Close(), n.Close()); err != nil {
		t.Fatal(err)
	}

	// Restart after signing, before Import, with no Gateway available.
	local := serviceAtDataDir(t, dir, testGenesis, "")
	local.role = ValidatorRole
	local.signer, err = testkeys.Open(journal, auctionFixtureKey(t, 1).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = local.signer.Close() }()
	if local.commonHead().H != 0 {
		t.Fatal("already installed")
	}
	local.historyWake = make(chan struct{}, 1)
	run, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- local.operate(run, false) }()
	select {
	case <-local.historyWake:
	case <-time.After(5 * time.Second):
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if local.commonHead().H != 1 {
		t.Fatal("saved Result not installed without lease")
	}
	got, err := local.node.Records().InstalledRecord(1)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatal("did not recover exact signed record", err)
	}
	status := readLocalStatus(t, local)
	if p := status.Production; p == nil || p.LastRecoveredResultH != 1 || p.UsableGateways != 0 || p.FreshOpen != nil {
		t.Fatalf("unexpected recovery status: %+v", p)
	}
	if body, _, err := local.signer.Intent(2, protocol.OpenSigning, protocol.FirstAttempt); err != nil || body != nil {
		t.Fatal("unexpected fresh Open", err)
	}
}

func TestValidatorUsableGatewayPaths(t *testing.T) {
	local, g, _ := publicationFixture(t)
	ctx := t.Context()
	info := local.gateways[0]
	metrics, err := telemetry.New(ctx, telemetry.Config{}, "validator", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(metrics.Close)
	local.metrics = metrics
	claim := local.node.RouteAuthority()
	claim.Head.H++
	other := additionalProgressHost(t, local, g, claim)
	for _, h := range []*p2p.Host{g.host, other} {
		h.Handle(p2p.SignedReplayManifest, func(peer.ID, []byte) ([]byte, error) { return nil, errors.New("H3 unavailable") })
	}
	g.host.Handle(p2p.Publish, func(peer.ID, []byte) ([]byte, error) { return nil, nil })
	q := newSyncSchedule()
	check := func(want float64) {
		t.Helper()
		if !local.maintainGateways(ctx, q) {
			t.Fatal("lost reservation")
		}
		lease := local.checkGatewayLease(q)
		status := readLocalStatus(t, local)
		if p := status.Production; p == nil || p.GatewaysAtH != status.Head.H || float64(p.UsableGateways) != want || (p.Reason != "") != (want == 0) {
			t.Errorf("gateway status %+v, want %v", p, want)
		}
		if got := testutil.ToFloat64(metrics.Usable.WithLabelValues()); got != want || (lease == nil) != (want == 1) {
			t.Errorf("usable=%v want=%v lease=%v", got, want, lease)
		}
	}
	check(1)
	if got := testutil.ToFloat64(metrics.Failures.WithLabelValues("other")); got != 1 {
		t.Fatalf("failed H3 download count = %v", got)
	}
	if local.checkOpenProgress(q) != nil || q.retry() == nil {
		t.Fatal("expected ready lease and pending download")
	}
	other.Update(local.node.RouteAuthority())
	awaitRemoteHead(t, local.host, info.ID, local.commonHead())
	lease := local.leasePath(info.ID, local.node.RouteAuthority())
	g.host.SetStreamHandler("/metis/status/1.0.0", func(st network.Stream) { _ = st.Reset() })
	for _, p := range local.host.ProgressPaths(info.ID) {
		if p.Connection == lease {
			local.host.RequestRefresh(info.ID, p)
		}
	}
	timeout := time.After(3 * time.Second)
	for len(local.host.ProgressPaths(info.ID)) != 1 {
		select {
		case <-local.host.Progress():
		case <-timeout:
			t.Fatal("lease did not become stale")
		}
	}
	if local.leasePath(info.ID, local.node.RouteAuthority()) != lease {
		t.Fatal("reservation disconnected")
	}
	check(0)
}

func TestRetiredValidatorClearsUsableGateways(t *testing.T) {
	ctx := t.Context()
	local := serviceAtGenesis(t, testGenesis, "")
	g := serviceAtGenesis(t, testGenesis, "")
	records := testarchive.Records(t, validatorRotationHistory)
	for _, s := range []*service{local, g} {
		if err := s.node.Import(ctx, records[0]); err != nil {
			t.Fatal(err)
		}
		s.host.Update(s.node.RouteAuthority())
	}
	local.role = ValidatorRole
	local.gateways = []peer.AddrInfo{{ID: g.host.ID(), Addrs: g.host.Addrs()}}
	metrics, err := telemetry.New(ctx, telemetry.Config{}, "validator", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(metrics.Close)
	local.metrics = metrics
	local.signer, err = testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = local.signer.Close() })
	route, err := local.operatorRoute(ctx, local.node.RouteAuthority(), protocol.SignedRoute{}, wallClock{}.Now())
	if err != nil {
		t.Fatal(err)
	}
	gauge := metrics.Usable.WithLabelValues()
	t.Run("active", func(t *testing.T) {
		startTestGateways(t, local, route)
		if !local.maintainGateways(ctx, local.schedule()) || testutil.ToFloat64(gauge) != 1 {
			t.Fatal("expected one ready Gateway")
		}
	})
	if err = local.node.Import(ctx, records[1]); err != nil {
		t.Fatal(err)
	}
	local.host.Update(local.node.RouteAuthority())
	g.historyWake = make(chan struct{}, 1)
	g.handlers(ctx, true)
	run, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- local.operate(run, false) }()
	select {
	case <-g.historyWake:
	case <-run.Done():
		t.Error("retired Validator did not hand off H2")
	}
	cancel()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	local.workers.Wait()
	if g.commonHead() != local.commonHead() || local.roleRoute.Load() != nil {
		t.Fatal("rotation or handoff incomplete")
	}
	if p := readLocalStatus(t, local).Production; p == nil || p.Stage != "inactive" || p.UsableGateways != 0 || p.Reason == "" {
		t.Fatalf("retired status %+v", p)
	}
	if got := testutil.ToFloat64(gauge); got != 0 {
		t.Fatalf("retired Validator retained %v usable Gateways", got)
	}
}

func TestGatewayInstallInvalidatesEarlierGatewayFailure(t *testing.T) {
	for _, mode := range []string{"fresh", "backoff", "conflicting H3"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			nodes := archivedServices(t, "consensus", "consensus", "consensus")
			local, a, b := nodes[0], nodes[1], nodes[2]
			src := unpackHistory(t, "consensus")
			for i, height := range []uint64{2, 4, 3} {
				if err := nodes[i].bootstrap(ctx, src, height); err != nil {
					t.Fatal(err)
				}
			}
			local.role = ValidatorRole
			for _, g := range []*service{a, b} {
				local.gateways = append(local.gateways, peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()})
			}
			anchor, _ := b.node.PublishedL1Anchor()
			signer, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, l1source.ArchivedFacts{anchor.Finality: anchor})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = signer.Close() })
			local.signer = signer
			route, err := local.operatorRoute(ctx, local.node.RouteAuthority(), protocol.SignedRoute{}, wallClock{}.Now())
			if err != nil {
				t.Fatal(err)
			}
			if mode == "conflicting H3" {
				claim := b.node.RouteAuthority()
				claim.Head.BlockID[0] ^= 1
				a.host.Update(claim)
			}
			var h3, h4 atomic.Int32
			a.history.ServeSignedReplay(func(height uint64) (storage.SignedReplay, error) {
				switch height {
				case 3:
					h3.Add(1)
				case 4:
					h4.Add(1)
				}
				return storage.SignedReplay{}, errors.New("history unavailable")
			})
			startTestGateways(t, local, route)
			q := newSyncSchedule()
			q.sample = func(time.Duration) time.Duration { return syncRetryMaxInterval }
			if mode == "backoff" {
				_ = local.scheduledSync(ctx, local.gateways[0], true, q)
				if h3.Load() != 1 || q.retry() == nil {
					t.Fatal("expected pending H3 retry")
				}
			}
			if !local.maintainGateways(ctx, q) || local.commonHead() != b.commonHead() || h3.Load() != 1 || h4.Load() != 0 || local.checkGatewayLease(q) != nil {
				t.Fatalf("expected H3 from B with unchecked H4 from A: local=%d H3=%d H4=%d", local.commonHead().H, h3.Load(), h4.Load())
			}
			produce := func() (bool, error) {
				run, cancel := context.WithCancel(ctx)
				defer cancel()
				var signed atomic.Bool
				signer.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
					if p == protocol.OpenSigning && stage == "signature" {
						signed.Store(true)
						cancel()
					}
				}
				err := local.produce(run, route, q)
				return signed.Load(), err
			}
			if signed, err := produce(); signed || !errors.Is(err, errSyncing) {
				t.Fatalf("unchecked H4: signed=%v err=%v", signed, err)
			}
			if body, _, err := signer.Intent(4, protocol.OpenSigning, protocol.FirstAttempt); err != nil || body != nil {
				t.Fatal("unexpected H4 Open intent", err)
			}
			select {
			case <-q.retry():
			case <-time.After(time.Second):
				t.Fatal("H4 inherited H3 backoff")
			}
			local.maintainGateways(ctx, q)
			want3, want4 := int32(1), int32(1)
			if mode == "conflicting H3" {
				want3, want4 = 2, 0
			}
			if h3.Load() != want3 || h4.Load() != want4 || q.retry() == nil {
				t.Fatalf("expected one new request and retry, H3=%d H4=%d", h3.Load(), h4.Load())
			}
			if signed, err := produce(); !signed {
				t.Fatal("checked H4 failure blocked healthy lease", err)
			}
		})
	}
}

func TestShutdownDrainsInstallation(t *testing.T) {
	local := serviceAtGenesis(t, testGenesis, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	v, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	local.signer = v
	parent := local.node.Head()
	started, drained := make(chan struct{}), make(chan error, 1)
	waiter := make(chan error, 1)
	go func() {
		// The caller stays alive so only the coordinator can stop the download.
		waiter <- local.pullStep(t.Context(), "source", parent, false, func(ctx context.Context, _ *historyStep) error {
			close(started)
			<-ctx.Done()
			// Draining a cancelled job must still be able to take the node
			// coordinator and inspect the signing journal before resources close.
			local.mu.Lock()
			defer local.mu.Unlock()
			_, err := v.HasSignedResult(parent.H + 1)
			drained <- err
			return ctx.Err()
		})
	}()
	<-started
	done := make(chan struct{})
	go func() { local.shutdown(cancel, nil); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown could not drain installer")
	}
	if ctx.Err() == nil {
		t.Fatal("service context survived shutdown")
	}
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal("journal closed before installer drained", err)
		}
	default:
		t.Fatal("installer still running after shutdown")
	}
	if err := <-waiter; !errors.Is(err, errSyncing) && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := local.pullStep(t.Context(), "late", parent, false, func(context.Context, *historyStep) error { return errors.New("late installation") }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
