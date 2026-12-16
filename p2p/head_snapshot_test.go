package p2p

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
)

func TestHeadSnapshotBroadcast(t *testing.T) {
	t.Run("G1", func(t *testing.T) {
		a := newTransportPeer(t)
		n, err := telemetry.New(t.Context(), telemetry.Config{}, "gateway", io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { n.Close() })
		a.SetTelemetry(n)
		var peers []*Host
		var sends atomic.Int32
		for range 8 {
			b := newTransportPeer(t)
			b.handleStream(t.Context(), headUpdate, nil, func(ctx context.Context, s network.Stream) error {
				sends.Add(1)
				return b.receiveUpdate(ctx, s)
			})
			connectStatus(t, a, b)
			peers = append(peers, b)
		}
		bytes := func() float64 { return testutil.ToFloat64(n.Payload.WithLabelValues("outbound")) }
		before := bytes()
		head := protocol.Head{H: 1, E: 1, Time: 33}
		head.ExecutionRoot[0] = 27
		start := time.Now()
		a.Update(consensus.RouteAuthority{Head: head})
		for _, b := range peers {
			waitProgress(t, b, a, head, time.Second)
		}
		elapsed := time.Since(start)
		installed := a.snapshot
		a.Update(consensus.RouteAuthority{Head: head})
		if installed != a.snapshot {
			t.Fatal("unchanged Head installed twice")
		}
		got := bytes() - before
		count := testutil.ToFloat64(n.HeadEncodings.WithLabelValues())
		if count != 1 || sends.Load() != 8 || got != 1216 {
			t.Fatalf("encodings %.0f deliveries %d bytes %.0f", count, sends.Load(), got)
		}
		t.Logf("1 encoding, 8 deliveries, %.0f bytes in %v", got, elapsed)
	})
	t.Run("G2", TestHeadUpdateFanout)
	t.Run("G2_slow", TestSlowProgressPeer)
	t.Run("G3", func(t *testing.T) {
		a, b := newTransportPeer(t), newTransportPeer(t)
		sampled, release := make(chan struct{}), make(chan struct{})
		resume := sync.OnceFunc(func() { close(release) })
		defer resume()
		var writes atomic.Int32
		b.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error {
			return b.acceptStatus(ctx, &blockedReply{Stream: s, sampled: sampled, release: release})
		})
		b.handleStream(t.Context(), headUpdate, nil, func(ctx context.Context, s network.Stream) error {
			writes.Add(1)
			return b.receiveUpdate(ctx, s)
		})
		if err := a.Connect(t.Context(), peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-sampled:
		case <-time.After(time.Second):
			t.Fatal("no Status sample")
		}
		x, y := protocol.Head{H: 1}, protocol.Head{H: 2}
		a.Update(consensus.RouteAuthority{Head: x})
		b.Update(consensus.RouteAuthority{Head: y})
		resume()
		waitProgress(t, b, a, x, time.Second)
		waitProgress(t, a, b, y, time.Second)
		if writes.Load() != 1 {
			t.Fatal("duplicate catch-up")
		}
	})
}

type blockedReply struct {
	network.Stream
	sampled, release chan struct{}
}

func (s *blockedReply) Write(p []byte) (int, error) {
	if s.sampled != nil {
		close(s.sampled)
		s.sampled = nil
		<-s.release
	}
	return s.Stream.Write(p)
}
