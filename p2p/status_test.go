package p2p

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"golang.org/x/sync/errgroup"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
)

func (h *Host) isReady(c network.Conn) bool {
	h.lock.RLock()
	defer h.lock.RUnlock()
	st := h.connections[c.ID()]
	return st != nil && st.admitted && !c.IsClosed()
}

func TestConnectionStatus(t *testing.T) {
	auth := consensus.RouteAuthority{Instance: common.Hash{1}, ConsensusGenesis: common.Hash{2}, ExecutionGenesis: common.Hash{3}}
	server, client := newNetworkPeer(t, auth), newNetworkPeer(t, auth)
	addr := peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}
	metrics, err := telemetry.New(t.Context(), telemetry.Config{}, "sequencer", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(metrics.Close)
	client.SetTelemetry(metrics)
	var handshakes, requests atomic.Int32
	server.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error {
		handshakes.Add(1)
		return server.acceptStatus(ctx, s)
	})
	server.Handle(History, func(_ peer.ID, raw []byte) ([]byte, error) {
		requests.Add(1)
		return raw, nil
	})
	client.Handle(History, func(_ peer.ID, raw []byte) ([]byte, error) { return raw, nil })
	const parallel = 4
	for round := 1; round <= 2; round++ {
		if err := client.Connect(t.Context(), addr); err != nil {
			t.Fatal(err)
		}
		var group errgroup.Group
		for i := range parallel {
			group.Go(func() error {
				body := []byte{byte(i)}
				got, err := client.Call(t.Context(), server.ID(), History, body)
				if err != nil {
					return err
				}
				if !bytes.Equal(got, body) {
					return fmt.Errorf("got %x, want %x", got, body)
				}
				return nil
			})
		}
		if err := group.Wait(); err != nil {
			t.Fatal(err)
		}
		// Four echoed one-byte requests and one Status payload in each direction.
		for _, direction := range []string{"inbound", "outbound"} {
			if got := testutil.ToFloat64(metrics.Payload.WithLabelValues(direction)); got != float64(round*(248+parallel)) {
				t.Fatalf("%s payload bytes after round %d: %v", direction, round, got)
			}
		}
		families, err := metrics.Registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		var observed uint64
		for _, family := range families {
			if family.GetName() != "metis_p2p_request_duration_seconds" {
				continue
			}
			for _, sample := range family.Metric {
				if sample.Label[0].GetValue() == "outbound" && sample.Label[1].GetValue() == "status" && sample.Label[2].GetValue() == "ok" {
					observed = sample.GetHistogram().GetSampleCount()
				}
			}
		}
		if observed != uint64(round) {
			t.Fatalf("outbound Status samples %d, want %d", observed, round)
		}
		if _, err := server.Call(t.Context(), client.ID(), History, nil); err != nil {
			t.Fatal(err)
		}
		if int(handshakes.Load()) != round || int(requests.Load()) != round*parallel {
			t.Fatalf("round %d: handshakes %d, requests %d", round, handshakes.Load(), requests.Load())
		}
		if err := client.Network().ClosePeer(server.ID()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStatusIdentity(t *testing.T) {
	auth := consensus.RouteAuthority{Instance: common.Hash{1}, ConsensusGenesis: common.Hash{2}, ExecutionGenesis: common.Hash{3}}
	server := newNetworkPeer(t, auth)
	var calls atomic.Int32
	server.Handle(History, func(_ peer.ID, _ []byte) ([]byte, error) { calls.Add(1); return nil, nil })
	want := fmt.Sprintf("/metis/%x/", auth.Instance[:])
	if string(status.ID()) != "/metis/status/1.0.0" || string(server.publicPrefix()) != fmt.Sprintf("%s%x/%x/public", want, auth.ConsensusGenesis[:], auth.ExecutionGenesis[:]) {
		t.Fatal("unexpected network namespace", status.ID(), server.publicPrefix())
	}
	for _, tc := range []struct {
		name   string
		change func(*consensus.RouteAuthority)
	}{
		{"instance", func(a *consensus.RouteAuthority) { a.Instance[0] ^= 1 }},
		{"CL genesis", func(a *consensus.RouteAuthority) { a.ConsensusGenesis[0] ^= 1 }},
		{"EL genesis", func(a *consensus.RouteAuthority) { a.ExecutionGenesis[0] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := auth
			tc.change(&other)
			client := newNetworkPeer(t, other)
			if client.publicPrefix() == server.publicPrefix() {
				t.Fatal("shared public namespace")
			}
			if err := client.Connect(t.Context(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
				t.Fatal(err)
			}
			_, _, err := client.RemoteProgress(t.Context(), server.ID())
			if err == nil || calls.Load() != 0 || server.BackgroundUsage().PeakStreams != 0 {
				t.Fatal("foreign network admitted")
			}
		})
	}
}

type truncatedStatus struct {
	network.Stream
	remaining int
}

func (s *truncatedStatus) Write(b []byte) (int, error) {
	n := min(len(b), s.remaining)
	if n > 0 {
		written, err := s.Stream.Write(b[:n])
		if err != nil {
			return written, err
		}
		s.remaining -= written
	}
	return len(b), nil
}

type firstWriteStream struct {
	network.Stream
	first []byte
}

func (s *firstWriteStream) Write(b []byte) (int, error) {
	if s.first == nil {
		s.first = bytes.Clone(b)
	}
	return s.Stream.Write(b)
}

func TestKnownProtocolNegotiation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	a, b := newTransportPeer(t), newTransportPeer(t)
	for _, m := range []method{Chunk, Open, deliveryStream} {
		// Exercise multistream independently of the core-only Circuit gate.
		b.SetStreamHandler(m.ID(), func(s network.Stream) {
			defer func() { _ = s.Close() }()
			body, err := readFrame(bufio.NewReader(s), requestFrame, m.requestLimit, false)
			if err == nil {
				_ = writeFrame(s, responseFrame, body, m.responseLimit, false)
			}
		})
	}
	if err := a.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
	c := a.Network().ConnsToPeer(b.ID())[0]
	if err := a.waitReady(ctx, c); err != nil {
		t.Fatal(err)
	}
	for _, m := range []method{status, Chunk, Open, deliveryStream} {
		t.Run(m.name, func(t *testing.T) {
			id := m.ID()
			if err := a.Peerstore().AddProtocols(b.ID(), id); err != nil {
				t.Fatal(err)
			}
			raw, err := c.NewStream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = raw.Reset() }()
			trace := &firstWriteStream{Stream: raw}
			stream, err := a.negotiate(ctx, trace, m)
			if err != nil {
				t.Fatal(err)
			}
			explicit := m == deliveryStream
			if (len(trace.first) != 0) != explicit {
				t.Fatalf("negotiation before first write, want %t", explicit)
			}
			local := a.localStatus()
			body, err := protocol.MarshalSSZ(&local)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeFrame(stream, requestFrame, body, m.requestLimit, false); err != nil {
				t.Fatal(err)
			}
			if !explicit {
				// writeFrame sends the header and payload separately.
				var frame bytes.Buffer
				if err := writeFrame(&frame, requestFrame, body, m.requestLimit, false); err != nil {
					t.Fatal(err)
				}
				header := frame.Bytes()[:frame.Len()-len(body)]
				if !bytes.Contains(trace.first, []byte(id)) || !bytes.HasSuffix(trace.first, header) {
					t.Fatal("negotiation did not include request header")
				}
			}
			r := bufio.NewReader(stream)
			reply, err := readFrame(r, responseFrame, statusBytes, false)
			if err != nil || !bytes.Equal(reply, body) {
				t.Fatalf("response: %x %v", reply, err)
			}
			if m == status {
				if _, err := readFrame(r, terminalFrame, 0, false); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func connectStatus(t *testing.T, a, b *Host) network.Conn {
	t.Helper()
	if err := a.Connect(t.Context(), peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
	conns := a.Network().ConnsToPeer(b.ID())
	if len(conns) != 1 {
		t.Fatal("missing connection")
	}
	if err := a.waitReady(t.Context(), conns[0]); err != nil {
		t.Fatal(err)
	}
	return conns[0]
}

func waitProgress(t *testing.T, a, b *Host, want protocol.Head, limit time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	for {
		got, _, err := a.RemoteProgress(ctx, b.ID())
		if err == nil && got == want {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("got %+v err=%v want %+v", got, err, want)
		case <-a.Progress():
		}
	}
}

func TestStatusLostReverseCall(t *testing.T) {
	for _, mode := range []string{"response", "terminal", "wrong identity", "short", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			a, b := newTransportPeer(t), newTransportPeer(t)
			started := make(chan *connectionState, 1)
			b.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error {
				st := b.track(s.Conn())
				started <- st
				switch mode {
				case "timeout":
					<-st.ctx.Done()
					return ctx.Err()
				case "wrong identity", "short":
					body, err := readFrame(bufio.NewReader(s), requestFrame, statusBytes, false)
					if err != nil {
						return err
					}
					if mode == "short" {
						body = body[:247]
					} else {
						body[95] ^= 1
					}
					if err = writeFrame(s, responseFrame, body, statusBytes, false); err != nil {
						return err
					}
					return writeFrame(s, terminalFrame, nil, 0, false)
				}
				n := 0
				if mode == "terminal" {
					var frame bytes.Buffer
					if err := writeFrame(&frame, responseFrame, make([]byte, 248), statusBytes, false); err != nil {
						return err
					}
					n = frame.Len()
				}
				return b.acceptStatus(ctx, &truncatedStatus{s, n})
			})
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			_ = a.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()})
			select {
			case st := <-started:
				select {
				case <-ctx.Done():
					t.Fatal("failed connection survived")
				case <-st.ctx.Done():
				}
			case <-ctx.Done():
				t.Fatal("no handshake")
			}
			if _, _, err := a.RemoteProgress(ctx, b.ID()); err == nil {
				t.Fatal("bad connection admitted")
			}
		})
	}
}

func TestStatusCallerCancellation(t *testing.T) {
	a, b := newTransportPeer(t), newTransportPeer(t)
	before := make(chan struct{})
	resume := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	b.handleStream(ctx, status, nil, func(ctx context.Context, s network.Stream) error {
		close(before)
		select {
		case <-resume:
			return b.acceptStatus(ctx, s)
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	var calls atomic.Int32
	a.Handle(History, func(peer.ID, []byte) ([]byte, error) { calls.Add(1); return nil, nil })
	if err := a.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-before:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	c := a.Network().ConnsToPeer(b.ID())[0]
	deadline, expire := context.WithTimeout(ctx, 10*time.Millisecond)
	defer expire()
	if err := a.waitReady(deadline, c); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	short, stop := context.WithCancel(ctx)
	stop()
	if err := a.waitReady(short, c); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// A separately negotiated reverse stream can overtake the Status terminal.
	s, err := b.NewStream(ctx, a.ID(), History.ID())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err = writeFrame(s, requestFrame, nil, controlLimit, false); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 || a.BackgroundUsage().PeakStreams != 0 {
		t.Fatal("early admission")
	}
	close(resume)
	if err = a.waitReady(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err = s.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err = readFrame(bufio.NewReader(s), responseFrame, controlLimit, false); err != nil || calls.Load() != 1 {
		t.Fatalf("reverse call %v", err)
	}
}

func TestHeadUpdateFanout(t *testing.T) {
	a, b, c := newTransportPeer(t), newTransportPeer(t), newTransportPeer(t)
	var received atomic.Int32
	b.handleStream(t.Context(), headUpdate, nil, func(ctx context.Context, s network.Stream) error {
		received.Add(1)
		return b.receiveUpdate(ctx, s)
	})
	connectStatus(t, a, b)
	connectStatus(t, c, a)
	h := protocol.Head{H: 1, E: 1, Time: 99, ConsensusRoot: common.Hash{1}, ExecutionHash: common.Hash{2}, ExecutionRoot: common.Hash{3}}
	a.Update(consensus.RouteAuthority{Head: h})
	waitProgress(t, b, a, h, time.Second)
	waitProgress(t, c, a, h, time.Second)
	for i := uint64(2); i <= 100; i++ {
		h.H = i
		a.Update(consensus.RouteAuthority{Head: h})
	}
	waitProgress(t, b, a, h, time.Second)
	waitProgress(t, c, a, h, time.Second)
	if n := received.Load(); n != 2 {
		t.Fatalf("got %d updates", n)
	}
	if b.localStatus().Head.H != 0 {
		t.Fatal("remote state installed")
	}
}

func TestStatusSilentRefresh(t *testing.T) {
	t.Parallel()
	a, b := newTransportPeer(t), newTransportPeer(t)
	dropped := make(chan struct{}, 1)
	b.handleStream(t.Context(), headUpdate, nil, func(context.Context, network.Stream) error { signal(dropped); return errors.New("lost update") })
	connectStatus(t, a, b)
	h := protocol.Head{H: 100}
	start := time.Now()
	a.Update(consensus.RouteAuthority{Head: h})
	select {
	case <-dropped:
	case <-time.After(time.Second):
		t.Fatal("update missing")
	}
	waitProgress(t, b, a, h, statusRefreshInterval+statusRefreshTimeout)
	if elapsed := time.Since(start); elapsed < statusRefreshInterval-time.Second {
		t.Fatalf("premature refresh %v", elapsed)
	}
}

func TestStatusConcurrentRefresh(t *testing.T) {
	a, b := newTransportPeer(t), newTransportPeer(t)
	c := connectStatus(t, a, b)
	st := a.track(c)
	started := make(chan struct{})
	resume := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	b.handleStream(ctx, status, nil, func(ctx context.Context, s network.Stream) error {
		raw, err := readFrame(bufio.NewReader(s), requestFrame, statusBytes, false)
		if err != nil {
			return err
		}
		close(started)
		select {
		case <-resume:
		case <-ctx.Done():
			return ctx.Err()
		}
		if err = writeFrame(s, responseFrame, raw, statusBytes, false); err != nil {
			return err
		}
		return writeFrame(s, terminalFrame, nil, 0, false)
	})
	a.RequestRefresh(b.ID(), a.ProgressPaths(b.ID())[0])
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	h := protocol.Head{H: 2}
	b.Update(consensus.RouteAuthority{Head: h})
	waitProgress(t, a, b, h, time.Second)
	close(resume)
	// Apply the stale response with its original generation deterministically too.
	a.observe(st, protocol.Head{}, statusReply, 1)
	if got, _, err := a.RemoteProgress(ctx, b.ID()); err != nil || got != h {
		t.Fatalf("late status overwrote H2: %v %v", got, err)
	}
}
