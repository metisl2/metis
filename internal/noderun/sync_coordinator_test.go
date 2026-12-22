package noderun

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

func TestSyncCoordinator(t *testing.T) {
	t.Run("shutdown drains both replaced and active downloads", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var q syncCoordinator
			var mu sync.Mutex
			head := func() protocol.Head { return protocol.Head{H: 2} }
			started := make(chan peer.ID, 2)
			var callers sync.WaitGroup
			for _, id := range []peer.ID{"background", "urgent"} {
				callers.Go(func() {
					err := q.pull(t.Context(), &mu, head, id, head(), id == "urgent", func(ctx context.Context, step *historyStep) error {
						started <- step.from
						<-ctx.Done()
						return ctx.Err()
					})
					if !errors.Is(err, errSyncing) {
						t.Errorf("worker %s: %v", id, err)
					}
				})
				if got := <-started; got != id {
					t.Fatal(got)
				}
			}
			mu.Lock()
			q.stop()
			mu.Unlock()
			q.workers.Wait()
			callers.Wait()
			err := q.pull(t.Context(), &mu, head, "later", head(), true, nil)
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	})
	t.Run("A1", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var q syncCoordinator
			var mu sync.Mutex
			local := protocol.Head{H: 100}
			head := func() protocol.Head { return local }
			requests, installed := map[uint64]int{}, map[uint64]int{}
			targets := map[peer.ID]uint64{"a": 105, "b": 105}
			for local.H < 108 {
				parent := local
				gate := make(chan struct{})
				var wg sync.WaitGroup
				join := func(id peer.ID) {
					wg.Go(func() {
						err := q.pull(t.Context(), &mu, head, id, parent, false, func(ctx context.Context, step *historyStep) error {
							requests[parent.H+1]++
							<-gate
							mu.Lock()
							defer mu.Unlock()
							if q.active != step || local != parent {
								return errors.New("stale commit")
							}
							local.H++
							installed[local.H]++
							return nil
						})
						if err != nil && !errors.Is(err, errSyncing) {
							t.Error(err)
						}
					})
				}
				for id, h := range targets {
					if h > local.H {
						join(id)
					}
				}
				synctest.Wait()
				if local.H == 100 {
					for _, id := range []peer.ID{"c", "d"} {
						targets[id] = 108
						join(id)
					}
					synctest.Wait()
				}
				if q.active == nil || requests[parent.H+1] != 1 {
					t.Fatal(requests)
				}
				close(gate)
				wg.Wait()
				if local.H != parent.H+1 || installed[local.H] != 1 {
					t.Fatal(installed)
				}
			}
			t.Logf("requests=%v installs=%v", requests, installed)
		})
	})
	t.Run("A4", func(t *testing.T) {
		h := protocol.Head{H: 105}
		a := p2p.ProgressPath{Connection: "primary", Head: h}
		b := p2p.ProgressPath{Connection: "backup", Head: h}
		checks := []pathCheck{{sample: a, ready: true}, {sample: b, ready: true}}
		verify := func(paths []p2p.ProgressPath, want bool) {
			t.Helper()
			known, ready := checkedPaths(paths, checks, h, true)
			if (known && ready) != want {
				t.Fatalf("known=%v ready=%v", known, ready)
			}
		}
		verify([]p2p.ProgressPath{a, b}, true)
		b.Head.ExecutionRoot[0]++
		b.Revision++
		verify([]p2p.ProgressPath{a, b}, false)
		checks[1] = pathCheck{sample: b, failed: true}
		verify([]p2p.ProgressPath{a, b}, true)
		b.Connection = "replacement"
		verify([]p2p.ProgressPath{a, b}, false)
		verify([]p2p.ProgressPath{a}, true)
		verify(nil, false)
	})
	for _, name := range []string{"A2", "A3", "A5"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var q syncCoordinator
				var mu sync.Mutex
				parent := protocol.Head{H: 100}
				local := parent
				head := func() protocol.Head { return local }
				gate := make(chan struct{})
				var pulls, commits int
				invoke := func(ctx context.Context, id peer.ID, urgent bool) <-chan error {
					done := make(chan error, 1)
					go func() {
						done <- q.pull(ctx, &mu, head, id, parent, urgent, func(work context.Context, step *historyStep) error {
							pulls++
							if id == "a" {
								select {
								case <-gate:
								case <-work.Done():
									return work.Err()
								}
							}
							mu.Lock()
							defer mu.Unlock()
							if q.active != step {
								return errSyncing
							}
							commits++
							local.H++
							return nil
						})
					}()
					synctest.Wait()
					return done
				}
				first, cancel := context.WithCancel(t.Context())
				defer cancel()
				a := invoke(first, "a", false)
				switch name {
				case "A2":
					if err := <-invoke(t.Context(), "b", true); err != nil {
						t.Fatal(err)
					}
					close(gate)
					if !errors.Is(<-a, errSyncing) || pulls != 2 {
						t.Fatal("stale result")
					}
				case "A3":
					urgent, stop := context.WithCancel(t.Context())
					b := invoke(urgent, "a", true)
					stop()
					if !errors.Is(<-b, context.Canceled) {
						t.Fatal("urgent request survived cancellation")
					}
					close(gate)
					if err := <-a; err != nil || pulls != 1 {
						t.Fatal(err, pulls)
					}
				case "A5":
					b := invoke(t.Context(), "a", true)
					cancel()
					if !errors.Is(<-a, context.Canceled) {
						t.Fatal("owner cancellation")
					}
					close(gate)
					if err := <-b; err != nil || pulls != 1 {
						t.Fatal(err, pulls)
					}
				}
				if commits != 1 || local.H != 101 {
					t.Fatal(commits, local.H)
				}
				t.Logf("requests=%d commits=%d", pulls, commits)
			})
		})
	}
}
