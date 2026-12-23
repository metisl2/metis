package noderun

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/txpool"
)

func TestShutdownDrainsIPCAndMaintenance(t *testing.T) {
	s := serviceAtGenesis(t, testGenesis, HistoryFull)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deadline, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	dir, err := os.MkdirTemp("/tmp", "metis-ipc-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	s.metrics, err = telemetry.New(ctx, telemetry.Config{}, "observer", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer s.metrics.Close()
	// Pause a real pending-nonce RPC inside the pool's installed view.
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var pause atomic.Bool
	s.pool, err = txpool.New(func() txpool.View {
		if pause.Swap(false) {
			close(entered)
			<-release
		}
		return s.node.InstalledView()
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &runtimeConfig{rpc: true}
	cfg.RPC = DefaultRPCConfig()
	listeners, err := s.serveNodeListeners(ctx, dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, cfg.RPC.IPCPath)
	client, err := gethrpc.DialIPC(deadline, path)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	pause.Store(true)
	request := make(chan error, 1)
	go func() {
		var nonce string
		request <- client.CallContext(deadline, &nonce, "eth_getTransactionCount", common.Address{}, "pending")
	}()
	select {
	case <-entered:
	case err := <-request:
		t.Fatal("IPC did not enter the pool", err)
	case <-deadline.Done():
		t.Fatal(deadline.Err())
	}

	// Hold status publication after the real maintenance worker takes a job.
	s.statusMu.Lock()
	unlock := sync.OnceFunc(s.statusMu.Unlock)
	defer unlock()
	s.historyWake = make(chan struct{})
	maintained := make(chan struct{})
	s.workers.Go(func() {
		defer close(maintained)
		s.maintainHistory(ctx)
	})
	s.historyWake <- struct{}{}
	drained, done := make(chan struct{}), make(chan struct{})
	go func() {
		s.shutdown(cancel, func() {
			listeners()
			close(drained)
		})
		close(done)
	}()
	select {
	case err := <-request:
		if err == nil || deadline.Err() != nil {
			t.Fatalf("expected IPC disconnect during shutdown, got %v", err)
		}
	case <-done:
		t.Fatal("shutdown returned with a blocked IPC handler")
	case <-deadline.Done():
		t.Fatal(deadline.Err())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("IPC listener still open", err)
	}
	select {
	case <-drained:
		t.Fatal("endpoint returned with a blocked pool reader")
	default:
	}
	unblock()
	select {
	case <-drained:
	case <-deadline.Done():
		t.Fatal("endpoint did not drain")
	}
	select {
	case <-done:
		t.Fatal("service closed before maintenance finished")
	default:
	}
	unlock()
	select {
	case <-done:
	case <-deadline.Done():
		t.Fatal("service did not drain")
	}
	select {
	case <-maintained:
	default:
		t.Fatal("maintenance outlived the service")
	}
}

// Model a descriptor shortage followed by one successful accept and shutdown.
type recoveringIPCListener struct {
	net.Listener
	conn     net.Conn
	attempts int
}

func (l *recoveringIPCListener) Accept() (net.Conn, error) {
	l.attempts++
	switch l.attempts {
	case 1:
		return nil, &net.OpError{Op: "accept", Net: "unix", Err: syscall.EMFILE}
	case 2:
		return l.conn, nil
	default:
		return nil, net.ErrClosed
	}
}

func TestIPCAcceptRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, remote := net.Pipe()
		defer func() { _ = conn.Close(); _ = remote.Close() }()
		ln := &recoveringIPCListener{conn: conn}
		srv := gethrpc.NewServer()
		defer srv.Stop()
		var endpoints rpcEndpoints
		endpoints.serveIPC(t.Context(), ln, srv)
		if ln.attempts != 3 {
			t.Fatalf("listener stopped after %d accepts", ln.attempts)
		}
		_ = remote.Close()
		endpoints.clients.Wait()
	})
}
