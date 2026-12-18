package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/txmanager"
)

func TestWorkerSnapshotAndMetrics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	w, e := StartWorker("", path, "publisher")
	if e != nil {
		t.Fatal(e)
	}
	defer w.Close()
	write := func(n uint64) error {
		s := workerState{Policy: txmanager.Defaults(true), BalanceWei: "1000000000000000000", NextNonce: n, ReservedWei: "2000000000000000000"}
		w.published.Store(&s)
		return WriteStatus(path, s)
	}
	if err := write(0); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		for n := uint64(1); n <= 32; n++ {
			if err := write(n); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for range 32 {
		b, e := os.ReadFile(path)
		if e != nil || !json.Valid(b) {
			t.Errorf("torn snapshot %v", e)
			break
		}
		rec := httptest.NewRecorder()
		w.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/metrics", nil))
		text := rec.Body.String()
		if !strings.Contains(text, `metis_worker_available_native{service="publisher"} -1`) || strings.Contains(text, "0x") || strings.Contains(text, "nonce=") {
			t.Error("invalid availability or labels")
			break
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBalanceWatchWhileReconciliationStalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.json")
	synctest.Test(t, func(t *testing.T) {
		p := txmanager.Defaults(false)
		previous := workerState{UpdatedAt: time.Now().UTC(), LastReconcile: time.Now().UTC(), Height: 12, CanObserve: true, CanSend: true}
		previous.NextNonce, previous.Pending, previous.ReservedWei = 7, 1, "42"
		w := &Worker{path: path, state: previous}
		w.published.Store(&previous)
		defer w.Close()
		calls := 0
		w.WatchBalance(t.Context(), p, func(context.Context) (*big.Int, error) {
			calls++
			if calls == 2 {
				return nil, errors.New("unavailable")
			}
			return big.NewInt(int64(calls)), nil
		})
		synctest.Wait()
		// The next cycle reconciles just before the balance tick, then
		// stalls before publishing the new journal snapshot.
		time.Sleep(p.BalanceInterval - time.Second)
		w.Observe(txmanager.View{Block: &types.Header{Number: big.NewInt(13)}}, 8, nil, nil, nil)
		time.Sleep(time.Second)
		synctest.Wait()
		first := w.published.Load()
		if first == nil || first.CanObserve || first.CanSend || first.BalanceWei != "1" {
			t.Fatal("stale reconciliation", first)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var disk workerState
		if err = json.Unmarshal(raw, &disk); err != nil {
			t.Fatal(err)
		}
		for _, s := range []*workerState{first, &disk} {
			if s.Height != 12 || s.NextNonce != 7 || s.ReservedWei != "42" || s.Pending != 1 || !s.LastReconcile.Equal(previous.LastReconcile) || !s.UpdatedAt.Equal(previous.UpdatedAt) || !s.LastBalance.Equal(time.Now()) {
				t.Fatal("balance refresh mixed worker cycles", s)
			}
		}
		time.Sleep(p.BalanceInterval)
		synctest.Wait()
		if w.published.Load().LastBalance != first.LastBalance {
			t.Fatal("timeout refreshed balance timestamp")
		}
		time.Sleep(p.BalanceInterval)
		synctest.Wait()
		if w.published.Load().BalanceWei != "3" {
			t.Fatal("balance did not recover")
		}
	})
}

func TestFailedBalanceReadPreservesLastSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := txmanager.Defaults(true)
		w := new(Worker)
		view := txmanager.View{Block: &types.Header{Number: big.NewInt(12)}}
		failure := errors.New("RPC unavailable")
		w.Observe(view, 1, failure, big.NewInt(42), nil)
		last := time.Now().UTC()
		for range 4 {
			time.Sleep(p.BalanceInterval)
			// ethclient returns a non-nil zero together with the RPC error.
			w.Observe(view, 2, nil, new(big.Int), failure)
		}
		if w.state.BalanceWei != "42" || !w.state.LastBalance.Equal(last) || time.Since(w.state.LastBalance) <= 3*p.BalanceInterval || !w.state.LastReconcile.Equal(time.Now()) || w.state.NextNonce != 2 {
			t.Fatal("balance outage masked or reconciliation stalled", w.state)
		}
		w.Observe(view, 3, failure, new(big.Int), nil)
		if w.state.BalanceWei != "0" || !w.state.LastBalance.Equal(time.Now()) || w.state.NextNonce != 2 {
			t.Fatal("successful zero balance lost", w.state)
		}
	})
}
