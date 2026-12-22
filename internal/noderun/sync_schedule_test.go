package noderun

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestSyncRetrySchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newSyncSchedule()
		q.sample = func(base time.Duration) time.Duration { return base }
		target := syncTarget{connection: "one"}
		target.remote.H = 5
		const id peer.ID = "source"
		for _, delay := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second} {
			q.record(id, target, true)
			if due, done := q.due(id, target); due || done {
				t.Fatal("failed target lost backoff")
			}
			start := time.Now()
			<-q.retry()
			if due, done := q.due(id, target); !due || done || time.Since(start) != delay {
				t.Fatal("retry", delay)
			}
		}
		q.record(id, target, false)
		if due, done := q.due(id, target); due || !done || q.retry() != nil {
			t.Fatal("completed target polled")
		}
		target.local.H++
		if due, _ := q.due(id, target); !due {
			t.Fatal("missed local publication")
		}
		q.record(id, target, true)
		if q.attempts[id].delay != 250*time.Millisecond {
			t.Fatal("backoff survived progress")
		}
		target.connection = "two"
		if due, _ := q.due(id, target); !due {
			t.Fatal("replacement inherited admission")
		}
	})
}

func TestProgressRecovery(t *testing.T) {
	t.Chdir("../..")
	local := serviceAtGenesis(t, "spec/genesis", HistoryFull)
	source := archivedServices(t, "normal")[0]
	// Keep first-commit indexing outside the Status and retry budget.
	waitForPathHistory(t, local)
	info := peer.AddrInfo{ID: source.host.ID(), Addrs: source.host.Addrs()}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Simulate the validator holding its coordinator through bid collection.
	source.mu.Lock()
	err := local.host.Connect(ctx, info)
	head, _, readErr := local.host.RemoteProgress(ctx, info.ID)
	source.mu.Unlock()
	if err != nil || readErr != nil || head != source.commonHead() {
		t.Fatalf("locked Status: %v %v", err, readErr)
	}
	// An authenticated observation can wake history without publishing an uninstalled Head.
	signed, err := source.node.Records().SignedHeaderAt(1)
	if err != nil {
		t.Fatal(err)
	}
	genesis := local.commonHead()
	if err = local.headerExchange().ObserveNext(signed); err != nil {
		t.Fatal(err)
	}
	if got, _, err := source.host.RemoteProgress(ctx, local.host.ID()); err != nil || got != genesis || local.commonHead() != genesis {
		t.Fatal("observation advanced installed progress", err)
	}
	var requests atomic.Int32
	serve := source.headerExchange().ServeRange
	source.host.Handle(p2p.HeadersByRange, func(id peer.ID, body []byte) ([]byte, error) {
		if requests.Add(1) == 1 {
			return nil, errors.New("transient failure")
		}
		return serve(id, body)
	})
	q := newSyncSchedule()
	ids := []peer.ID{info.ID}
	if r := local.syncSources(ctx, ids, q); r.State != blockedHistory {
		t.Fatalf("first attempt %+v", r)
	}
	select {
	case <-q.retry():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if r := local.syncSources(ctx, ids, q); r.State != syncingHistory || local.commonHead() != head {
		t.Fatalf("retry %+v", r)
	}
	for range 10 {
		local.syncSources(ctx, ids, q)
	}
	changed := head
	changed.ExecutionRoot[0] ^= 1
	if err := local.syncTarget(ctx, info, changed, nil); err == nil || local.node.Halted() || local.commonHead() != head {
		t.Fatal("unverified root accepted or changed installed state", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("steady state polled: %d", requests.Load())
	}
}

func TestAdvancingSyncTarget(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	g := archivedServices(t, "consensus")[0]
	local := serviceAtGenesis(t, "spec/genesis", "")
	info := peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()}
	if err := local.host.Connect(ctx, info); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, info.ID, g.commonHead())
	started, release := make(chan struct{}), make(chan struct{})
	g.history.ServeSignedReplay(func(h uint64) (storage.SignedReplay, error) {
		if h == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return storage.SignedReplay{}, ctx.Err()
			}
		}
		return g.node.ExportSignedReplay(h)
	})
	q := newSyncSchedule()
	done := make(chan error, 1)
	go func() { done <- local.scheduledSync(ctx, info, true, q) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no H1 request")
	}
	if err := g.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, info.ID, g.commonHead())
	close(release)
	if err := <-done; !errors.Is(err, errSyncing) || local.commonHead().H != 1 {
		t.Fatalf("admitted obsolete target H%d: %v", local.commonHead().H, err)
	}
	if !errors.Is(local.checkOpenProgress(q), errSyncing) {
		t.Fatal("obsolete sample permitted a fresh Open")
	}
	if err := local.scheduledSync(ctx, info, true, q); err != nil || local.commonHead() != g.commonHead() {
		t.Fatalf("did not verify H2: %v", err)
	}
	if err := local.checkOpenProgress(q); err != nil {
		t.Fatal(err)
	}
}

func TestProgressDuringCircuitPreparation(t *testing.T) { progressDuringPreparation(t, false) }
func TestSecondaryPathBeforeOpen(t *testing.T)          { progressDuringPreparation(t, true) }

func progressDuringPreparation(t *testing.T, dual bool) {
	t.Chdir("../..")
	ctx := t.Context()
	g := archivedServices(t, "consensus")[0]
	local := serviceAtGenesis(t, "spec/genesis", "")
	local.role = ValidatorRole
	info := peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()}
	local.gateways = []peer.AddrInfo{info}
	anchor, _ := local.node.PublishedL1Anchor()
	signer, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, l1source.ArchivedFacts{anchor.Finality: anchor})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = signer.Close() }()
	local.signer = signer
	g.host.Update(local.node.RouteAuthority())
	if err := local.host.Connect(ctx, info); err != nil {
		t.Fatal(err)
	}
	q := newSyncSchedule()
	if err := local.scheduledSync(ctx, info, true, q); err != nil {
		t.Fatal(err)
	}
	if err := local.checkOpenProgress(q); err != nil {
		t.Fatal(err)
	}
	lookup, release := make(chan struct{}, 1), make(chan struct{})
	blockLookup := func(s network.Stream) {
		select {
		case lookup <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		_ = s.Reset()
	}
	const method = "/metis/routing/lookup/1.0.0"
	g.host.SetStreamHandler(method, blockLookup)
	var backup *p2p.Host
	var changed protocol.Head
	var primary string
	wait := func(pred func([]p2p.ProgressPath) bool) {
		t.Helper()
		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		for {
			paths := local.host.ProgressPaths(info.ID)
			if pred(paths) {
				return
			}
			select {
			case <-local.host.Progress():
			case <-deadline.C:
				t.Fatalf("paths: %+v", paths)
			}
		}
	}
	connect := func() *p2p.Host {
		// Two transports sharing the test PeerID allow independent announcements.
		key := g.host.Peerstore().PrivKey(info.ID)
		h, e := p2p.New(key, local.node.RouteAuthority(), ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"), nil)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { _ = h.Close() })
		h.SetStreamHandler(method, blockLookup)
		if e = h.Connect(ctx, peer.AddrInfo{ID: local.host.ID(), Addrs: local.host.Addrs()}); e != nil {
			t.Fatal(e)
		}
		wait(func(paths []p2p.ProgressPath) bool { return len(paths) == 2 })
		return h
	}
	if dual {
		primary = q.attempts[info.ID].target.connection
		backup = connect()
		if e := local.scheduledSync(ctx, info, true, q); e != nil || len(q.attempts[info.ID].paths) != 2 {
			t.Fatal("dual path reconciliation", e)
		}
	}
	done := make(chan error, 1)
	go func() { done <- local.produce(ctx, protocol.SignedRoute{}, q) }()
	select {
	case <-lookup:
	case <-time.After(3 * time.Second):
		t.Fatal("no circuit preparation")
	}
	if dual {
		auth := local.node.RouteAuthority()
		auth.Head.ExecutionRoot[0] ^= 1
		changed = auth.Head
		backup.Update(auth)
		wait(func(paths []p2p.ProgressPath) bool {
			for _, p := range paths {
				if p.Connection != primary && p.Head == changed {
					return true
				}
			}
			return false
		})
	} else {
		g.host.Update(g.node.RouteAuthority())
		awaitRemoteHead(t, local.host, info.ID, g.commonHead())
	}
	close(release)
	if err := <-done; !errors.Is(err, errSyncing) {
		t.Fatalf("fresh production: %v", err)
	}
	status := readLocalStatus(t, local)
	p := status.Production
	if p == nil || p.Stage != "blocked" || p.FreshOpen == nil || p.FreshOpen.Passed ||
		p.FreshOpen.ParentBlockID != status.Head.BlockID || p.FreshOpen.Reason != "gateway progress unconfirmed" {
		t.Fatalf("incorrect fresh Open status: %+v", p)
	}
	duty, err := signer.AuctionDuty(1, protocol.FirstAttempt)
	if err != nil || duty.Open != nil {
		t.Fatal("reserved stale Open", err)
	}
	if dual {
		if e := local.scheduledSync(ctx, info, true, q); e != nil || local.node.Halted() || local.checkOpenProgress(q) != nil {
			t.Fatal("independent check", e)
		}
		for _, check := range q.attempts[info.ID].paths {
			if check.ready != (check.sample.Connection == primary) {
				t.Fatal(check)
			}
		}
		if e := backup.Close(); e != nil {
			t.Fatal(e)
		}
		wait(func(paths []p2p.ProgressPath) bool { return len(paths) == 1 })
		if e := local.checkOpenProgress(q); e != nil {
			t.Fatal(e)
		}
		connect()
		if !errors.Is(local.checkOpenProgress(q), errSyncing) {
			t.Fatal("replacement inherited readiness")
		}
	}

}

func TestChangedFailedTarget(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	local := serviceAtGenesis(t, "spec/genesis", "")
	g := archivedServices(t, "consensus")[0]
	stable := serviceAtGenesis(t, "spec/genesis", "")
	q := newSyncSchedule()
	join := func(s *service) peer.AddrInfo {
		info := peer.AddrInfo{ID: s.host.ID(), Addrs: s.host.Addrs()}
		if err := local.host.Connect(ctx, info); err != nil {
			t.Fatal(err)
		}
		awaitRemoteHead(t, local.host, info.ID, s.commonHead())
		return info
	}
	a, b := join(g), join(stable)
	var requests atomic.Int32
	g.history.ServeSignedReplay(func(uint64) (storage.SignedReplay, error) {
		requests.Add(1)
		return storage.SignedReplay{}, errors.New("transient")
	})
	if err := local.scheduledSync(ctx, a, true, q); err == nil {
		t.Fatal("expected failed page")
	}
	if err := local.scheduledSync(ctx, b, true, q); err != nil {
		t.Fatal(err)
	}
	if err := local.checkOpenProgress(q); err != nil {
		t.Fatalf("unchanged failed source blocked healthy source: %v", err)
	}
	failed := q.attempts[a.ID]
	failed.next = time.Now().Add(-time.Second)
	q.attempts[a.ID] = failed
	if err := local.checkOpenProgress(q); err != nil {
		t.Fatalf("expired unchanged failure vetoed healthy source: %v", err)
	}
	failed.next = time.Now().Add(syncRetryMaxInterval)
	q.attempts[a.ID] = failed
	changed := g.node.RouteAuthority()
	changed.Head.ExecutionRoot[0] ^= 1
	g.host.Update(changed)
	awaitRemoteHead(t, local.host, a.ID, changed.Head)
	if !errors.Is(local.checkOpenProgress(q), errSyncing) {
		t.Fatal("changed commitment inherited a failed attempt")
	}
	if err := local.scheduledSync(ctx, a, true, q); err == nil || errors.Is(err, errRetryPending) {
		t.Fatal("B4 missing independent check", err)
	}
	if err := local.checkOpenProgress(q); err != nil {
		t.Fatal("B4 stable failure vetoed healthy peer", err)
	}
	if !q.attempts[a.ID].next.Equal(failed.next) || q.productionChecks != 1 || requests.Load() != 2 {
		t.Fatal("B5 ordinary retry moved")
	}
	if err := local.scheduledSync(ctx, a, true, q); !errors.Is(err, errRetryPending) || q.productionChecks != 1 || requests.Load() != 2 {
		t.Fatal("B5 duplicate request", err)
	}
	g.history.ServeSignedReplay(g.node.ExportSignedReplay)
	if err := g.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, a.ID, g.commonHead())
	remote, path := local.host.CachedProgress(a.ID)
	due, _ := q.due(a.ID, syncTarget{connection: path, local: local.commonHead(), remote: remote, publish: true})
	gate := local.checkOpenProgress(q)
	err := local.scheduledSync(ctx, a, true, q)
	t.Logf("new target H%d due=%v, fresh gate=%v, replay H%d err=%v", remote.H, due, gate, local.commonHead().H, err)
	if err != nil || local.commonHead() != g.commonHead() {
		t.Fatal("new history unavailable")
	}
	if !due || !errors.Is(gate, errSyncing) {
		t.Error("fresh Open allowed before checking changed failed source")
	}
}

func TestEvidenceSourceCapabilities(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	local := serviceAtGenesis(t, "spec/genesis", HistoryFull)
	source := serviceAtGenesis(t, "spec/genesis", HistoryArchive)
	tx := serviceAtGenesis(t, "spec/genesis", "")
	tx.host.Handle(p2p.TransactionInventory, func(peer.ID, []byte) ([]byte, error) { return nil, nil })
	for _, s := range []*service{source, tx} {
		if err := local.host.Connect(ctx, peer.AddrInfo{ID: s.host.ID(), Addrs: s.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
		awaitRemoteHead(t, local.host, s.host.ID(), s.commonHead())
	}
	if err := local.host.Peerstore().AddProtocols(tx.host.ID(), p2p.TransactionInventory.ID()); err != nil {
		t.Fatal(err)
	}
	if len(local.historySources([]peer.ID{tx.host.ID()})) != 0 {
		t.Fatal("expected inventory-only exclusion")
	}
	n, err := telemetry.New(ctx, telemetry.Config{}, "observer", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	local.host.SetTelemetry(n)
	for range 2 {
		if err := local.pullStep(ctx, source.host.ID(), local.commonHead(), false, func(ctx context.Context, step *historyStep) error {
			return local.syncEvidenceSuffix(ctx, step, 1, 1, nil, nil)
		}); !errors.Is(err, p2p.ErrMissingHistory) {
			t.Fatal(err)
		}
	}

	if count := outboundCount(t, n, "history/availability"); count != 2 {
		t.Fatalf("availability requests %d, want one per attempt", count)
	}
	id := tx.host.ID()
	if err := local.host.Peerstore().AddProtocols(id, p2p.PublicKeysByID.ID()); err != nil {
		t.Fatal(err)
	}
	sources := local.host.EvidenceSources(source.host.ID())
	if !slices.Contains(sources.Keys, id) || slices.Contains(sources.Records, id) || slices.Contains(sources.Witnesses, id) || slices.Contains(sources.Relays, id) {
		t.Fatalf("key-only fallback misclassified: %+v", sources)
	}
}

func outboundCount(t *testing.T, n *telemetry.Node, method string) uint64 {
	t.Helper()
	fs, err := n.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var count uint64
	for _, f := range fs {
		if f.GetName() != "metis_p2p_request_duration_seconds" {
			continue
		}
		for _, m := range f.Metric {
			if m.Label[0].GetValue() == "outbound" && m.Label[1].GetValue() == method {
				count += m.GetHistogram().GetSampleCount()
			}
		}
	}
	return count
}

func TestProgressDuringBackoffBeforeOpen(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	local := serviceAtGenesis(t, "spec/genesis", "")
	g := archivedServices(t, "consensus")[0]
	stable := serviceAtGenesis(t, "spec/genesis", "")
	q := newSyncSchedule()
	for _, s := range []*service{g, stable} {
		local.gateways = append(local.gateways, peer.AddrInfo{ID: s.host.ID(), Addrs: s.host.Addrs()})
	}
	local.role = ValidatorRole
	anchor, _ := local.node.PublishedL1Anchor()
	signer, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, l1source.ArchivedFacts{anchor.Finality: anchor})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = signer.Close() }()
	local.signer = signer
	route, err := local.operatorRoute(ctx, local.node.RouteAuthority(), protocol.SignedRoute{}, wallClock{}.Now())
	if err != nil {
		t.Fatal(err)
	}
	g.history.ServeSignedReplay(func(uint64) (storage.SignedReplay, error) { return storage.SignedReplay{}, errors.New("transient") })
	startTestGateways(t, local, route)
	if !local.maintainGateways(ctx, q) || q.attempts[g.host.ID()].next.IsZero() || !q.attempts[stable.host.ID()].target.publish {
		t.Fatalf("gateway setup failed %+v", q)
	}
	g.history.ServeSignedReplay(g.node.ExportSignedReplay)
	lookup, release := make(chan struct{}, 1), make(chan struct{})
	stable.host.SetStreamHandler("/metis/routing/lookup/1.0.0", func(s network.Stream) {
		select {
		case lookup <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		_ = s.Reset()
	})
	signed := false
	signer.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if p == protocol.OpenSigning && stage == "signed" {
			signed = true
		}
	}
	done := make(chan error, 1)
	go func() { done <- local.produce(ctx, route, q) }()
	select {
	case <-lookup:
	case <-time.After(4 * time.Second):
		t.Fatal("no lookup")
	}
	if err := g.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, g.host.ID(), g.commonHead())
	close(release)
	err = <-done
	t.Logf("H%d locally, H%d already announced, signed Open=%v, produce returned %v", local.commonHead().H, g.commonHead().H, signed, err)
	if signed || !errors.Is(err, errSyncing) {
		t.Fatal("signed before rechecking new target")
	}
}

func TestOpenCatchUpDuringBackgroundReplay(t *testing.T) { backgroundOverlap(t, "consensus") }
func TestLateReplayConflict(t *testing.T)                { backgroundOverlap(t, "normal") }

func backgroundOverlap(t *testing.T, archive string) {
	t.Chdir("../..")
	ctx := t.Context()
	// Let the local history indexer initialize while building the two archives.
	local := serviceAtGenesis(t, "spec/genesis", "")
	gs := archivedServices(t, archive, "consensus")
	waitForPathHistory(t, local)
	slow, fast := gs[0], gs[1]
	if err := fast.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	for _, g := range gs {
		info := peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()}
		if err := local.host.Connect(ctx, info); err != nil {
			t.Fatal(err)
		}
		awaitRemoteHead(t, local.host, info.ID, g.commonHead())
		local.gateways = append(local.gateways, info)
	}
	// Keep archive export costs outside the two-second request budget.
	records := make(map[uint64]storage.SignedReplay)
	for h := uint64(1); h <= 2; h++ {
		b, err := fast.node.ExportSignedReplay(h)
		if err != nil {
			t.Fatal(err)
		}
		records[h] = b
	}
	fast.history.ServeSignedReplay(func(h uint64) (storage.SignedReplay, error) {
		b, ok := records[h]
		if !ok {
			return b, p2p.ErrMissingHistory
		}
		return b, nil
	})
	// Both paths claim H2. The slow path is already downloading H1.
	slow.host.Update(fast.node.RouteAuthority())
	awaitRemoteHead(t, local.host, slow.host.ID(), fast.commonHead())
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	slow.history.ServeSignedReplay(func(h uint64) (storage.SignedReplay, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return storage.SignedReplay{}, ctx.Err()
		}
		return slow.node.ExportSignedReplay(h)
	})
	n, err := telemetry.New(ctx, telemetry.Config{}, "sequencer", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	local.host.SetTelemetry(n)
	q := newSyncSchedule()
	done := make(chan error, 1)
	go func() { done <- local.scheduledSync(ctx, local.gateways[0], false, q) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("background did not start")
	}
	bid, cancel := context.WithTimeout(ctx, 2*time.Second)
	err = local.catchUpOpen(bid, fast.commonHead())
	cancel()
	status := readLocalStatus(t, local)
	close(release)
	background := <-done
	if status.Head != fast.commonHead() || status.Source != fast.host.ID() || status.State != syncingHistory || status.ProgressObserved.IsZero() {
		t.Errorf("urgent catch-up from %s reported H%d from %s in %s", fast.host.ID(), status.Head.H, status.Source, status.State)
	}
	if calls.Load() != 1 || outboundCount(t, n, "status") != 0 {
		t.Fatalf("slow exports=%d, unexpected Status requests=%d", calls.Load(), outboundCount(t, n, "status"))
	}
	if archive == "normal" {
		if err != nil || !errors.Is(background, consensus.ErrSafetyHalt) || !local.node.Halted() || q.retry() != nil || outboundCount(t, n, "history/signed-replay") != 3 {
			t.Fatalf("late conflict urgent=%v background=%v halted=%t", err, background, local.node.Halted())
		}
		return
	}
	if after := readLocalStatus(t, local); after.Head != status.Head || after.Source != status.Source || after.State != status.State || after.ProgressObserved != status.ProgressObserved {
		t.Error("late authenticated overlap replaced the urgent installation report")
	}
	if err != nil || local.commonHead() != fast.commonHead() || background != nil || q.retry() != nil || outboundCount(t, n, "history/signed-replay") != 3 {
		t.Fatalf("urgent=%v background=%v head=%d manifests=%d", err, background, local.commonHead().H, outboundCount(t, n, "history/signed-replay"))
	}
}

func TestSignedHeaderBeforeAnnouncement(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	local := serviceAtGenesis(t, "spec/genesis", HistoryFull)
	behind := serviceAtGenesis(t, "spec/genesis", HistoryArchive)
	ahead := archivedServices(t, "normal")[0]
	waitForPathHistory(t, local)
	for _, g := range []*service{behind, ahead} {
		g.host.Handle(p2p.HeadersByRange, g.headerExchange().ServeRange)
		if err := local.host.Connect(ctx, peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
		awaitRemoteHead(t, local.host, g.host.ID(), g.commonHead())
	}
	n, err := telemetry.New(ctx, telemetry.Config{}, "observer", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	local.host.SetTelemetry(n)
	start := time.Now()
	signed, err := ahead.node.Records().SignedHeaderAt(1)
	if err != nil {
		t.Fatal(err)
	}
	local.acceptGossipHeader(signed, time.Now())
	if local.node.ObservedHeight() != 1 {
		t.Fatal("missing verified observation")
	}
	q := newSyncSchedule()
	ids := []peer.ID{behind.host.ID()}
	r := local.syncSources(ctx, ids, q)
	if r.State != waitingHeader || q.retry() == nil {
		t.Fatalf("honest lagging peer: %+v", r)
	}
	<-q.retry()
	t.Log("before fallback", time.Since(start), outboundCount(t, n, "status"))
	if got := local.syncSources(ctx, append(ids, ahead.host.ID()), q); got.State != syncingHistory || local.commonHead() != ahead.commonHead() {
		t.Fatalf("no failover %+v", got)
	}
	t.Log("after fallback", time.Since(start))
	if got := outboundCount(t, n, "status"); got != 0 {
		t.Fatalf("unnecessary refresh %d", got)
	}
	if err := local.headerExchange().ObserveNext(signed); err != nil {
		t.Fatalf("late authenticated overlap: %v", err)
	}
	// A real discrepancy still requires confirmation.
	claimed := ahead.node.RouteAuthority()
	claimed.Head.H++
	behind.host.Update(claimed)
	awaitRemoteHead(t, local.host, behind.host.ID(), claimed.Head)
	if got := local.syncSources(ctx, ids, q); got.State != blockedHistory {
		t.Fatalf("unfulfilled declaration: %+v", got)
	}
	timeout := time.After(2 * time.Second)
	for outboundCount(t, n, "status") == 0 {
		select {
		case <-timeout:
			t.Fatal("missing discrepancy refresh")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Finish first-commit PathDB indexing before starting peer silence or Bid clocks.
func waitForPathHistory(t *testing.T, local *service) {
	t.Helper()
	ctx := t.Context()
	header := local.node.CurrentHeader()
	state, err := local.node.ExecutionChain().StateAtContext(ctx, header.Root, header.Number)
	if err != nil {
		t.Fatal(err)
	}
	if err = storage.WaitPathHistory(ctx, state.Database().TrieDB()); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryConfirmation(t *testing.T) {
	for _, tc := range []struct {
		final   error
		reason  string
		refresh bool
	}{
		{p2p.ErrInvalidHeaderPage, "invalid_header", true},
		{p2p.ErrInvalidBundle, "invalid_bundle", true},
		{errSyncing, "superseded", false},
		{consensus.ErrSafetyHalt, "conflict", false},
		{context.Canceled, "canceled", false},
		{p2p.ErrNoHeaderService, "no_header_service", false},
		{protocol.ErrUnsupportedVersion, "unsupported_version", false},
	} {
		err := afterFallback(t.Context(), tc.final, errors.Join(context.DeadlineExceeded, p2p.ErrMissingHistory))
		if !errors.Is(err, tc.final) || syncFailure(err, true) != tc.reason || needsConfirmation(err, protocol.Head{H: 4}, protocol.Head{H: 5}) != tc.refresh {
			t.Errorf("final reason %s, refresh %t: %v", tc.reason, tc.refresh, err)
		}
	}
	local, reported := protocol.Head{H: 4}, protocol.Head{H: 4, E: 1}
	for _, err := range []error{nil, context.DeadlineExceeded, context.Canceled, p2p.ErrNoHeaderService, consensus.ErrSafetyHalt} {
		if needsConfirmation(err, local, reported) {
			t.Fatal("unexpected refresh", err)
		}
	}
	for _, err := range []error{p2p.ErrInvalidBundle, p2p.ErrInvalidHeaderPage, p2p.ErrMissingHistory} {
		if !needsConfirmation(err, local, protocol.Head{H: 5}) {
			t.Fatal("missed contradictory claim", err)
		}
	}
}

func additionalProgressHost(t *testing.T, local, gateway *service, auth consensus.RouteAuthority) *p2p.Host {
	t.Helper()
	want := len(local.host.ProgressPaths(gateway.host.ID())) + 1
	key := gateway.host.Peerstore().PrivKey(gateway.host.ID())
	h, err := p2p.New(key, auth, ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if err = h.Connect(t.Context(), peer.AddrInfo{ID: local.host.ID(), Addrs: local.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(3 * time.Second)
	for len(local.host.ProgressPaths(h.ID())) != want {
		select {
		case <-local.host.Progress():
		case <-timeout:
			t.Fatal("additional connection not admitted")
		}
	}
	return h
}

func TestFailedPublicationWithSecondaryLease(t *testing.T)         { publicationPaths(t, false) }
func TestSameHeadPublicationRequiresLeasedConnection(t *testing.T) { publicationPaths(t, true) }

func publicationFixture(t *testing.T) (*service, *service, consensus.RouteAuthority) {
	t.Chdir("../..")
	ctx := t.Context()
	local := archivedServices(t, "consensus")[0]
	first := local.node.RouteAuthority()
	if err := local.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	g := serviceAtGenesis(t, "spec/genesis", "")
	info := peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()}
	local.gateways = []peer.AddrInfo{info}
	local.role = ValidatorRole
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
	startTestGateways(t, local, route)
	return local, g, first
}

func publicationPaths(t *testing.T, sameHead bool) {
	ctx := t.Context()
	local, g, first := publicationFixture(t)
	info, auth := local.gateways[0], local.node.RouteAuthority()
	if sameHead {
		first = g.node.RouteAuthority()
	}
	primary := additionalProgressHost(t, local, g, first)
	if sameHead {
		var wrong, received atomic.Int32
		primary.Handle(p2p.Publish, func(peer.ID, []byte) ([]byte, error) { wrong.Add(1); return nil, nil })
		g.host.Handle(p2p.Publish, func(peer.ID, []byte) ([]byte, error) { received.Add(1); return nil, nil })
		q := newSyncSchedule()
		lease := local.leasePath(info.ID, auth)
		for _, p := range local.host.ProgressPaths(info.ID) {
			if p.Connection != lease {
				q.attempts[info.ID] = syncAttempt{target: syncTarget{connection: p.Connection}}
			}
		}
		if err := local.scheduledSync(ctx, info, true, q); err != nil {
			t.Fatal(err)
		}
		for _, check := range q.attempts[info.ID].paths {
			if check.ready != (check.sample.Connection == lease) {
				t.Fatal("publication credit crossed connections")
			}
		}
		if wrong.Load() != 0 || received.Load() != 2 || local.checkGatewayLease(q) != nil {
			t.Fatalf("unleased=%d leased=%d", wrong.Load(), received.Load())
		}
		g.host.Handle(p2p.Publish, func(peer.ID, []byte) ([]byte, error) { return nil, errors.New("lease rejected publication") })
		q = newSyncSchedule()
		if local.scheduledSync(ctx, info, true, q) == nil || local.checkGatewayLease(q) == nil || wrong.Load() != 0 {
			t.Fatal("unleased ACK substituted for leased failure")
		}
		return
	}
	var calls atomic.Int32
	for _, h := range []*p2p.Host{primary, g.host} {
		h.Handle(p2p.Publish, func(peer.ID, []byte) ([]byte, error) { calls.Add(1); return nil, errors.New("publication refused") })
	}
	// Renew the secondary lease between the publication check and Open.
	worker := local.links.byPeer[info.ID]
	held := worker.lease.Swap(nil)
	q := newSyncSchedule()
	err := local.scheduledSync(ctx, info, true, q)
	worker.lease.Store(held)
	lease := local.leasePath(info.ID, auth)
	a := q.attempts[info.ID]
	if err == nil || calls.Load() == 0 || lease == "" || lease == a.target.connection || a.target.remote.H != 1 || q.retry() == nil {
		t.Fatalf("publication=%v calls=%d lease=%q target=%+v", err, calls.Load(), lease, a.target)
	}
	if progress, registration := local.checkOpenProgress(q), local.checkGatewayLease(q); progress == nil || registration == nil {
		t.Fatal("H0 overlap authorized Open after failed H2 publication")
	}
}

func TestSecondaryPathRetry(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	nodes := archivedServices(t, "consensus", "consensus")
	local, g := nodes[0], nodes[1]
	info := peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()}
	local.gateways = []peer.AddrInfo{info}
	if err := local.host.Connect(ctx, info); err != nil {
		t.Fatal(err)
	}
	q := newSyncSchedule()
	if err := local.scheduledSync(ctx, info, true, q); err != nil {
		t.Fatal(err)
	}
	claim := g.node.RouteAuthority()
	claim.Head.BlockID[0] ^= 1
	backup := additionalProgressHost(t, local, g, claim)
	var calls atomic.Int32
	unavailable := func(peer.ID, []byte) ([]byte, error) { calls.Add(1); return nil, context.DeadlineExceeded }
	for _, h := range []*p2p.Host{backup, g.host} {
		h.Handle(p2p.SignedReplayManifest, unavailable)
	}
	for attempt := range 2 {
		before := calls.Load()
		if err := local.scheduledSync(ctx, info, true, q); err != nil || local.checkOpenProgress(q) != nil || calls.Load() <= before {
			t.Fatalf("attempt %d primary=%v manifest calls=%d", attempt, err, calls.Load())
		}
		if attempt == 0 {
			retry := q.retry()
			if retry == nil {
				t.Fatal("secondary failure left no retry")
			}
			<-retry
		}
	}
	third := additionalProgressHost(t, local, g, claim)
	third.Handle(p2p.SignedReplayManifest, unavailable)
	before := calls.Load()
	if err := local.scheduledSync(ctx, info, true, q); err != nil || local.checkOpenProgress(q) != nil || calls.Load()-before != 1 {
		t.Fatalf("identical secondary claims made %d manifest requests: %v", calls.Load()-before, err)
	}
}

func TestRangeHeaderObservationTriggersSourceFailover(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	local := serviceAtGenesis(t, "spec/genesis", HistoryFull)
	waitForPathHistory(t, local)
	local.headerWake = make(chan struct{}, 1)
	nodes := archivedServices(t, "consensus", "consensus")
	a, b := nodes[0], nodes[1]
	b.host.Update(local.node.RouteAuthority())
	b.host.Handle(p2p.HeadersByRange, local.headerExchange().ServeRange)
	a.host.Handle(p2p.HeadersByRange, a.headerExchange().ServeRange)
	a.host.Handle(p2p.SignedReplayManifest, func(peer.ID, []byte) ([]byte, error) { return nil, errors.New("replay unavailable") })
	for _, g := range nodes {
		if err := local.host.Connect(ctx, peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
	}
	awaitRemoteHead(t, local.host, a.host.ID(), a.commonHead())
	awaitRemoteHead(t, local.host, b.host.ID(), local.commonHead())
	q := newSyncSchedule()
	if r := local.syncSources(ctx, []peer.ID{b.host.ID()}, q); r.State != waitingHeader || q.retry() != nil {
		t.Fatal("initial empty page", r)
	}
	b.host.Handle(p2p.HeadersByRange, b.headerExchange().ServeRange)
	if r := local.syncSources(ctx, []peer.ID{a.host.ID()}, q); r.State != blockedHistory || local.commonHead().H != 0 {
		t.Fatal("expected missing replay", r)
	}
	select {
	case <-local.headerWake:
	default:
		t.Fatal("authenticated range header did not wake other sources")
	}
	signed, err := a.node.Records().SignedHeaderAt(1)
	if err != nil {
		t.Fatal(err)
	}
	if err = local.headerExchange().ObserveNext(signed); err != nil {
		t.Fatal(err)
	}
	if len(local.headerWake) != 0 || !local.evidence.HeaderReceived.IsZero() {
		t.Fatal("duplicate wake or live receipt from range")
	}
	if err = a.host.Close(); err != nil {
		t.Fatal(err)
	}
	if head, conn := local.host.CachedProgress(b.host.ID()); head.H != 0 || conn != q.attempts[b.host.ID()].target.connection {
		t.Fatal("backup progress changed before failover")
	}
	if r := local.syncSources(ctx, []peer.ID{b.host.ID()}, q); r.State != syncingHistory || local.commonHead() != b.commonHead() {
		t.Fatal("stale announcement blocked failover", r)
	}
}

func TestRestartRestoresObservedSyncTarget(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	dir := t.TempDir()
	source := archivedServices(t, "consensus")[0]
	signed, err := source.node.Records().SignedHeaderAt(1)
	if err != nil {
		t.Fatal(err)
	}
	nChain, _, err := openNodeWithMaterials(ctx, dir, "spec/genesis", developmentArtifacts)
	if err != nil {
		t.Fatal(err)
	}
	n := nChain.node
	if err = errors.Join(n.ObserveNextHeader(signed, nil), n.Close()); err != nil {
		t.Fatal(err)
	}
	local := serviceAtDataDir(t, dir, "spec/genesis", HistoryFull)
	source.host.Update(local.node.RouteAuthority())
	source.host.Handle(p2p.HeadersByRange, local.headerExchange().ServeRange)
	id := source.host.ID()
	if err = local.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: source.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, id, local.commonHead())
	q := newSyncSchedule()
	if r := local.syncSources(ctx, []peer.ID{id}, q); r.State != waitingHeader || q.attempts[id].target.observed != 1 || q.retry() == nil {
		t.Fatal("lost pending H1 after restart", r)
	}
	local.headerWake = make(chan struct{}, 1)
	received := time.Now()
	local.acceptGossipHeader(signed, received)
	if len(local.headerWake) != 0 || !local.evidence.HeaderReceived.Equal(received) {
		t.Fatal("live duplicate lost its independent PBTS receipt or woke the scheduler twice")
	}
}

func TestFailedHigherPathDoesNotBlockLeasedPublication(t *testing.T) {
	local, g, _ := publicationFixture(t)
	info := local.gateways[0]
	claim := local.node.RouteAuthority()
	claim.Head.H++
	higher := additionalProgressHost(t, local, g, claim)
	var pulls, published atomic.Int32
	for _, h := range []*p2p.Host{g.host, higher} {
		h.Handle(p2p.SignedReplayManifest, func(peer.ID, []byte) ([]byte, error) { pulls.Add(1); return nil, errors.New("H3 unavailable") })
	}
	g.host.Handle(p2p.Publish, func(peer.ID, []byte) ([]byte, error) { published.Add(1); return nil, nil })
	q := newSyncSchedule()
	_ = local.scheduledSync(t.Context(), info, true, q)
	if pulls.Load() == 0 || published.Load() != 2 || q.retry() == nil || local.checkOpenProgress(q) != nil || local.checkGatewayLease(q) != nil {
		t.Fatalf("H3 pulls=%d H1-H2 publications=%d lease=%v", pulls.Load(), published.Load(), local.checkGatewayLease(q))
	}
	before := pulls.Load()
	<-q.retry()
	_ = local.scheduledSync(t.Context(), info, true, q)
	if pulls.Load() <= before || published.Load() != 2 {
		t.Fatal("download retry lost or repeated acknowledged publication")
	}
}

func TestSecondaryProgressPreservesPublicationBackoff(t *testing.T) {
	local, g, first := publicationFixture(t)
	info := local.gateways[0]
	secondary := additionalProgressHost(t, local, g, g.node.RouteAuthority())
	var calls atomic.Int32
	g.host.Handle(p2p.Publish, func(peer.ID, []byte) ([]byte, error) { calls.Add(1); return nil, errors.New("publish unavailable") })
	q := newSyncSchedule()
	q.sample = func(time.Duration) time.Duration { return syncRetryMaxInterval }
	if err := local.scheduledSync(t.Context(), info, true, q); err == nil || calls.Load() != 1 || q.retry() == nil {
		t.Fatal("missing failed publication", err)
	}
	secondary.Update(first)
	awaitRemoteHead(t, local.host, info.ID, first.Head)
	_ = local.scheduledSync(t.Context(), info, true, q)
	if calls.Load() != 1 || q.retry() == nil {
		t.Fatalf("secondary progress triggered %d Publish requests", calls.Load())
	}
	if known, _ := checkedPaths(local.host.ProgressPaths(info.ID), q.attempts[info.ID].paths, local.commonHead(), false); !known {
		t.Fatal("new secondary claim was not checked")
	}
	<-q.retry()
	_ = local.scheduledSync(t.Context(), info, true, q)
	if calls.Load() != 2 {
		t.Fatal("lost publication retry", calls.Load())
	}
}

func TestCancelledPublicationDoesNotGrantReadiness(t *testing.T) {
	local, g, _ := publicationFixture(t)
	info := local.gateways[0]
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	g.host.Handle(p2p.Publish, func(peer.ID, []byte) ([]byte, error) {
		if calls.Add(1) == 1 {
			cancel()
			return nil, errors.New("interrupted before ACK")
		}
		return nil, nil
	})
	q := newSyncSchedule()
	if err := local.scheduledSync(ctx, info, true, q); err == nil || ctx.Err() == nil || calls.Load() != 1 || local.checkGatewayLease(q) == nil {
		t.Fatal("expected cancelled H1 publication without readiness", err)
	}
	if err := local.scheduledSync(t.Context(), info, true, q); err != nil || calls.Load() != 3 || local.checkGatewayLease(q) != nil {
		t.Fatalf("missing H1 and H2 retry after cancellation: calls=%d lease=%v err=%v", calls.Load(), local.checkGatewayLease(q), err)
	}
	if err := local.scheduledSync(t.Context(), info, true, q); err != nil || calls.Load() != 3 {
		t.Fatal("acknowledged publication repeated", err)
	}
}

func TestSecondaryProgressPreservesDownloadBackoff(t *testing.T) {
	local, g, first := publicationFixture(t)
	info := local.gateways[0]
	claim := local.node.RouteAuthority()
	claim.Head.H++
	higher := additionalProgressHost(t, local, g, claim)
	var pulls, published atomic.Int32
	for _, h := range []*p2p.Host{g.host, higher} {
		h.Handle(p2p.SignedReplayManifest, func(peer.ID, []byte) ([]byte, error) { pulls.Add(1); return nil, errors.New("H3 unavailable") })
	}
	g.host.Handle(p2p.Publish, func(peer.ID, []byte) ([]byte, error) { published.Add(1); return nil, nil })
	q := newSyncSchedule()
	q.sample = func(time.Duration) time.Duration { return syncRetryMaxInterval }
	_ = local.scheduledSync(t.Context(), info, true, q)
	deadline := q.attempts[info.ID].next
	if deadline.IsZero() || pulls.Load() != 1 || published.Load() != 2 {
		t.Fatal("missing initial download or publications")
	}
	g.host.Update(first)
	timeout := time.After(3 * time.Second)
	for !slices.ContainsFunc(local.host.ProgressPaths(info.ID), func(p p2p.ProgressPath) bool { return p.Head == first.Head }) {
		select {
		case <-local.host.Progress():
		case <-timeout:
			t.Fatal("missing H1 announcement")
		}
	}
	_ = local.scheduledSync(t.Context(), info, true, q)
	if pulls.Load() != 1 || published.Load() != 2 || !q.attempts[info.ID].next.Equal(deadline) || local.checkGatewayLease(q) != nil {
		t.Fatalf("after secondary advance: pulls=%d publications=%d lease=%v", pulls.Load(), published.Load(), local.checkGatewayLease(q))
	}
	<-q.retry()
	_ = local.scheduledSync(t.Context(), info, true, q)
	if pulls.Load() != 2 || published.Load() != 2 {
		t.Fatal("lost ordinary H3 retry or repeated H2 publication")
	}
}

func TestSecondaryInstallResetsDeferredDownload(t *testing.T) { secondaryInstall(t, true) }
func TestSecondaryInstallResetsFreshFailure(t *testing.T)     { secondaryInstall(t, false) }

func secondaryInstall(t *testing.T, deferred bool) {
	local, g, _ := publicationFixture(t)
	ctx := t.Context()
	info := local.gateways[0]
	src := unpackHistory(t, "consensus")
	if err := g.node.ReplayDirectory(ctx, src, 3, nil); err != nil {
		t.Fatal(err)
	}
	h3 := g.node.RouteAuthority()
	if err := g.node.ReplayDirectory(ctx, src, 4, nil); err != nil {
		t.Fatal(err)
	}
	// The leased connection starts at H2. Its H3 announcement can arrive
	// before the first H4 check or during the resulting backoff.
	g.host.Update(local.node.RouteAuthority())
	awaitRemoteHead(t, local.host, info.ID, local.commonHead())
	higher := additionalProgressHost(t, local, g, g.node.RouteAuthority())
	var h3Calls, h4Calls atomic.Int32
	for _, h := range []*p2p.Host{higher, g.host} {
		h.ServeHistoryParts(g.node.ExportReplayPart).ServeSignedReplay(func(height uint64) (storage.SignedReplay, error) {
			switch height {
			case 3:
				if h3Calls.Add(1) > 1 {
					return g.node.ExportSignedReplay(height)
				}
			case 4:
				h4Calls.Add(1)
			}
			return storage.SignedReplay{}, errors.New("replay unavailable")
		})
	}
	q := newSyncSchedule()
	q.sample = func(time.Duration) time.Duration { return syncRetryMaxInterval }
	if deferred {
		_ = local.scheduledSync(ctx, info, true, q)
		if h3Calls.Load() != 1 || q.retry() == nil || local.checkGatewayLease(q) != nil {
			t.Fatal("missing H3 failure or H2 lease")
		}
	}
	g.host.Update(h3)
	timeout := time.After(3 * time.Second)
	for !slices.ContainsFunc(local.host.ProgressPaths(info.ID), func(p p2p.ProgressPath) bool { return p.Head == h3.Head }) {
		select {
		case <-local.host.Progress():
		case <-timeout:
			t.Fatal("missing leased H3")
		}
	}
	err := local.scheduledSync(ctx, info, true, q)
	if local.commonHead() != h3.Head || h3Calls.Load() != 2 {
		t.Fatalf("secondary install H%d calls=%d err=%v", local.commonHead().H, h3Calls.Load(), err)
	}
	if progress, lease := local.checkOpenProgress(q), local.checkGatewayLease(q); progress == nil || lease == nil || !errors.Is(err, errSyncing) {
		t.Errorf("unchecked H4 after H3 install: sync=%v progress=%v lease=%v", err, progress, lease)
	}
	if next := q.attempts[info.ID].next; next.IsZero() || next.After(time.Now()) {
		t.Fatal("H4 did not become immediately due")
	}
	select {
	case <-q.retry():
	case <-time.After(time.Second):
		t.Fatal("scheduler did not wake for H4")
	}
	_ = local.scheduledSync(ctx, info, true, q)
	if h4Calls.Load() != 1 || q.retry() == nil || local.checkOpenProgress(q) != nil || local.checkGatewayLease(q) != nil {
		t.Fatalf("H4 attempts=%d progress=%v lease=%v", h4Calls.Load(), local.checkOpenProgress(q), local.checkGatewayLease(q))
	}
}

func TestUnleasedGatewayProgressDuringBackoff(t *testing.T) {
	local, stable, _ := publicationFixture(t)
	stable.host.Update(local.node.RouteAuthority())
	awaitRemoteHead(t, local.host, stable.host.ID(), local.commonHead())
	g := serviceAtGenesis(t, "spec/genesis", "")
	info := peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()}
	local.gateways = append(local.gateways, info)
	claim := local.node.RouteAuthority()
	claim.Head.H++
	g.host.Update(claim)
	var calls atomic.Int32
	g.host.Handle(p2p.SignedReplayManifest, func(peer.ID, []byte) ([]byte, error) { calls.Add(1); return nil, errors.New("unavailable") })
	if err := local.host.Connect(t.Context(), info); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, info.ID, claim.Head)
	q := newSyncSchedule()
	q.sample = func(time.Duration) time.Duration { return syncRetryMaxInterval }
	local.maintainGateways(t.Context(), q)
	next := q.attempts[info.ID].next
	if calls.Load() != 1 || next.IsZero() || local.checkOpenProgress(q) != nil || local.checkGatewayLease(q) != nil {
		t.Fatal("missing initial failure or healthy lease")
	}
	claim.Head.ExecutionRoot[0] ^= 1
	g.host.Update(claim)
	awaitRemoteHead(t, local.host, info.ID, claim.Head)
	if local.checkOpenProgress(q) == nil {
		t.Fatal("unchecked claim allowed Open")
	}
	local.maintainGateways(t.Context(), q)
	if calls.Load() != 2 || local.checkOpenProgress(q) != nil || q.attempts[info.ID].next != next {
		t.Fatalf("changed unleased claim: requests=%d progress=%v", calls.Load(), local.checkOpenProgress(q))
	}
	_ = local.scheduledSync(t.Context(), info, true, q)
	if calls.Load() != 2 || q.attempts[info.ID].next != next {
		t.Fatal("registration restarted failed download")
	}
}

func TestSlowProductionCheckPreservesDueRetry(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	local := serviceAtGenesis(t, "spec/genesis", "")
	g := archivedServices(t, "consensus")[0]
	info := peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()}
	if err := local.host.Connect(ctx, info); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, info.ID, g.commonHead())
	var requests atomic.Int32
	release := make(chan time.Time, 1)
	g.history.ServeSignedReplay(func(uint64) (storage.SignedReplay, error) {
		if requests.Add(1) == 2 {
			deadline := <-release
			<-time.After(time.Until(deadline))
		}
		return storage.SignedReplay{}, errors.New("unavailable")
	})
	q := newSyncSchedule()
	q.sample = func(time.Duration) time.Duration { return time.Second }
	_ = local.scheduledSync(ctx, info, true, q)
	first := q.attempts[info.ID]
	claim := g.node.RouteAuthority()
	claim.Head.H++
	g.host.Update(claim)
	awaitRemoteHead(t, local.host, info.ID, claim.Head)
	release <- first.next
	if first.next.IsZero() || !time.Now().Before(first.next) {
		t.Fatal("missing active deadline")
	}
	_ = local.scheduledSync(ctx, info, true, q)
	if a := q.attempts[info.ID]; requests.Load() != 2 || a.gapRetry != first.gapRetry || time.Now().Before(first.next) {
		t.Fatalf("slow check displaced retry: %v -> %v", first.gapRetry, a.gapRetry)
	}
	_ = local.scheduledSync(ctx, info, true, q)
	if requests.Load() != 3 || q.attempts[info.ID].delay != 2*first.delay {
		t.Fatal("ordinary retry did not advance backoff once")
	}
}

func TestOverlapFailureDoesNotDelayFirstDownload(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	local := archivedServices(t, "consensus")[0]
	claim := local.node.RouteAuthority()
	claim.Head.ExecutionRoot[0] ^= 1
	if err := local.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	source := serviceAtGenesis(t, "spec/genesis", "")
	source.host.Update(claim)
	info := peer.AddrInfo{ID: source.host.ID(), Addrs: source.host.Addrs()}
	if err := local.host.Connect(ctx, info); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, info.ID, claim.Head)
	other := additionalProgressHost(t, local, source, source.node.RouteAuthority())
	var requests atomic.Int32
	for _, h := range []*p2p.Host{source.host, other} {
		h.Handle(p2p.SignedReplayManifest, func(peer.ID, []byte) ([]byte, error) {
			requests.Add(1)
			return nil, errors.New("unavailable")
		})
	}
	q := newSyncSchedule()
	q.sample = func(time.Duration) time.Duration { return syncRetryMaxInterval }
	if err := local.scheduledSync(ctx, info, false, q); !errors.Is(err, p2p.ErrHeadMismatch) || requests.Load() != 0 {
		t.Fatalf("expected only H1 overlap failure: %v", err)
	}
	claim = local.node.RouteAuthority()
	claim.Head.H = 3
	other.Update(claim)
	awaitRemoteHead(t, local.host, info.ID, claim.Head)
	if err := local.scheduledSync(ctx, info, false, q); err == nil || requests.Load() != 1 {
		t.Fatalf("first H3 requests = %d, err = %v", requests.Load(), err)
	}
	retry := q.attempts[info.ID].next
	claim.Head.H = 4
	source.host.Update(claim)
	awaitRemoteHead(t, local.host, info.ID, claim.Head)
	if err := local.scheduledSync(ctx, info, false, q); !errors.Is(err, errRetryPending) || requests.Load() != 1 || q.attempts[info.ID].next != retry {
		t.Fatalf("H4 changed pending H3 retry: %d requests, %v", requests.Load(), err)
	}
}
