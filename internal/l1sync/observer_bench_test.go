//go:build metis_dev_recovery && (darwin || linux)

package l1sync_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/internal/noderun"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

// BenchmarkStartupObserver includes the saved configuration, Genesis, rotated
// CL/EL, both persisted L1 openings, DA index, P2P, RPC and admin listeners.
// The first successful status response must report the expected finality.
// Background L1 polls see a local unavailable source and cannot add any facts.
func BenchmarkStartupObserver(b *testing.B) {
	root := l1sync.StartupRoot(b)
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	refs := filepath.Join(b.TempDir(), "sources.json")
	sources := fmt.Sprintf(`{"BN0":"%[1]s/a","EL0":"%[1]s/b","BN1":"%[1]s/c","EL1":"%[1]s/d"}`, unavailable.URL)
	if err := os.WriteFile(refs, []byte(sources), 0600); err != nil {
		b.Fatal(err)
	}
	for _, h := range []uint64{2, 5} {
		b.Run(fmt.Sprintf("anchor=%d", h), func(b *testing.B) {
			dir := b.TempDir()
			listener, err := (&net.ListenConfig{}).Listen(b.Context(), "tcp4", "127.0.0.1:0")
			if err != nil {
				b.Fatal(err)
			}
			port := listener.Addr().(*net.TCPAddr).Port
			if err := listener.Close(); err != nil {
				b.Fatal(err)
			}
			rpc := noderun.DefaultRPCConfig()
			rpc.HTTP, rpc.HTTPAddr, rpc.HTTPPort, rpc.IPCDisable = true, "127.0.0.1", 0, true
			cfg := noderun.Config{
				Network: filepath.Join(root, "source"), Artifacts: "../../contracts/out", L1References: refs,
				Listen: "/ip4/127.0.0.1/udp/0/quic-v1", AdminPort: port, RPC: rpc,
				History: noderun.HistoryConfig{Mode: noderun.HistoryFull, SettlementRoute: filepath.Join(root, "route.json")},
			}
			o, err := noderun.PrepareObserver(dir, &cfg, false)
			if err != nil {
				b.Fatal(err)
			}
			if err := o.Close(); err != nil {
				b.Fatal(err)
			}
			head := l1sync.SeedStartup(b, dir, root, o.Image, h)
			url, err := noderun.AdminURL(dir)
			if err != nil {
				b.Fatal(err)
			}
			b.Run("open", func(b *testing.B) { measureObserver(b, dir, url+"/status", head) })
		})
	}
}

func measureObserver(b *testing.B, dir, url string, head protocol.Head) {
	ctx, cancel := context.WithTimeout(b.Context(), time.Minute)
	defer cancel()
	done := make(chan struct{})
	var runErr error
	var status struct {
		Head            protocol.Head
		Settlement      *node.SettlementSample
		SettlementCheck *node.SettlementCheck
	}
	// Retry only the loopback dial. Constructing a new HTTP request on
	// every poll would charge its allocations to the observer.
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		poll := time.NewTicker(5 * time.Millisecond)
		defer poll.Stop()
		var dialer net.Dialer
		for {
			select {
			case <-done:
				return nil, fmt.Errorf("observer exited before becoming ready: %w", runErr)
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-poll.C:
				conn, err := dialer.DialContext(ctx, network, addr)
				if err == nil {
					return conn, nil
				}
			}
		}
	}}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		b.Fatal(err)
	}
	l1sync.MeasureStartup(b, func() {
		go func() {
			defer close(done)
			runErr = noderun.RunObserver(ctx, dir, nil, telemetry.Config{Level: "error"})
		}()
		b.Cleanup(func() {
			cancel()
			<-done
			if runErr != nil {
				b.Error(runErr)
			}
		})
		resp, err := client.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			b.Fatal(resp.Status)
		}
		if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
			b.Fatal(err)
		}
	})
	if status.Head != head || status.Settlement == nil || status.Settlement.Finalized == nil || *status.Settlement.Finalized != head ||
		status.SettlementCheck == nil || status.SettlementCheck.Error != "" || status.SettlementCheck.FirstH != 2 || status.SettlementCheck.LastH != head.H {
		b.Fatalf("incomplete settlement after startup: %+v, check %+v", status.Settlement, status.SettlementCheck)
	}
}
