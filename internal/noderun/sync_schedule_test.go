package noderun

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestSyncRetrySchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := make(syncSchedule)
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
		if q[id].delay != 250*time.Millisecond {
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
	source := archivedServices(t, "normal")[0]
	local := serviceAtGenesis(t, "spec/genesis", HistoryFull)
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
	q := make(syncSchedule)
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
	if err := local.syncTarget(ctx, info, changed, false); err == nil || local.node.Halted() || local.commonHead() != head {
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
	q := make(syncSchedule)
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

func TestProgressDuringCircuitPreparation(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	g := archivedServices(t, "consensus")[0]
	local := serviceAtGenesis(t, "spec/genesis", "")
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
	q := make(syncSchedule)
	if err := local.scheduledSync(ctx, info, true, q); err != nil {
		t.Fatal(err)
	}
	if err := local.checkOpenProgress(q); err != nil {
		t.Fatal(err)
	}
	lookup, release := make(chan struct{}, 1), make(chan struct{})
	g.host.SetStreamHandler("/metis/routing/lookup/1.0.0", func(s network.Stream) {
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
	done := make(chan error, 1)
	go func() { done <- local.produce(ctx, protocol.SignedRoute{}, q) }()
	select {
	case <-lookup:
	case <-time.After(3 * time.Second):
		t.Fatal("no circuit preparation")
	}
	g.host.Update(g.node.RouteAuthority())
	awaitRemoteHead(t, local.host, info.ID, g.commonHead())
	close(release)
	if err := <-done; !errors.Is(err, errSyncing) {
		t.Fatalf("fresh production: %v", err)
	}
	duty, err := signer.AuctionDuty(1, protocol.FirstAttempt)
	if err != nil || duty.Open != nil {
		t.Fatal("reserved stale Open", err)
	}
}
