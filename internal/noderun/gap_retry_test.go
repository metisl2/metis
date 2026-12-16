package noderun

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/metisl2/metis/p2p"
)

func TestGapRetry(t *testing.T) {
	t.Run("B1", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			q := newSyncSchedule()
			target := syncTarget{connection: "a"}
			target.local.H, target.remote.H = 100, 105
			q.record("peer", target, true)
			a := q.attempts["peer"]
			a.paths = []pathCheck{{sample: p2p.ProgressPath{Connection: "b"}}}
			q.attempts["peer"] = a
			for h := uint64(106); h <= 120; h++ {
				target.remote.H = h
				if h == 112 {
					target.connection = "b"
				}
				if due, _ := q.due("peer", target); due || q.attempts["peer"].next != a.next {
					t.Fatal("early retry", h)
				}
			}
			<-q.retry()
			if due, _ := q.due("peer", target); !due || !time.Now().Equal(a.next) {
				t.Fatal("lost retry")
			}
			t.Log("fixed retry", a.next)
			target.local.H, target.remote.H = 120, 100
			path := p2p.ProgressPath{Connection: target.connection, Head: target.remote}
			publication := publicationAttempt{path: path, local: target.local, gapRetry: q.backoff(gapRetry{})}
			target.local.H++
			if publication.due(path, target.local) {
				t.Fatal("new local tip advanced publication retry")
			}
			target.remote.H++
			path.Head = target.remote
			if !publication.due(path, target.local) {
				t.Fatal("publication progress ignored")
			}
		})
	})
	t.Run("new parent preserves publication retry", func(t *testing.T) {
		q := newSyncSchedule()
		var target syncTarget
		target.local.H, target.remote.H = 2, 4
		publication := publicationAttempt{local: target.local, gapRetry: q.backoff(gapRetry{})}
		q.attempts["peer"] = syncAttempt{
			target: target, publication: publication, gapRetry: q.backoff(gapRetry{}),
			paths: []pathCheck{{sample: p2p.ProgressPath{Head: target.remote}, failed: true}},
		}
		target.local.H++
		q.invalidateStaleDownloads(target.local)
		a := q.attempts["peer"]
		if a.publication != publication || len(a.paths) != 0 || a.delay != 0 || a.next.IsZero() || time.Now().Before(a.next) {
			t.Fatal("expected immediate download with unchanged publication deadline")
		}
	})
	t.Run("B2", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for _, upper := range []bool{true, false} {
				q := newSyncSchedule()
				q.sample = func(base time.Duration) time.Duration {
					lo, hi := retryBounds(base)
					if upper {
						return hi
					}
					return lo
				}
				target := syncTarget{connection: "peer"}
				target.local.H, target.remote.H = 100, 120
				for i, ms := range []int{250, 500, 1000, 2000, 4000, 4000, 250} {
					if i == 6 {
						target.local.H++
					}
					start := time.Now()
					q.record("peer", target, true)
					<-q.retry()
					want := ms * 4 / 5
					if upper {
						want = min(ms*6/5, 4000)
					}
					if time.Since(start) != time.Duration(want)*time.Millisecond {
						t.Fatal(i, upper, time.Since(start))
					}
				}
			}
		})
	})
	t.Run("B3", func(t *testing.T) {
		q := newSyncSchedule()
		target := syncTarget{connection: "peer"}
		target.remote.H = 2
		q.record("peer", target, true)
		if due, _ := q.due("other", target); !due {
			t.Fatal("healthy source blocked")
		}
		target.connection = "new"
		if due, _ := q.due("peer", target); !due {
			t.Fatal("new connection blocked")
		}
		delete(q.attempts, "peer")
		if q.retry() != nil {
			t.Fatal("orphan retry")
		}
	})
	for _, name := range []string{"B4", "B5"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newSyncSchedule()
				target := syncTarget{connection: "peer", publish: true}
				target.remote.H = 1
				q.record("a", target, true)
				initial := q.attempts["a"].next
				time.Sleep(50 * time.Millisecond)
				if name == "B4" {
					target.remote.ExecutionRoot[0]++
				} else {
					target.remote.H++
				}
				if due, _ := q.due("a", target); !due {
					t.Fatal("production check delayed")
				}
				q.record("a", target, true)
				if due, _ := q.due("a", target); due || q.attempts["a"].next != initial {
					t.Fatal("ordinary retry displaced")
				}
				<-q.retry()
				if due, _ := q.due("a", target); !due || !time.Now().Equal(initial) {
					t.Fatal("lost ordinary retry")
				}
			})
		})
	}
}
