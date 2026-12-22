package rpc

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

type replayReader struct {
	InstalledView
	started chan uint64
	finish  chan struct{}
}

func (*replayReader) Head() protocol.Head { return protocol.Head{H: 8} }
func (r *replayReader) LedgerStateAt(ctx context.Context, h uint64) (protocol.Head, state.BidState, error) {
	if h < 7 {
		r.started <- h
		select {
		case <-ctx.Done():
			return protocol.Head{}, state.BidState{}, ctx.Err()
		case <-r.finish:
			return protocol.Head{}, state.BidState{}, execution.HistoryUnavailable("CL ledger", "H", 3)
		}
	}
	return protocol.Head{H: h}, state.BidState{ValidatorKey: protocol.KeyRecord{KeyID: protocol.Hash{1}}}, nil
}

func TestLedgerReaderDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := &replayReader{started: make(chan uint64, 5), finish: make(chan struct{})}
		var generation sync.RWMutex
		var readers atomic.Int32
		api := newNativeAPI(nil, func(context.Context) (InstalledView, func(), error) {
			generation.RLock()
			readers.Add(1)
			return reader, func() { readers.Add(-1); generation.RUnlock() }, nil
		})
		query := func(ctx context.Context, h hexutil.Uint64) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := api.GetKeyUsage(ctx, common.Hash{1}, &h)
				done <- err
			}()
			return done
		}
		first := query(t.Context(), 1)
		<-reader.started
		queued, cancel := context.WithCancel(t.Context())
		second := query(queued, 2)
		synctest.Wait()
		if readers.Load() != 1 || len(reader.started) != 0 {
			t.Error("queued replay pinned the retiring generation")
		}
		for _, h := range []hexutil.Uint64{7, 8} {
			if err := <-query(t.Context(), h); err != nil {
				t.Fatal("recent state waited behind distant replay", err)
			}
		}
		cancel()
		if err := <-second; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if generation.TryLock() {
			generation.Unlock()
			t.Fatal("writer passed an active reader")
		}
		close(reader.finish)
		if err := <-first; err == nil {
			t.Fatal("history error lost")
		}
		if !generation.TryLock() {
			t.Fatal("writer failed to drain readers")
		}
		generation.Unlock()
		if err := <-query(t.Context(), 2); err == nil || readers.Load() != 0 {
			t.Fatal("error or cancellation leaked state", err)
		}
	})
}

func TestCancelWhileAcquiringState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		waiting := make(chan struct{}, 1)
		release := make(chan struct{})
		api := newNativeAPI(nil, func(ctx context.Context) (InstalledView, func(), error) {
			waiting <- struct{}{}
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-release:
				return nil, nil, errors.New("unexpected state acquisition")
			}
		})
		// The second request must reach state acquisition with the first
		// one cancelled, while the generation writer is still active.
		for range 2 {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				_, err := api.GetSystemCalls(ctx, 1)
				done <- err
			}()
			synctest.Wait()
			select {
			case <-waiting:
			default:
				cancel()
				t.Fatal("cancelled reader retained the replay slot")
			}
			cancel()
			synctest.Wait()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			default:
				close(release)
				t.Fatal("cancelled reader waited for generation change")
			}
		}
	})
}
