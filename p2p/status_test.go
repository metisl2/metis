package p2p

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

func requireStreamReset(t *testing.T, client, server *Host, m method, body []byte) {
	t.Helper()
	stream, err := client.NewStream(t.Context(), server.ID(), server.IDFor(m))
	if err != nil {
		// Unverified History streams are rejected before reading a frame.
		// QUIC can deliver that reset before NewStream finishes negotiation.
		if reset, ok := errors.AsType[*network.StreamError](err); m == History && ok && reset.Remote {
			return
		}
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if err = stream.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	err = writeFrame(stream, requestFrame, body, controlLimit, false)
	if err == nil {
		_, err = readFrame(bufio.NewReader(stream), responseFrame, controlLimit, false)
	}
	if !errors.Is(err, network.ErrReset) {
		t.Fatalf("%s: expected reset, got %v", m.name, err)
	}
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
		// A raw request cannot inherit admission from the peer's previous connection.
		requireStreamReset(t, client, server, History, nil)
		if int(requests.Load()) != (round-1)*parallel {
			t.Fatal("unverified connection reached the handler")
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
			if got := testutil.ToFloat64(metrics.Payload.WithLabelValues(direction)); got != float64(round*(96+parallel)) {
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
		// The first exchange validates both directions.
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

func TestHeadQueryAfterStatus(t *testing.T) {
	server, client := newTransportPeer(t), newTransportPeer(t)
	if err := client.Connect(t.Context(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
		t.Fatal(err)
	}
	var queries atomic.Uint64
	server.ServeHead(func() protocol.Head { return protocol.Head{H: queries.Add(1)} })
	if _, err := client.Call(t.Context(), server.ID(), headQuery, []byte{1}); err == nil {
		t.Fatal("nonempty Head request accepted")
	}
	requireStreamReset(t, client, server, headQuery, []byte{1})
	other := headQuery
	other.version = "2.0.0"
	if _, err := client.Call(t.Context(), server.ID(), other, nil); err == nil || !strings.Contains(err.Error(), "protocols not supported") {
		t.Fatalf("unknown Head version: %v", err)
	}
	for _, want := range []uint64{1, 2} {
		got, err := client.PeerHead(t.Context(), server.ID())
		if err != nil || got.H != want {
			t.Fatalf("got height %d, want %d: %v", got.H, want, err)
		}
	}
}

func TestStatusIdentity(t *testing.T) {
	auth := consensus.RouteAuthority{Instance: common.Hash{1}, ConsensusGenesis: common.Hash{2}, ExecutionGenesis: common.Hash{3}}
	server := newNetworkPeer(t, auth)
	var calls atomic.Int32
	server.Handle(History, func(_ peer.ID, _ []byte) ([]byte, error) { calls.Add(1); return nil, nil })
	want := fmt.Sprintf("/metis/%x/", auth.Instance[:])
	if string(server.IDFor(status)) != want+"status/1.0.0" || string(server.publicPrefix()) != want+"public" {
		t.Fatal("unexpected network namespace", server.IDFor(status), server.publicPrefix())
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
			same := other.Instance == auth.Instance
			if (client.IDFor(History) == server.IDFor(History)) != same || (client.publicPrefix() == server.publicPrefix()) != same {
				t.Fatal("namespace must depend only on NetworkInstanceID")
			}
			if err := client.Connect(t.Context(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
				t.Fatal(err)
			}
			_, err := client.Call(t.Context(), server.ID(), History, nil)
			if err == nil || !strings.Contains(err.Error(), "status handshake:") || calls.Load() != 0 || server.BackgroundUsage().PeakStreams != 0 {
				t.Fatalf("cross-network request: %v", err)
			}
			if same && !errors.Is(err, network.ErrReset) {
				t.Fatalf("expected handshake reset: %v", err)
			}
			if !same && !strings.Contains(err.Error(), "protocols not supported") {
				t.Fatalf("expected protocol rejection: %v", err)
			}
		})
	}
}

func TestWrongStatusResponse(t *testing.T) {
	auth := consensus.RouteAuthority{Instance: common.Hash{1}, ConsensusGenesis: common.Hash{2}, ExecutionGenesis: common.Hash{3}}
	server, client := newNetworkPeer(t, auth), newNetworkPeer(t, auth)
	if err := client.Connect(t.Context(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
		t.Fatal(err)
	}
	server.handleStream(t.Context(), status, nil, func(_ context.Context, s network.Stream) error {
		raw, err := readFrame(bufio.NewReader(s), requestFrame, 96, false)
		if err != nil {
			return err
		}
		want := make([]byte, 96)
		want[0], want[32], want[64] = 1, 2, 3
		if !bytes.Equal(raw, want) {
			return errors.New("wrong Status field order")
		}
		raw[95] ^= 1
		if err = writeFrame(s, responseFrame, raw, 96, false); err != nil {
			return err
		}
		return writeFrame(s, terminalFrame, nil, 0, false)
	})
	for range 2 {
		if _, err := client.Call(t.Context(), server.ID(), SubmitTransaction, nil); err == nil || err.Error() != "status handshake: network identity mismatch" {
			t.Fatalf("foreign response: %v", err)
		}
	}
}

func TestInvalidStatusRequest(t *testing.T) {
	server, client := newTransportPeer(t), newTransportPeer(t)
	if err := client.Connect(t.Context(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
		t.Fatal(err)
	}
	server.Handle(History, func(peer.ID, []byte) ([]byte, error) { return nil, nil })
	// Negotiate the local namespace but send a different instance in the body.
	wrong := make([]byte, 96)
	wrong[0] = 1
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"foreign instance", wrong}, {"short", make([]byte, 95)}, {"long", make([]byte, 97)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireStreamReset(t, client, server, status, tc.body)
			requireStreamReset(t, client, server, History, nil)
		})
	}
}

// Hold the first Status stream open until every concurrent caller is waiting.
type stalledStatusConn struct {
	network.Conn
	release  chan struct{}
	attempts atomic.Int32
}

func (*stalledStatusConn) ID() string     { return "test-connection" }
func (*stalledStatusConn) IsClosed() bool { return false }
func (c *stalledStatusConn) NewStream(ctx context.Context) (network.Stream, error) {
	c.attempts.Add(1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.release:
		return nil, network.ErrReset
	}
}

func TestConcurrentStatusFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := new(Host)
		h.identities.pending = make(map[string]*statusAttempt)
		c := &stalledStatusConn{release: make(chan struct{})}
		results := make(chan error, 4)
		for range cap(results) {
			go func() { results <- h.ensureStatus(t.Context(), c) }()
		}
		synctest.Wait()
		close(c.release)
		for range cap(results) {
			if err := <-results; !errors.Is(err, network.ErrReset) {
				t.Fatal(err)
			}
		}
		if n := c.attempts.Load(); n != 1 {
			t.Fatalf("concurrent callers opened %d Status streams, want 1", n)
		}
		if err := h.ensureStatus(t.Context(), c); !errors.Is(err, network.ErrReset) || c.attempts.Load() != 2 {
			t.Fatalf("fresh call did not retry: %v", err)
		}
	})
}

func TestStatusCallerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := new(Host)
		h.identities.pending = make(map[string]*statusAttempt)
		c := &stalledStatusConn{release: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { first <- h.ensureStatus(ctx, c) }()
		synctest.Wait()
		go func() { second <- h.ensureStatus(t.Context(), c) }()
		synctest.Wait()
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		synctest.Wait()
		close(c.release)
		if err := <-second; !errors.Is(err, network.ErrReset) || c.attempts.Load() != 2 {
			t.Fatalf("waiter lost its own attempt: %v", err)
		}
	})
}
