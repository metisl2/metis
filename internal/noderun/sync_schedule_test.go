package noderun

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/p2p"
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
