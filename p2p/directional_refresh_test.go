package p2p

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
)

func TestDirectionalRefresh(t *testing.T) {
	t.Parallel()
	t.Run("F1", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			st := connectionState{confirmed: time.Now()}
			dial, d := st.refreshDue(time.Time{}, silenceInterval(network.DirOutbound), false)
			fallback, f := st.refreshDue(time.Time{}, silenceInterval(network.DirInbound), false)
			if d != "silence" || f != "fallback" {
				t.Fatal(d, f)
			}
			time.Sleep(12 * time.Second)
			if !time.Now().Equal(dial) || !time.Now().Before(fallback) {
				t.Fatal("silence order")
			}
			// A superseded reply can leave an already overdue silence timer.
			limited, _ := st.refreshDue(time.Now(), statusRefreshInterval, false)
			if time.Until(limited) != time.Second {
				t.Fatal("overdue silence bypassed rate limit")
			}
			st.confirmed = time.Now()
			next, _ := st.refreshDue(time.Time{}, silenceInterval(network.DirInbound), false)
			urgent, _ := st.refreshDue(time.Now(), silenceInterval(network.DirInbound), true)
			if time.Until(urgent) != time.Second {
				t.Fatal("anomaly interval")
			}
			time.Sleep(3 * time.Second)
			if !time.Now().Equal(fallback) || !time.Now().Before(next) {
				t.Fatal("fallback timing")
			}
		})
	})
	t.Run("F2", func(t *testing.T) {
		a, b := newTransportPeer(t), newTransportPeer(t)
		c := connectStatus(t, a, b)
		first := a.ProgressPaths(b.ID())[0]
		backup, err := NewPublic(b.Peerstore().PrivKey(b.ID()), consensus.RouteAuthority{}, ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = backup.Close() }()
		connectStatus(t, backup, a)
		timeout := time.After(3 * time.Second)
		for len(a.ProgressPaths(b.ID())) < 2 {
			select {
			case <-timeout:
				t.Fatal("second connection")
			case <-a.Progress():
			}
		}
		calls := make(chan time.Time, 8)
		wrong := make(chan struct{}, 1)
		backup.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error { signal(wrong); return backup.acceptStatus(ctx, s) })
		started := make(chan struct{})
		permit := make(chan struct{})
		b.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error {
			calls <- time.Now()
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-permit:
			case <-ctx.Done():
				return ctx.Err()
			}
			return b.acceptStatus(ctx, s)
		})
		a.RequestRefresh(b.ID(), first)
		select {
		case <-started:
		case <-timeout:
			t.Fatal("no refresh")
		}
		for range 20 {
			a.RequestRefresh(b.ID(), first)
		}
		st := a.track(c)
		changed := first.Head
		changed.ExecutionRoot[0]++
		a.observe(st, changed, announcement, 0)
		for _, sample := range a.ProgressPaths(b.ID()) {
			if sample.Connection == first.Connection {
				if sample.Revision == first.Revision {
					t.Fatal("F4 unchanged revision")
				}
				for range 20 {
					a.RequestRefresh(b.ID(), sample)
				}
			}
		}
		close(permit)
		start := <-calls
		select {
		case next := <-calls:
			if next.Sub(start) < 950*time.Millisecond {
				t.Fatal("rate limit")
			}
		case <-timeout:
			t.Fatal("lost follow-up")
		}
		_ = c.Close()
		a.RequestRefresh(b.ID(), first)
		select {
		case <-wrong:
			t.Fatal("wrong path")
		case <-calls:
			t.Fatal("duplicate")
		case <-time.After(1100 * time.Millisecond):
		}
	})
	t.Run("F3", func(t *testing.T) {
		a, b := newTransportPeer(t), newTransportPeer(t)
		c := connectStatus(t, a, b)
		st := a.track(c)
		drop := func(context.Context, network.Stream) error { return errors.New("dropped") }
		a.handleStream(t.Context(), headUpdate, nil, drop)
		b.handleStream(t.Context(), headUpdate, nil, drop)
		left, right := protocol.Head{H: 2, E: 1}, protocol.Head{H: 3, E: 1}
		start := time.Now()
		a.Update(consensus.RouteAuthority{Head: left})
		b.Update(consensus.RouteAuthority{Head: right})
		// A later confirmation at the dialer postpones its own refresh only.
		time.Sleep(4 * time.Second)
		a.observe(st, protocol.Head{H: 1}, announcement, 0)
		waitProgress(t, b, a, left, 17*time.Second)
		waitProgress(t, a, b, right, time.Second)
		if elapsed := time.Since(start); elapsed < 14*time.Second || elapsed > 17*time.Second {
			t.Fatal("listener deadline", elapsed)
		}
		t.Log("both lost announcements recovered after", time.Since(start))
	})
	t.Run("F4", func(t *testing.T) {
		a, b := newTransportPeer(t), newTransportPeer(t)
		st := a.track(connectStatus(t, a, b))
		a.lock.RLock()
		gen, rev, head := st.generation, st.headRevision, st.remote
		a.lock.RUnlock()
		a.observe(st, head, statusRequest, gen)
		a.lock.RLock()
		defer a.lock.RUnlock()
		if st.generation != gen+1 || st.headRevision != rev {
			t.Fatal("reverse confirmation changed revision")
		}
	})
}

func TestSilentExchangeMinute(t *testing.T) {
	t.Parallel()
	a, b := newTransportPeer(t), newTransportPeer(t)
	connectStatus(t, a, b)
	type observation struct {
		direction string
		at        time.Duration
	}
	samples := make(chan observation, 20)
	start := time.Now()
	record := func(h *Host, direction string) {
		h.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error {
			samples <- observation{direction, time.Since(start)}
			return h.acceptStatus(ctx, s)
		})
	}
	record(a, "listener")
	record(b, "dialer")
	end := time.After(61 * time.Second)
	n := 0
	for {
		select {
		case got := <-samples:
			n++
			t.Log(got.direction, got.at)
			if got.direction != "dialer" || got.at < time.Duration(n)*12*time.Second-100*time.Millisecond {
				t.Fatal("unexpected refresh")
			}
		case <-end:
			if n != 5 {
				t.Fatal("expected five exchanges", n)
			}
			return
		}
	}
}

// A failed outbound exchange must not move the silence origin past an
// accepted reverse Status received while the outbound stream was blocked.
func TestSilenceAfterReverseConfirmation(t *testing.T) {
	t.Parallel()
	a, b := newTransportPeer(t), newTransportPeer(t)
	c := connectStatus(t, a, b)
	st := a.track(c)
	started := make(chan struct{})
	release := make(chan struct{})
	next := make(chan time.Time, 1)
	b.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error {
		select {
		case <-started:
			next <- time.Now()
			return b.acceptStatus(ctx, s)
		default:
			close(started)
			select {
			case <-release:
				return errors.New("failed after reverse confirmation")
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
	confirmed := make(chan time.Time, 1)
	a.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error {
		err := a.acceptStatus(ctx, s)
		if err == nil {
			a.lock.RLock()
			at := st.confirmed
			a.lock.RUnlock()
			confirmed <- at
		}
		return err
	})
	a.RequestRefresh(b.ID(), a.ProgressPaths(b.ID())[0])
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no outbound refresh")
	}
	b.RequestRefresh(a.ID(), b.ProgressPaths(a.ID())[0])
	var at time.Time
	select {
	case at = <-confirmed:
	case <-time.After(time.Second):
		t.Fatal("no reverse confirmation")
	}
	// Keep the first stream pending across one second of the silence interval.
	time.Sleep(time.Second)
	close(release)
	select {
	case got := <-next:
		elapsed := got.Sub(at)
		t.Log("next Dialer refresh after reverse Status", elapsed)
		if elapsed < 12*time.Second || elapsed >= 13*time.Second {
			t.Fatal("silence measured from failed exchange", elapsed)
		}
	case <-time.After(13 * time.Second):
		t.Fatal("missing Dialer refresh")
	}
}
