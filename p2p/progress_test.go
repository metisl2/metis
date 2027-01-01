package p2p

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	multistream "github.com/multiformats/go-multistream"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestStatusWire(t *testing.T) {
	v, err := jsonfile.Read[struct{ Status, HeadUpdate hexutil.Bytes }]("../spec/testvectors/p2p-status.json")
	if err != nil {
		t.Fatal(err)
	}
	hash := func(tag byte) common.Hash { return common.BytesToHash(bytes.Repeat([]byte{tag}, 32)) }
	head := protocol.Head{H: 0x0102030405060708, E: 0x090a, Time: 0x0b0c0d0e, BlockID: hash(4), ConsensusRoot: hash(5), ExecutionHash: hash(6), ExecutionRoot: hash(7)}
	want := Status{hash(1), hash(2), hash(3), head}
	host := &Host{instance: hash(1), consensusGenesis: hash(2), executionGenesis: hash(3)}
	if got, err := host.decodeStatus(v.Status); err != nil || got != want || len(v.Status) != 248 {
		t.Fatal(got, err)
	}
	var got protocol.Head
	if err := Decode(v.HeadUpdate, &got); err != nil || got != head || len(v.HeadUpdate) != 152 {
		t.Fatal(got, err)
	}
	for _, raw := range [][]byte{v.Status[:96], v.Status[:247], append(slices.Clone(v.Status), 0)} {
		if _, err := host.decodeStatus(raw); err == nil {
			t.Fatal("accepted malformed status")
		}
	}
	for _, i := range []int{31, 63, 95} {
		raw := slices.Clone(v.Status)
		raw[i] ^= 1
		if _, err := host.decodeStatus(raw); !errors.Is(err, errIdentity) {
			t.Fatalf("offset %d: %v", i, err)
		}
	}
}

func TestProgressProtocols(t *testing.T) {
	a, b := newTransportPeer(t), newTransportPeer(t)
	connectStatus(t, a, b)
	if status.ID() != "/metis/status/1.0.0" || headUpdate.ID() != "/metis/head-update/1.0.0" {
		t.Fatal("method ID")
	}
	for _, id := range []libprotocol.ID{"/metis/history/head/1.0.0", "/metis/status/2.0.0", "/metis/head-update/2.0.0", "/metis/" + libprotocol.ID(common.Hash{}.Hex()[2:]) + "/status/1.0.0"} {
		if _, err := a.NewStream(t.Context(), b.ID(), id); !errors.Is(err, multistream.ErrNotSupported[libprotocol.ID]{}) {
			t.Fatalf("%s: %v", id, err)
		}
	}
}

// Block a sender until its write budget expires, independently of QUIC buffering.
type stalledUpdate struct {
	network.Conn
	entered chan struct{}
	expired chan struct{}
}

func (c stalledUpdate) NewStream(ctx context.Context) (network.Stream, error) {
	signal(c.entered)
	<-ctx.Done()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		signal(c.expired)
	}
	return nil, ctx.Err()
}

func TestSlowProgressPeer(t *testing.T) {
	a, b := newTransportPeer(t), newTransportPeer(t)
	c := connectStatus(t, a, b)
	slow := stalledUpdate{c, make(chan struct{}, 1), make(chan struct{}, 1)}
	st := a.track(c)
	done := make(chan struct{})
	snapshot := a.snapshot
	go func() { defer close(done); a.sendUpdate(st.ctx, slow, snapshot) }()
	<-slow.entered
	head := protocol.Head{H: 42}
	a.Update(consensus.RouteAuthority{Head: head})
	waitProgress(t, b, a, head, time.Second)
	// Range transport must also remain independent of the blocked writer.
	page := HeaderPage{First: head.H, Head: head, Headers: []protocol.SignedHeader{{Header: protocol.ResultHeader{Height: head.H}}}}
	server := HeaderExchange{Range: func(q HeaderRangeRequest) ([]byte, error) {
		if q.Start != head.H || q.Limit != 1 {
			return nil, ErrMissingHistory
		}
		return protocol.MarshalSSZ(&page)
	}}
	a.Handle(HeadersByRange, server.ServeRange)
	query, err := protocol.MarshalSSZ(&HeaderRangeRequest{Start: head.H, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := b.Call(t.Context(), a.ID(), HeadersByRange, query)
	var received HeaderPage
	if err != nil || Decode(raw, &received) != nil || len(received.Headers) != 1 || received.Headers[0].Header.Height != head.H {
		t.Fatal("header unavailable", err)
	}
	select {
	case <-done:
		t.Fatal("header waited for blocked notification")
	default:
	}
	<-done
	select {
	case <-slow.expired:
	default:
		t.Fatal("send budget not enforced")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-st.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("connection worker not stopped")
	}
	a.lock.RLock()
	defer a.lock.RUnlock()
	if a.connections[c.ID()] != nil {
		t.Fatal("retained closed connection")
	}
}

func TestProgressMeasurements(t *testing.T) {
	const count = 8
	a := newTransportPeer(t)
	var handshakes, updates atomic.Int32
	var elapsed []time.Duration
	clients := make([]*Host, count)
	a.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error { handshakes.Add(1); return a.acceptStatus(ctx, s) })
	for i := range clients {
		b := newTransportPeer(t)
		clients[i] = b
		b.handleStream(t.Context(), headUpdate, nil, func(ctx context.Context, s network.Stream) error { updates.Add(1); return b.receiveUpdate(ctx, s) })
		start := time.Now()
		connectStatus(t, b, a)
		elapsed = append(elapsed, time.Since(start))
	}
	start := time.Now()
	head := protocol.Head{H: 100}
	a.Update(consensus.RouteAuthority{Head: head})
	for _, b := range clients {
		waitProgress(t, b, a, head, time.Second)
	}
	broadcast := time.Since(start)
	for _, b := range clients {
		for range 10 {
			if _, _, err := b.RemoteProgress(t.Context(), a.ID()); err != nil {
				t.Fatal(err)
			}
		}
	}
	slices.Sort(elapsed)
	if handshakes.Load() != count || updates.Load() != count {
		t.Fatalf("exchanges=%d updates=%d", handshakes.Load(), updates.Load())
	}
	t.Logf("QUIC dial through Ready n=%d median=%s max=%s, all updates received in %s (%d payload bytes)", count, elapsed[count/2-1], elapsed[count-1], broadcast, count*headBytes)
}

func TestStatusRefreshFailures(t *testing.T) {
	a, b := newTransportPeer(t), newTransportPeer(t)
	c := connectStatus(t, a, b)
	st := a.track(c)
	arrivals := make(chan time.Time, 3)
	b.handleStream(t.Context(), status, nil, func(context.Context, network.Stream) error { arrivals <- time.Now(); return errors.New("unavailable") })
	sample := a.ProgressPaths(b.ID())[0]
	for range 10 {
		a.RequestRefresh(b.ID(), sample)
	}
	select {
	case <-st.ctx.Done():
	case <-time.After(4 * time.Second):
		t.Fatal("repeated refresh failure retained connection")
	}
	if len(arrivals) != 2 {
		t.Fatalf("refreshes %d", len(arrivals))
	}
	first, second := <-arrivals, <-arrivals
	if second.Sub(first) < 950*time.Millisecond {
		t.Fatal("refresh storm")
	}
}

func TestSimultaneousBidirectionalStatus(t *testing.T) {
	a, b := newTransportPeer(t), newTransportPeer(t)
	var exchanges atomic.Int32
	for _, h := range []*Host{a, b} {
		h.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error { exchanges.Add(1); return h.acceptStatus(ctx, s) })
		h.Handle(History, func(peer.ID, []byte) ([]byte, error) { return nil, nil })
	}
	if err := a.Connect(t.Context(), peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for _, pair := range [][2]*Host{{a, b}, {b, a}} {
		go func() { _, err := pair[0].Call(t.Context(), pair[1].ID(), History, nil); results <- err }()
	}
	if err := errors.Join(<-results, <-results); err != nil || exchanges.Load() != 1 {
		t.Fatalf("exchanges=%d: %v", exchanges.Load(), err)
	}
}

func TestInvalidStatusRequest(t *testing.T) {
	server := newTransportPeer(t)
	var calls atomic.Int32
	server.Handle(History, func(peer.ID, []byte) ([]byte, error) { calls.Add(1); return nil, nil })
	for _, size := range []int{96, 247, 249, 248} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			raw, err := libp2p.New(libp2p.NoListenAddrs)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = raw.Close() }()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err = raw.Connect(ctx, peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
				t.Fatal(err)
			}
			c := raw.Network().ConnsToPeer(server.ID())[0]
			early, err := raw.NewStream(ctx, server.ID(), History.ID())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = early.Close() }()
			if err = writeFrame(early, requestFrame, nil, controlLimit, false); err != nil {
				t.Fatal(err)
			}
			stream, err := raw.NewStream(ctx, server.ID(), status.ID())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			data := make([]byte, size)
			if size == 248 {
				data[0] = 1
			}
			if err = writeFrame(stream, requestFrame, data, controlLimit, false); err != nil {
				t.Fatal(err)
			}
			for !c.IsClosed() {
				select {
				case <-ctx.Done():
					t.Fatal("invalid handshake kept open")
				case <-time.After(time.Millisecond * 10):
				}
			}
			if calls.Load() != 0 || server.BackgroundUsage().PeakStreams != 0 || len(server.progress) != 0 {
				t.Fatal("unverified request dispatched")
			}
		})
	}
}

func TestConcurrentStatusFailure(t *testing.T) {
	a, b := newTransportPeer(t), newTransportPeer(t)
	started := make(chan struct{})
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	b.handleStream(ctx, status, nil, func(ctx context.Context, _ network.Stream) error {
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return errors.New("failed handshake")
		}
	})
	if err := a.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	c := a.Network().ConnsToPeer(b.ID())[0]
	result := make(chan error, 4)
	for range 4 {
		go func() { result <- a.waitReady(ctx, c) }()
	}
	close(release)
	for range 4 {
		select {
		case err := <-result:
			if !errors.Is(err, network.ErrNoConn) {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestProgressRegression(t *testing.T) {
	h := &Host{progress: make(chan struct{}, 1)}
	st := &connectionState{ctx: t.Context(), ready: make(chan struct{}), refresh: make(chan struct{}, 1)}
	h.observe(st, protocol.Head{H: 20}, statusReply, 0)
	h.observe(st, protocol.Head{H: 21}, announcement, 0)
	for _, kind := range []observationKind{announcement, statusRequest} {
		h.observe(st, protocol.Head{H: 19}, kind, st.generation)
		if st.remote.H != 21 || len(st.refresh) != 1 {
			t.Fatal("unsolicited regression replaced a newer head")
		}
		<-st.refresh
	}
	h.observe(st, protocol.Head{H: 19}, statusReply, 1)
	if st.remote.H != 21 {
		t.Fatal("late response replaced a newer update")
	}
	h.observe(st, protocol.Head{H: 19}, statusReply, st.generation)
	if st.remote.H != 19 {
		t.Fatal("freshly confirmed regression ignored")
	}
}

func TestOverlapHeadCommitments(t *testing.T) {
	a, b := newTransportPeer(t), newTransportPeer(t)
	connectStatus(t, a, b)
	local := a.localStatus().Head
	historical := local
	page := HeaderPage{Head: local}
	page.Head.ExecutionRoot[0] ^= 1
	b.Handle(HeadersByRange, func(peer.ID, []byte) ([]byte, error) {
		return protocol.MarshalSSZ(&page)
	})
	exchange := HeaderExchange{
		Host: a, Head: func() protocol.Head { return local },
		InstalledHeadAt: func(_ context.Context, h uint64) (protocol.Head, error) {
			if h != historical.H {
				t.Fatalf("unexpected height %d", h)
			}
			return historical, nil
		},
	}
	if err := exchange.SyncPage(t.Context(), b.ID()); !errors.Is(err, ErrInvalidHeaderPage) {
		t.Fatalf("same-height page with inconsistent execution root: %v", err)
	}
	local.H++
	if err := exchange.SyncPage(t.Context(), b.ID()); !errors.Is(err, ErrInvalidHeaderPage) {
		t.Errorf("historical page with inconsistent execution root: %v", err)
	}
	b.Handle(HeadersByRange, func(peer.ID, []byte) ([]byte, error) {
		return protocol.MarshalSSZ(&HeaderPage{Head: historical})
	})
	if err := exchange.SyncPage(t.Context(), b.ID()); err != nil {
		t.Fatalf("matching historical page: %v", err)
	}
}

func TestRefreshJoinsInFlight(t *testing.T) {
	a, b := newTransportPeer(t), newTransportPeer(t)
	c := connectStatus(t, a, b)
	st := a.track(c)
	first, release := make(chan struct{}), make(chan struct{})
	var count atomic.Int32
	b.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error {
		if count.Add(1) == 1 {
			close(first)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return b.acceptStatus(ctx, s)
	})
	a.RequestRefresh(b.ID(), a.ProgressPaths(b.ID())[0])
	select {
	case <-first:
	case <-time.After(time.Second):
		t.Fatal("no refresh")
	}
	for range 20 {
		a.RequestRefresh(b.ID(), a.ProgressPaths(b.ID())[0])
	}
	close(release)
	select {
	case <-st.ctx.Done():
		t.Fatal("connection closed")
	case <-time.After(statusRefreshMinInterval + 250*time.Millisecond):
	}
	a.lock.RLock()
	gen := st.generation
	a.lock.RUnlock()
	if count.Load() != 1 || gen != 2 {
		t.Fatalf("refreshes=%d generation=%d", count.Load(), gen)
	}
}

func TestRefreshAfterNewProgress(t *testing.T) {
	a, b := newTransportPeer(t), newTransportPeer(t)
	connectStatus(t, a, b)
	first, release, next := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	var count atomic.Int32
	b.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error {
		if count.Add(1) == 1 {
			close(first)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		} else {
			select {
			case next <- struct{}{}:
			default:
			}
		}
		return b.acceptStatus(ctx, s)
	})
	a.RequestRefresh(b.ID(), a.ProgressPaths(b.ID())[0])
	select {
	case <-first:
	case <-time.After(time.Second):
		t.Fatal("no initial refresh")
	}
	head := protocol.Head{H: 5}
	b.Update(consensus.RouteAuthority{Head: head})
	waitProgress(t, a, b, head, time.Second)
	a.RequestRefresh(b.ID(), a.ProgressPaths(b.ID())[0])
	close(release)
	select {
	case <-next:
	case <-time.After(3 * time.Second):
		t.Fatal("new generation refresh lost")
	}
}

func TestReverseStatusDuringRefresh(t *testing.T) {
	a, b := newTransportPeer(t), newTransportPeer(t)
	connectStatus(t, a, b)
	pause, resume, seen := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	b.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error {
		if calls.Add(1) == 1 {
			close(pause)
			select {
			case <-resume:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return b.acceptStatus(ctx, s)
	})
	a.handleStream(t.Context(), status, nil, func(ctx context.Context, s network.Stream) error {
		err := a.acceptStatus(ctx, s)
		close(seen)
		return err
	})
	a.RequestRefresh(b.ID(), a.ProgressPaths(b.ID())[0])
	select {
	case <-pause:
	case <-time.After(time.Second):
		t.Fatal("not started")
	}
	b.RequestRefresh(a.ID(), b.ProgressPaths(a.ID())[0])
	select {
	case <-seen:
	case <-time.After(time.Second):
		t.Fatal("no reverse")
	}
	if head, _ := a.CachedProgress(b.ID()); head != b.localStatus().Head {
		t.Fatal("unexpected head change")
	}
	a.RequestRefresh(b.ID(), a.ProgressPaths(b.ID())[0])
	close(resume)
	time.Sleep(statusRefreshMinInterval + 250*time.Millisecond)
	if calls.Load() != 1 {
		t.Errorf("same head caused %d outbound refreshes", calls.Load())
	}
}

// Signal when the second caller has joined the existing download.
type replayWaitContext struct {
	context.Context
	joined chan struct{}
}

func (c replayWaitContext) Done() <-chan struct{} {
	select {
	case c.joined <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestReplayOwnerCancellation(t *testing.T) {
	client, server := newTransportPeer(t), newTransportPeer(t)
	connectStatus(t, client, server)
	entered, release := make(chan struct{}), make(chan struct{})
	var exports atomic.Int32
	history := server.ServeHistory(nil)
	history.ServeSignedReplay(func(h uint64) (storage.SignedReplay, error) {
		if exports.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-t.Context().Done():
				return storage.SignedReplay{}, t.Context().Err()
			}
		}
		return storage.SignedReplay{Record: []byte("record"), Source: []byte("source")}, nil
	})
	first, cancel := context.WithCancel(t.Context())
	defer cancel()
	fetch := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		go func() {
			b, err := client.sharedReplay(ctx, server.ID(), 1)
			if err == nil && string(b.Record) != "record" {
				err = errors.New("missing record")
			}
			done <- err
		}()
		return done
	}
	owner := fetch(first)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("owner never entered")
	}
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	joined := make(chan struct{}, 1)
	waiter := fetch(replayWaitContext{ctx, joined})
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("waiter did not join")
	}
	cancel()
	err := <-owner
	close(release)
	if err == nil {
		t.Fatal("owner unexpectedly succeeded")
	}
	if err := <-waiter; err != nil {
		t.Fatal(err)
	}
	if exports.Load() != 1 {
		t.Fatalf("shared replay exported %d times", exports.Load())
	}
}
