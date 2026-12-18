package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/metisl2/metis/txmanager"
)

type workerState struct {
	Policy     txmanager.Policy `json:"-"`
	Warning    float64          `json:"-"`
	CanObserve bool             `json:"canObserve"`
	CanSend    bool             `json:"canSend"`
	txmanager.Snapshot
	UpdatedAt     time.Time       `json:"updatedAt"`
	LastReconcile time.Time       `json:"lastReconcile"`
	LastBalance   time.Time       `json:"lastBalance"`
	Height        uint64          `json:"height"`
	BalanceWei    string          `json:"balanceWei,omitempty"`
	LastError     string          `json:"lastError,omitempty"`
	Task          json.RawMessage `json:"task,omitempty"`
}

type Worker struct {
	mu            sync.Mutex
	stop          context.CancelFunc
	watcher       sync.WaitGroup
	path, service string
	state         workerState
	published     atomic.Pointer[workerState]
	server        *http.Server
	day           uint64
}

func StartWorker(addr, path, service string) (*Worker, error) {
	w := &Worker{path: path, service: service}
	if addr == "" {
		return w, nil
	}
	host, _, e := net.SplitHostPort(addr)
	if e != nil || host != "localhost" && !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("MetricsListen requires a loopback address")
	}
	l, e := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if e != nil {
		return nil, e
	}
	w.server = &http.Server{Handler: w, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = w.server.Serve(l) }()
	return w, nil
}

// WatchBalance keeps the balance timestamp independent of queue scans and
// send retries. Only a successful pinned read can refresh it.
func (w *Worker) WatchBalance(ctx context.Context, p txmanager.Policy, read func(context.Context) (*big.Int, error)) {
	ctx, w.stop = context.WithCancel(ctx)
	w.watcher.Go(func() {
		ticker := time.NewTicker(p.BalanceInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				sample, cancel := context.WithTimeout(ctx, p.RPCTimeout)
				balance, err := read(sample)
				cancel()
				if err != nil || balance == nil {
					continue
				}
				w.mu.Lock()
				w.state.BalanceWei = balance.String()
				w.state.LastBalance = time.Now().UTC()
				// Observe may already have staged a new head and nonce.
				// Only Publish can pair those with a fresh journal snapshot.
				if published := w.published.Load(); published != nil {
					current := *published
					current.BalanceWei, current.LastBalance = w.state.BalanceWei, w.state.LastBalance
					if time.Since(current.LastReconcile) >= 3*p.PollInterval {
						current.CanObserve = false
						current.CanSend = false
					}
					if WriteStatus(w.path, current) == nil {
						w.published.Store(&current)
					}
				}
				w.mu.Unlock()
			}
		}
	})
}

func (w *Worker) Close() {
	if w.stop != nil {
		w.stop()
		w.watcher.Wait()
	}
	if w.server != nil {
		_ = w.server.Close()
	}
}

func (w *Worker) Observe(view txmanager.View, n uint64, reconcileErr error, balance *big.Int, balanceErr error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now().UTC()
	w.state.Height = view.Block.Number.Uint64()
	w.day = view.Block.Time
	if balanceErr == nil && balance != nil {
		w.state.BalanceWei = balance.String()
		w.state.LastBalance = now
	}
	if reconcileErr == nil {
		w.state.LastReconcile = now
		w.state.NextNonce = n
	}
}

func (w *Worker) Publish(m *txmanager.Manager, daily, warning *big.Int, task json.RawMessage, enabled bool, reason string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	snapshot, e := m.Snapshot(w.day, daily)
	if e != nil {
		return e
	}
	w.state.Snapshot = snapshot
	w.state.UpdatedAt = time.Now().UTC()
	w.state.LastError = reason
	w.state.Task = task
	w.state.Policy = m.Policy
	if warning != nil {
		w.state.Warning = native(warning)
	}
	if snapshot.Frozen != nil {
		w.state.LastError = snapshot.Frozen.Reason
	} else if reason == "" {
		w.state.LastError = txmanager.Reason(snapshot.SignLimitError)
	}
	w.state.CanObserve = time.Since(w.state.LastReconcile) < 3*m.Policy.PollInterval
	w.state.CanSend = enabled && w.state.CanObserve && snapshot.PendingAboveGap == 0 && w.state.LastError == ""
	current := w.state
	w.published.Store(&current)
	return WriteStatus(w.path, current)
}

func native(x *big.Int) float64 {
	v, _ := new(big.Rat).SetFrac(x, big.NewInt(1e18)).Float64()
	return v
}

func (w *Worker) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/metrics" {
		http.NotFound(out, r)
		return
	}
	s := w.published.Load()
	if s == nil {
		out.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	out.Header().Set("Content-Type", "text/plain; version=0.0.4")
	emit := func(name string, x float64) {
		_, _ = fmt.Fprintf(out, "metis_worker_%s{service=%q} %g\n", name, w.service, x)
	}
	reserve, _ := new(big.Int).SetString(s.ReservedWei, 10)
	emit("reserved_native", native(reserve))
	emit("balance_warning_native", s.Warning)
	emit("stale_after_seconds", s.Policy.StaleAfter.Seconds())
	emit("poll_seconds", s.Policy.PollInterval.Seconds())
	emit("balance_interval_seconds", s.Policy.BalanceInterval.Seconds())
	if s.LastError == "archive" {
		emit("archive_blocked", 1)
	} else {
		emit("archive_blocked", 0)
	}
	if x, ok := new(big.Int).SetString(s.BalanceWei, 10); ok {
		emit("balance_native", native(x))
		emit("available_native", native(x.Sub(x, reserve)))
	}
	if x, ok := new(big.Int).SetString(s.DailyRemainingWei, 10); ok {
		emit("budget_remaining_native", native(x))
	}
	emit("pending_nonces", float64(s.Pending))
	age := 0.
	if !s.Oldest.IsZero() {
		age = max(0, time.Since(s.Oldest).Seconds())
	}
	emit("pending_age_seconds", age)
	blocked := 0.
	if s.LastError != "" {
		blocked = 1
	}
	_, _ = fmt.Fprintf(out, "metis_worker_blocked{service=%q,reason=%q} %g\n", w.service, s.LastError, blocked)
	emit("last_reconcile_success_timestamp_seconds", float64(max(0, s.LastReconcile.Unix())))
	emit("balance_last_success_timestamp_seconds", float64(max(0, s.LastBalance.Unix())))
	c := s.Counters
	emit("broadcast_total", float64(c.Broadcast))
	emit("replacement_total", float64(c.Replacement))
	emit("replay_total", float64(c.Replay))
	emit("inclusion_total", float64(c.Inclusion))
	emit("reorg_total", float64(c.Reorg))
	emit("da_overrun_total", float64(c.DAOverrun))
	emit("sign_duration_seconds", c.SignSeconds)
	emit("sign_errors_total", float64(c.SignErrors))
	emit("network_fee_native_total", native(&c.NetworkFeeWei))
	emit("canonical_network_fee_native", native(&c.CanonicalFeeWei))
}

func WriteStatus[T any](path string, status T) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".worker-status-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	err = json.NewEncoder(f).Encode(status)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
