package noderun

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

func TestPartialPublicationRetry(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"unchanged", "delayed announcement", "lease interruption"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			local, g, first := publicationFixture(t)
			info := local.gateways[0]
			var h1, h2 atomic.Int32
			g.host.Handle(p2p.Publish, func(_ peer.ID, raw []byte) ([]byte, error) {
				var msg p2p.ReplayPublication
				if err := p2p.Decode(raw, &msg); err != nil {
					return nil, err
				}
				r, err := protocol.DecodeRecord(msg.Replay.Record)
				if err != nil {
					return nil, err
				}
				if r.Open.Parent.H == 0 {
					h1.Add(1)
				} else if h2.Add(1) == 1 {
					return nil, errors.New("H2 unavailable")
				}
				return nil, nil
			})
			q := newSyncSchedule()
			q.sample = func(time.Duration) time.Duration { return syncRetryMaxInterval }
			if err := local.scheduledSync(t.Context(), info, true, q); err == nil || h1.Load() != 1 || h2.Load() != 1 || local.checkGatewayLease(q) == nil {
				t.Fatal("missing partial publication", err)
			}
			deadline := q.attempts[info.ID].publication.next
			switch mode {
			case "delayed announcement":
				g.host.Update(first)
				awaitRemoteHead(t, local.host, info.ID, first.Head)
			case "lease interruption":
				_ = local.scheduledSync(t.Context(), info, false, q)
				if q.retry() != nil {
					t.Fatal("paused publication kept timer active")
				}
			}
			_ = local.scheduledSync(t.Context(), info, true, q)
			if h1.Load() != 1 || h2.Load() != 1 || q.attempts[info.ID].publication.next != deadline || q.retry() == nil {
				t.Fatalf("early retry H1=%d H2=%d", h1.Load(), h2.Load())
			}
			<-q.retry()
			if err := local.scheduledSync(t.Context(), info, true, q); err != nil || h1.Load() != 1 || h2.Load() != 2 || local.checkGatewayLease(q) != nil {
				t.Fatalf("retry H1=%d H2=%d err=%v", h1.Load(), h2.Load(), err)
			}
		})
	}
}

func TestDelayedHeadAfterCompletePublication(t *testing.T) {
	t.Parallel()
	local, g, first := publicationFixture(t)
	info := local.gateways[0]
	var calls atomic.Int32
	g.host.Handle(p2p.Publish, func(peer.ID, []byte) ([]byte, error) {
		if calls.Add(1) > 2 {
			return nil, errors.New("unexpected duplicate")
		}
		return nil, nil
	})
	q := newSyncSchedule()
	check := func() {
		t.Helper()
		err := local.scheduledSync(t.Context(), info, true, q)
		if err != nil || calls.Load() != 2 || q.retry() != nil || local.checkOpenProgress(q) != nil || local.checkGatewayLease(q) != nil {
			t.Fatalf("Publish calls=%d lease=%v err=%v", calls.Load(), local.checkGatewayLease(q), err)
		}
	}
	check()
	g.host.Update(first)
	awaitRemoteHead(t, local.host, info.ID, first.Head)
	check()
}

func TestChangedPrefixDoesNotReusePublication(t *testing.T) {
	t.Parallel()
	local, g, first := publicationFixture(t)
	info := local.gateways[0]
	var calls atomic.Int32
	g.host.Handle(p2p.Publish, func(peer.ID, []byte) ([]byte, error) {
		if calls.Add(1) > 2 {
			return nil, errors.New("new publication refused")
		}
		return nil, nil
	})
	q := newSyncSchedule()
	if err := local.scheduledSync(t.Context(), info, true, q); err != nil || local.checkGatewayLease(q) != nil {
		t.Fatal("initial publication", err)
	}
	first.Head.ExecutionRoot[0] ^= 1
	g.host.Update(first)
	awaitRemoteHead(t, local.host, info.ID, first.Head)
	if err := local.scheduledSync(t.Context(), info, true, q); err == nil || local.checkGatewayLease(q) == nil || local.node.Halted() {
		t.Fatal("inconsistent prefix inherited ACKs or caused halt", err)
	}
}
