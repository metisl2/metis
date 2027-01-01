package node

import (
	"context"
	"errors"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
)

type evidenceKind uint8

const (
	signatureEvidence evidenceKind = iota
	certificateEvidence
	publicationEvidence

	// Bound both retained metadata and concurrent full-range disk readers.
	cachedIntervals = 64
	rangeReaders    = 4
)

type evidenceKey struct {
	kind evidenceKind
	id   common.Hash
}

// A generation owns its own cache. A successful entry certifies the range
// commitments only. Row bindings and permissions are checked on each use.
type historyCache struct {
	mu     sync.Mutex
	ready  *lru.Cache[evidenceKey, retainedRange]
	runs   map[evidenceKey]*verification
	slots  chan struct{}
	epoch  uint64
	writes func() uint64
	last   uint64
}

type verification struct {
	done   chan struct{}
	result retainedRange
	err    error
}

func newHistoryCache(writes func() uint64) *historyCache {
	c := &historyCache{ready: lru.NewCache[evidenceKey, retainedRange](cachedIntervals), runs: make(map[evidenceKey]*verification), slots: make(chan struct{}, rangeReaders), writes: writes}
	c.last = writes()
	return c
}

func (c *historyCache) invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reset(c.writes())
}

func (c *historyCache) reset(writes uint64) {
	c.epoch++
	c.ready.Purge()
	clear(c.runs)
	c.last = writes
}

// Only a verified append can carry previous immutable evidence forward.
// An intervening repair, replacement or custody change forces fresh checks.
func (c *historyCache) appended(before uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == before {
		c.last = c.writes()
	}
}

func (c *historyCache) generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current()
}

func (c *historyCache) current() uint64 {
	if writes := c.writes(); writes != c.last {
		c.reset(writes)
	}
	return c.epoch
}

var errHistoryChanged = errors.New("installed history changed during authentication")

// Run in the owner's goroutine so a canceled request cannot outlive its
// pinned store. Waiters retry after owner cancellation with their own context.
func (c *historyCache) verify(ctx context.Context, key evidenceKey, open func() (retainedRange, error)) (retainedRange, error) {
	if c == nil {
		return open()
	}
	for {
		if err := ctx.Err(); err != nil {
			return retainedRange{}, err
		}
		c.mu.Lock()
		epoch := c.current()
		if r, ok := c.ready.Get(key); ok {
			c.mu.Unlock()
			return r, nil
		}
		if run := c.runs[key]; run != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return retainedRange{}, ctx.Err()
			case <-run.done:
				if errors.Is(run.err, context.Canceled) || errors.Is(run.err, context.DeadlineExceeded) {
					continue
				}
				if err := ctx.Err(); err != nil {
					return retainedRange{}, err
				}
				if run.err == nil && epoch != c.generation() {
					return retainedRange{}, errHistoryChanged
				}
				return run.result, run.err
			}
		}
		job := &verification{done: make(chan struct{})}
		c.runs[key] = job
		c.mu.Unlock()
		return c.run(ctx, key, epoch, job, open)
	}
}

func (c *historyCache) run(ctx context.Context, key evidenceKey, epoch uint64, job *verification, open func() (retainedRange, error)) (retainedRange, error) {
	select {
	case c.slots <- struct{}{}:
		if job.err = ctx.Err(); job.err == nil {
			job.result, job.err = open()
		}
		<-c.slots
	case <-ctx.Done():
		job.err = ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runs[key] == job {
		delete(c.runs, key)
	}
	if job.err == nil {
		job.err = ctx.Err()
	}
	if job.err == nil && (epoch != c.epoch || c.last != c.writes()) {
		job.err = errHistoryChanged
	}
	if job.err == nil {
		c.ready.Add(key, job.result)
	}
	close(job.done)
	return job.result, job.err
}

func (n *History) authenticateRecovery(ctx context.Context, r recoveryRange) error {
	_, err := n.authentication.verify(ctx, evidenceKey{publicationEvidence, r.id}, func() (retainedRange, error) {
		return retainedRange{start: r.start, end: r.end, id: r.id}, n.checkRecoveryRange(ctx, r)
	})
	return err
}
