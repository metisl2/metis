package node

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ethereum/go-ethereum/common"
)

func TestHistoryCoalescing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newHistoryCache(func() uint64 { return 0 })
		key := evidenceKey{certificateEvidence, common.Hash{1}}
		var opens atomic.Int32
		release := make(chan struct{})
		open := func() (retainedRange, error) {
			opens.Add(1)
			<-release
			return retainedRange{id: key.id, start: 1, end: 5}, nil
		}
		const readers = 100
		for range readers {
			go func() {
				r, err := c.verify(t.Context(), key, open)
				if err != nil || r.id != key.id || r.end != 5 {
					t.Errorf("shared result %+v: %v", r, err)
				}
			}()
		}
		synctest.Wait()
		if opens.Load() != 1 {
			t.Error("concurrent readers did not share a single interval check")
		}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan error, 1)
		go func() { _, err := c.verify(ctx, key, open); stopped <- err }()
		synctest.Wait()
		cancel()
		if err := <-stopped; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		close(release)
		synctest.Wait()
		if _, err := c.verify(t.Context(), key, open); err != nil || opens.Load() != 1 {
			t.Error("successful result was not reused", err)
		}
	})
}

func TestHistoryCancellationAndReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newHistoryCache(func() uint64 { return 0 })
		key := evidenceKey{signatureEvidence, common.Hash{1}}
		ctx, cancel := context.WithCancel(t.Context())
		owner := make(chan error, 1)
		go func() {
			_, err := c.verify(ctx, key, func() (retainedRange, error) {
				<-ctx.Done()
				return retainedRange{end: 1}, nil
			})
			owner <- err
		}()
		synctest.Wait()
		retry := make(chan error, 1)
		go func() {
			r, err := c.verify(t.Context(), key, func() (retainedRange, error) { return retainedRange{end: 2}, nil })
			if r.end != 2 {
				t.Error("canceled result escaped the owner")
			}
			retry <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-owner; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if err := <-retry; err != nil {
			t.Error(err)
		}
		c.invalidate()
		release := make(chan struct{})
		go func() {
			_, err := c.verify(t.Context(), key, func() (retainedRange, error) { <-release; return retainedRange{end: 3}, nil })
			owner <- err
		}()
		synctest.Wait()
		c.invalidate()
		r, err := c.verify(t.Context(), key, func() (retainedRange, error) { return retainedRange{end: 4}, nil })
		if err != nil || r.end != 4 {
			t.Error("new view joined an obsolete flight", err)
		}
		close(release)
		if err := <-owner; !errors.Is(err, errHistoryChanged) {
			t.Error("obsolete verification succeeded", err)
		}
	})
}

func TestHistoryReaderLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newHistoryCache(func() uint64 { return 0 })
		var opened atomic.Int32
		release := make(chan struct{})
		const count = cachedIntervals + 1
		for i := range count {
			go func() {
				_, err := c.verify(t.Context(), evidenceKey{publicationEvidence, common.Hash{byte(i)}}, func() (retainedRange, error) {
					opened.Add(1)
					<-release
					return retainedRange{}, nil
				})
				if err != nil {
					t.Error(err)
				}
			}()
		}
		synctest.Wait()
		if opened.Load() != rangeReaders {
			t.Errorf("active range readers %d", opened.Load())
		}
		close(release)
		synctest.Wait()
		if opened.Load() != count || c.ready.Len() != cachedIntervals {
			t.Errorf("opened %d retained %d", opened.Load(), c.ready.Len())
		}
	})
}

func TestHistoryCacheScope(t *testing.T) {
	var writes uint64
	used := func() uint64 { return writes }
	c := newHistoryCache(used)
	var calls uint64
	open := func() (retainedRange, error) { calls++; return retainedRange{end: calls}, nil }
	check := func(c *historyCache, kind evidenceKind, id byte, want uint64) {
		t.Helper()
		r, err := c.verify(t.Context(), evidenceKey{kind, common.Hash{id}}, open)
		if err != nil || r.end != want {
			t.Fatalf("opened %d want %d: %v", r.end, want, err)
		}
	}
	check(c, certificateEvidence, 1, 1)
	writes++
	c.appended(0)
	check(c, certificateEvidence, 1, 1)
	check(c, signatureEvidence, 1, 2)
	check(c, certificateEvidence, 2, 3)
	writes++ // repair before the next successor
	writes++
	c.appended(2)
	check(c, certificateEvidence, 1, 4)
	check(newHistoryCache(used), certificateEvidence, 1, 5)
}

// All range workers may need independent Accepted openings at once. No
// opening can be forced to acquire a slot held by its own caller.
func TestHistoryEndpointDependencies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newHistoryCache(func() uint64 { return 0 })
		start := make(chan struct{})
		var busy, endpoints atomic.Int32
		for i := range rangeReaders {
			go func() {
				id := common.Hash{byte(i + 1)}
				_, err := c.verify(t.Context(), evidenceKey{certificateEvidence, id}, func() (retainedRange, error) {
					busy.Add(1)
					<-start
					return c.verify(t.Context(), evidenceKey{endpointEvidence, id}, func() (retainedRange, error) {
						endpoints.Add(1)
						return retainedRange{id: id}, nil
					})
				})
				if err != nil {
					t.Error(err)
				}
			}()
		}
		synctest.Wait()
		if busy.Load() != rangeReaders {
			t.Fatal("failed to occupy every range worker")
		}
		close(start)
		synctest.Wait()
		if endpoints.Load() != rangeReaders {
			t.Fatal("range readers blocked their own endpoint checks")
		}
	})
}
