package noderun

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

// The test gateway holds only its two fixture clients' completed requests at
// the response boundary. This gives the auction a reproducible saturated window.
func TestLoadedGateway(t *testing.T) {
	dir := *auctionPeerDir
	if dir == "" {
		t.Skip("started by background-check.mjs")
	}
	root := filepath.Dir(dir)
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := fixtureMember(dir, filepath.Join(root, "source"), GatewayRole)
	if err != nil {
		t.Fatal(err)
	}
	nChain, img, err := openNode(dir, filepath.Join(root, "source"))
	if err != nil {
		t.Fatal(err)
	}
	n := nChain.node
	defer func() { _ = n.Close() }()
	s := service{liveChain: nChain, stateGeneration: newStateGeneration()}
	s.metrics, err = telemetry.New(ctx, telemetry.Config{}, "gateway", os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	ctx = s.metrics.Context(ctx)
	if err = s.openHost(cfg, dir); err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if err = s.openRole(ctx, cfg, dir, img); err != nil {
		t.Fatal(err)
	}
	if s.pool != nil {
		s.pool.Telemetry = s.metrics
	}
	if err = s.startExchange(ctx, cfg.exchange); err != nil {
		t.Fatal(err)
	}
	defer func() { stop(); s.workers.Wait(); _ = s.mesh.Routing.Close() }()
	s.handlers(ctx, true)
	var clients []*p2p.Host
	fixture := map[peer.ID]bool{}
	for range 2 {
		key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		client, err := p2p.NewPublic(key, n.RouteAuthority(), ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = client.Close() }()
		if err = client.Connect(ctx, peer.AddrInfo{ID: s.host.ID(), Addrs: s.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
		clients = append(clients, client)
		fixture[client.ID()] = true
	}
	barrier := make(chan chan struct{})
	pause := func(serve func(peer.ID, []byte) ([]byte, error)) func(peer.ID, []byte) ([]byte, error) {
		return func(id peer.ID, raw []byte) ([]byte, error) {
			data, err := serve(id, raw)
			if err == nil && fixture[id] {
				select {
				case release := <-barrier:
					select {
					case <-release:
					case <-ctx.Done():
					}
				case <-ctx.Done():
				}
			}
			return data, err
		}
	}
	s.host.Handle(p2p.SubmitTransaction, pause(s.submitTransaction))
	if s.pool != nil {
		rpc, err := s.serveRPC(ctx, dir, cfg.RPC, cfg.keyReveal)
		if err != nil {
			t.Fatal(err)
		}
		defer rpc()
	}
	admin, err := s.serveAdmin(ctx, cfg.AdminPort)
	if err != nil {
		t.Fatal(err)
	}
	defer admin()
	// Keep role ACLs current throughout the exercise.
	done := make(chan struct{})
	go func() { _ = s.updateGateway(ctx); close(done) }()
	defer func() { stop(); <-done }()
	var tx []byte
	for {
		raw, err := os.ReadFile(filepath.Join(root, "load-tx"))
		if err == nil {
			tx, err = hex.DecodeString(string(raw))
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(25 * time.Millisecond):
		}
	}
	h := uint64(1)
	query, err := protocol.MarshalSSZ(&h)
	if err != nil {
		t.Fatal(err)
	}
	manifestRaw, err := s.history.Manifest("", query)
	if err != nil {
		t.Fatal(err)
	}
	var manifest p2p.HistoryManifest
	if err := p2p.Decode(manifestRaw, &manifest); err != nil {
		t.Fatal(err)
	}
	// Hold the final chunk so assembly finishes after release without opening
	// another stream against the same background quota.
	lastChunk := p2p.ChunkRequest{Height: h, Position: uint64(len(manifest.Chunks) - 1), Content: manifest.Content}
	pauseChunk := pause(s.history.Chunk)
	s.host.Handle(p2p.Chunk, func(id peer.ID, raw []byte) ([]byte, error) {
		if fixture[id] {
			var req p2p.ChunkRequest
			if err := p2p.Decode(raw, &req); err != nil {
				return nil, err
			}
			if req == lastChunk {
				return pauseChunk(id, raw)
			}
		}
		return s.history.Chunk(id, raw)
	})
	const streamCount = 4
	calls := make(chan error, streamCount)
	// Discovery can briefly occupy a stream. Retry only metered rejections.
	admit := func(release chan struct{}, call func() error) bool {
		for {
			rejected := s.host.BackgroundUsage().Rejected
			go func() { calls <- call() }()
			select {
			case barrier <- release:
				return true
			case err := <-calls:
				if err == nil || s.host.BackgroundUsage().Rejected == rejected {
					t.Fatalf("fixture failed before admission: %v", err)
				}
			case <-ctx.Done():
				return false
			}
		}
	}
	drain := func(release chan struct{}) {
		close(release)
		for range streamCount {
			if err := <-calls; err != nil {
				t.Fatal(err)
			}
		}
	}
	clock := wallClock{}
	var after p2p.BackgroundUsage
	var release chan struct{}
	firstBatch := true
	for {
		// Admit traffic in the final bidding second of an abstained H3 attempt.
		auction, err := s.active.Observed(3)
		if err != nil {
			t.Fatal(err)
		}
		if auction == nil || clock.Now() > auction.Open.BidDeadline {
			select {
			case <-ctx.Done():
				return
			case <-time.After(25 * time.Millisecond):
				continue
			}
		}
		deadline := auction.Open.BidDeadline
		if clock.WaitUntil(ctx, deadline) != nil {
			return
		}
		release = make(chan struct{})
		for i, client := range clients {
			if !admit(release, func() error {
				_, err := client.FetchHistory(ctx, s.host.ID(), h)
				return err
			}) {
				return
			}
			// Hold the first real stream for 1–2 seconds to force a late batch.
			if firstBatch && i == 0 && clock.WaitUntil(ctx, clock.Now()+2) != nil {
				return
			}
			if !admit(release, func() error {
				_, err := client.Call(ctx, s.host.ID(), p2p.SubmitTransaction, tx)
				return err
			}) {
				return
			}
		}
		before := s.host.BackgroundUsage()
		if before.Streams != before.StreamLimit {
			t.Fatal("background streams not saturated", before)
		}
		if _, err := clients[0].Call(ctx, s.host.ID(), p2p.History, query); err == nil {
			t.Fatal("excess history request accepted")
		}
		after = s.host.BackgroundUsage()
		if after.Rejected <= before.Rejected {
			t.Fatal("excess request not metered")
		}
		// A late batch could hold the first stream through an extra auction.
		// Drain all four calls before allowing a new batch to use the barrier.
		if clock.Now() > deadline {
			drain(release)
			firstBatch = false
			continue
		}
		if firstBatch {
			t.Fatal("delayed batch admitted to H3")
		}
		if err = os.WriteFile(filepath.Join(root, "begin-3"), binary.LittleEndian.AppendUint64(nil, deadline+1), 0600); err != nil {
			t.Fatal(err)
		}
		break
	}
	for {
		s.mu.Lock()
		head := n.Head()
		s.mu.Unlock()
		if head.H == 3 {
			break
		}
		select {
		case err := <-calls:
			t.Fatalf("lost background request during auction: %v", err)
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
	if s.host.BackgroundUsage().Streams != after.StreamLimit {
		t.Fatal("background did not remain saturated")
	}
	drain(release)
	report, err := json.Marshal(after)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "load-result"), report, 0600); err != nil {
		t.Fatal(err)
	}
	sustainHistoryLoad(t, ctx, &s, root, clients, query, fixture)
	<-ctx.Done()
}

// sustainHistoryLoad runs fixed local clients through the public history handler
// while the signer and replay processes advance two more heights.
func sustainHistoryLoad(t *testing.T, ctx context.Context, s *service, root string, clients []*p2p.Host, query []byte, fixture map[peer.ID]bool) {
	t.Helper()
	s.host.Handle(p2p.History, func(id peer.ID, raw []byte) ([]byte, error) {
		out, err := s.history.Manifest(id, raw)
		if err == nil && fixture[id] {
			select {
			case <-time.After(80 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return out, err
	})
	load, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	var successes atomic.Uint64
	initial := s.host.BackgroundUsage()
	// Each of the two clients offers three requests to a four-stream gateway.
	for _, client := range clients {
		for range 3 {
			workers.Go(func() {
				ticker := time.NewTicker(25 * time.Millisecond)
				defer ticker.Stop()
				for load.Err() == nil {
					_, err := client.Call(load, s.host.ID(), p2p.History, query)
					if err == nil {
						successes.Add(1)
					}
					select {
					case <-load.Done():
						return
					case <-ticker.C:
					}
				}
			})
		}
	}
	for _, height := range []uint64{4, 5} {
		prior := successes.Load()
		before := s.host.BackgroundUsage().Rejected
		for {
			s.mu.Lock()
			h := s.node.Head().H
			s.mu.Unlock()
			if h >= height && successes.Load() > prior && s.host.BackgroundUsage().Rejected > before {
				break
			}
			if _, err := os.Stat(filepath.Join(root, fmt.Sprintf("allow-%d", height))); err == nil && successes.Load() > prior && s.host.BackgroundUsage().Rejected > before {
				path := filepath.Join(root, fmt.Sprintf("begin-%d", height))
				if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
					window := uint64(time.Now().Unix() + 1)
					if err := os.WriteFile(path, binary.LittleEndian.AppendUint64(nil, window), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(25 * time.Millisecond):
			}
		}
	}
	cancel()
	workers.Wait()
	report := struct{ Completed, Rejected uint64 }{successes.Load(), s.host.BackgroundUsage().Rejected - initial.Rejected}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sustained-result"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}
