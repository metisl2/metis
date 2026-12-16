package p2p

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/network"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
)

func TestAuctionConnectionDrain(t *testing.T) {
	t.Run("E1", func(t *testing.T) {
		a, b := newTransportPeer(t), newTransportPeer(t)
		c := connectStatus(t, a, b)
		st := a.track(c)
		a.lock.RLock()
		initial := st.confirmations
		gen := st.generation
		a.lock.RUnlock()
		b.handleStream(t.Context(), HeadersByRange, nil, func(context.Context, network.Stream) error { return ErrMissingHistory })
		if _, err := a.Call(t.Context(), b.ID(), HeadersByRange, []byte{1}); err == nil {
			t.Fatal("unavailable history succeeded")
		}
		if paths := a.ProgressPaths(b.ID()); len(paths) != 1 || paths[0].Connection != c.ID() {
			t.Fatal("history failure discarded path")
		}
		if !a.refreshFailed(st, initial) {
			t.Fatal("first failure")
		}
		a.observe(st, protocol.Head{H: 1}, announcement, 0)
		a.lock.RLock()
		failures, stale := st.failures, st.stale
		a.lock.RUnlock()
		if failures != 1 || stale {
			t.Fatal("HeadUpdate cleared failure count or left progress stale")
		}
		a.observe(st, protocol.Head{H: 1}, statusRequest, gen)
		if a.refreshFailed(st, initial) {
			t.Fatal("late failure overwrote confirmation")
		}
		if !a.refreshFailed(st, initial+1) || a.drainConnection(st) {
			t.Fatal("failure was not reset")
		}
	})
	t.Run("E2", func(t *testing.T) {
		a, b := newTransportPeer(t), newTransportPeer(t)
		c := connectStatus(t, a, b)
		st := a.track(c)
		now := time.Now()
		round := common.Hash{1}
		first, e := a.bindAuction(t.Context(), c, Open, round, now.Add(3*time.Second))
		if e != nil {
			t.Fatal(e)
		}
		second, e := a.bindAuction(t.Context(), c, BidUpdate, round, now.Add(4*time.Second))
		if e != nil {
			t.Fatal(e)
		}
		b.handleStream(t.Context(), status, nil, func(context.Context, network.Stream) error { return errors.New("unavailable") })
		a.RequestRefresh(b.ID(), a.ProgressPaths(b.ID())[0])
		limit := time.After(2500 * time.Millisecond)
		for {
			a.lock.RLock()
			draining := st.drained != nil
			a.lock.RUnlock()
			if draining {
				break
			}
			select {
			case <-limit:
				t.Fatal("connection never drained")
			case <-a.Progress():
			}
		}
		if len(a.ProgressPaths(b.ID())) != 0 {
			t.Fatal("closing progress eligible")
		}
		if _, err := a.bindAuction(t.Context(), c, Open, common.Hash{2}, now.Add(time.Minute)); err == nil {
			t.Fatal("new round retained")
		}
		ctx, _ := inboundDuty(t.Context(), c, l1Witness, now.Add(time.Minute))
		if !a.allowedReverse(ctx, round) || a.allowedReverse(ctx, common.Hash{2}) {
			t.Fatal("reverse round scoping")
		}
		first()
		if a.allowedReverse(ctx, round) {
			t.Fatal("update duty authorized a new Witness")
		}
		a.observe(st, protocol.Head{H: 3}, announcement, 0)
		if c.IsClosed() {
			t.Fatal("second use lost")
		}
		second()
		select {
		case <-st.ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("retained idle path")
		}
		t.Log("last release closed connection after", time.Since(now))
	})
	t.Run("E3", func(t *testing.T) {
		for _, reason := range []string{"peer", "shutdown", "identity", "revoked"} {
			t.Run(reason, func(t *testing.T) {
				a, b := newTransportPeer(t), newTransportPeer(t)
				c := connectStatus(t, a, b)
				st := a.track(c)
				release, err := a.bindAuction(t.Context(), c, Open, common.Hash{}, time.Now().Add(time.Minute))
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				a.lock.RLock()
				epoch := st.confirmations
				a.lock.RUnlock()
				a.refreshFailed(st, epoch)
				a.refreshFailed(st, epoch)
				switch reason {
				case "revoked":
					a.lock.Lock()
					a.routes[b.ID()] = protocol.SignedRoute{}
					a.lock.Unlock()
					a.Update(consensus.RouteAuthority{})
				case "peer":
					_ = b.Network().ClosePeer(a.ID())
				case "shutdown":
					_ = a.Close()
				case "identity":
					b.lock.Lock()
					b.consensusGenesis[0] ^= 1
					b.lock.Unlock()
					b.RequestRefresh(a.ID(), b.ProgressPaths(a.ID())[0])
				}
				select {
				case <-st.ctx.Done():
				case <-time.After(time.Second):
					t.Fatal("priority close delayed")
				}
			})
		}
	})
	t.Run("E4", func(t *testing.T) {
		for _, m := range []method{Open, BidUpdate, l1Witness, deliveryStream, Recover} {
			t.Run(m.name, func(t *testing.T) {
				a, b := newTransportPeer(t), newTransportPeer(t)
				c := connectStatus(t, a, b)
				st := a.track(c)
				until := time.Now().Add(150 * time.Millisecond)
				release, err := a.bindAuction(t.Context(), c, m, common.Hash{1}, until)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				a.lock.RLock()
				epoch := st.confirmations
				a.lock.RUnlock()
				b.handleStream(t.Context(), status, nil, func(context.Context, network.Stream) error { return errors.New("unavailable") })
				a.refreshFailed(st, epoch)
				signal(st.refresh)
				select {
				case <-st.ctx.Done():
				case <-time.After(time.Second):
					t.Fatal("deadline lost")
				}
				if time.Now().Before(until) {
					t.Fatal("early close")
				}
				a.lock.RLock()
				left := len(st.uses)
				a.lock.RUnlock()
				if left != 0 {
					t.Fatal("unreleased uses", left)
				}
			})
		}
	})
}
