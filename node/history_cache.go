package node

import (
	"context"
	"errors"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"

	"github.com/metisl2/metis/internal/publication"
)

type evidenceKind uint8

const (
	signatureEvidence evidenceKind = iota
	certificateEvidence
	publicationEvidence
	endpointEvidence

	// Bound both retained metadata and concurrent full-range disk readers.
	cachedIntervals = 64
	rangeReaders    = 4
)

type evidenceKey struct {
	kind evidenceKind
	id   common.Hash
}

// A generation owns its own cache. Entries certify either an L1
// endpoint or a complete interval. Neither grants replay permission.
type historyCache struct {
	mu    sync.Mutex
	ready *lru.Cache[evidenceKey, retainedRange]
	runs  map[evidenceKey]*verification
	slots chan struct{}
	// A range reader can wait for a certificate. Its verifier must not
	// queue behind readers waiting for this same endpoint.
	endpointSlots chan struct{}
	registrations publication.RegistrationCache
	epoch         uint64
	writes        func() uint64
	last          uint64
}

type verification struct {
	done   chan struct{}
	result retainedRange
	err    error
}

func newHistoryCache(writes func() uint64) *historyCache {
	c := &historyCache{
		ready:         lru.NewCache[evidenceKey, retainedRange](cachedIntervals),
		runs:          make(map[evidenceKey]*verification),
		slots:         make(chan struct{}, rangeReaders),
		endpointSlots: make(chan struct{}, rangeReaders),
		writes:        writes,
	}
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
	slots := c.slots
	if key.kind == endpointEvidence {
		slots = c.endpointSlots
	}
	select {
	case slots <- struct{}{}:
		if job.err = ctx.Err(); job.err == nil {
			job.result, job.err = open()
		}
		<-slots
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

// nativeCertificate establishes only the immutable L1 fact. Neither a
// local endpoint match nor replay permission is implied. Keep the ordered
// manifests for a later range check but discard the proof material.
func (v *History) nativeCertificate(ctx context.Context, id common.Hash) (*finalizedRangeEvidence, error) {
	cache := v.authentication
	r, err := cache.verify(ctx, evidenceKey{endpointEvidence, id}, func() (retainedRange, error) {
		f, err := readFinalizedCertificate(v.cl, v.image.NetworkInstanceID(), id)
		if err != nil {
			return retainedRange{}, err
		}
		if _, err := cache.registrations.CheckRecord(ctx, f.Opening, v.image, f.Route, f.Record); err != nil {
			return retainedRange{}, err
		}
		f.Opening = &publication.NativeOpening{Route: f.Opening.Route}
		return retainedRange{id: id, certificate: &f}, nil
	})
	return r.certificate, err
}
