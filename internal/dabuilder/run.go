package dabuilder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"golang.org/x/sync/errgroup"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/protocol"
)

type commitSource struct {
	capacity *Capacity
	url      string
	schedule protocol.Schedule
}

func (s commitSource) material(ctx context.Context, height uint64, query string, limit int) ([]byte, error) {
	u := fmt.Sprintf("%s/committed/%d?form=%s", strings.TrimRight(s.url, "/"), height, query)
	for {
		raw, err := prepared.ReadObject(ctx, u, limit)
		// The record is already installed. Unlike a future height, a missing
		// input needs a different source or operator repair.
		if errors.Is(err, prepared.ErrObjectNotFound) {
			return nil, fmt.Errorf("missing committed input at H%d (HTTP 404), restore it or use an Archive", height)
		}
		if errors.Is(err, prepared.ErrHistoryGone) {
			return nil, fmt.Errorf("material at H%d: %w, use an Archive", height, err)
		}
		if !prepared.TemporarilyUnavailable(err) {
			return raw, err
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-time.After(time.Second):
		}
	}
}

func (s commitSource) opening(ctx context.Context, parent protocol.Head) (genesis.PublishedOpening, error) {
	var entry struct {
		Head    protocol.Head
		Opening genesis.PublishedOpening
	}
	// 256 siblings plus a bitmap, hex encoded, and a complete Head.
	raw, err := s.material(ctx, parent.H, "opening", 32<<10)
	if err != nil {
		return genesis.PublishedOpening{}, err
	}
	if err = json.Unmarshal(raw, &entry); err != nil {
		return genesis.PublishedOpening{}, err
	}
	if entry.Head != parent {
		return genesis.PublishedOpening{}, errors.New("opening parent differs from selected commit")
	}
	return entry.Opening, nil
}

func (s commitSource) anchor(ctx context.Context, h uint64, plan common.Hash) ([]byte, error) {
	return s.material(ctx, h, "anchor&plan="+plan.Hex(), genesis.AnchorSSZBytes)
}

func (s commitSource) read(ctx context.Context, height uint64) (protocol.Head, []byte, error) {
	return s.readCommit(ctx, height, false)
}

func (s commitSource) readCommit(ctx context.Context, height uint64, headerOnly bool) (protocol.Head, []byte, error) {
	u := fmt.Sprintf("%s/committed/%d", strings.TrimRight(s.url, "/"), height)
	if headerOnly {
		u += "?form=header"
	}
	b, err := prepared.ReadObject(ctx, u, 2*protocol.MaxRecordBytes)
	if err != nil {
		return protocol.Head{}, nil, err
	}
	var entry struct {
		Head            protocol.Head
		Record          []byte
		ExecutionHeader *types.Header
		ResultHeader    *protocol.ResultHeader
	}
	if err = json.Unmarshal(b, &entry); err != nil {
		return protocol.Head{}, nil, err
	}
	if entry.Head.H != height {
		return protocol.Head{}, nil, errors.New("wrong source height")
	}
	if height != 0 {
		h := entry.ResultHeader
		if !headerOnly || h == nil {
			r, err := protocol.DecodeRecord(entry.Record)
			if err != nil {
				return protocol.Head{}, nil, err
			}
			h = &r.Header
		}
		root, err := protocol.HashTreeRoot(h)
		if err != nil {
			return protocol.Head{}, nil, err
		}
		el := entry.ExecutionHeader
		if el == nil {
			return protocol.Head{}, nil, fmt.Errorf("%w: committed execution header", prepared.ErrNotAvailable)
		}
		if el.Number == nil || !el.Number.IsUint64() || el.Hash() != h.ExecutionHash {
			return protocol.Head{}, nil, errors.New("invalid committed execution header")
		}
		expected := protocol.Head{H: h.Height, E: el.Number.Uint64(), Time: h.Time, BlockID: common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root))), ConsensusRoot: h.ConsensusRoot, ExecutionHash: h.ExecutionHash, ExecutionRoot: el.Root}
		if entry.Head != expected {
			return protocol.Head{}, nil, errors.New("record differs from installed source commit")
		}
	}
	return entry.Head, entry.Record, nil
}

func (s commitSource) installedHead(ctx context.Context, h uint64) (protocol.Head, error) {
	head, _, err := s.readCommit(ctx, h, true)
	return head, err
}

func (s commitSource) installed(ctx context.Context) func(uint64) (protocol.Head, error) {
	return func(h uint64) (protocol.Head, error) {
		return s.installedHead(ctx, h)
	}
}

func (s commitSource) verifyGenesis(ctx context.Context, img *genesis.Image) error {
	anchor, _, err := s.read(ctx, 0)
	if err != nil {
		return err
	}
	g := img.Commitments
	if anchor.E != img.Execution.Number || anchor.BlockID != g.GenesisBlockID || anchor.ConsensusRoot != g.ConsensusStateRoot || anchor.ExecutionRoot != g.ExecutionStateRoot || anchor.ExecutionHash != g.ExecutionBlockHash || anchor.Time != img.Execution.Timestamp {
		return errors.New("source genesis mismatch")
	}
	return nil
}

// The collector records the first missing frozen boundary. The parent
// watcher can also check it while a signed read is blocked.
type collectionSource struct {
	commitSource
	missing atomic.Uint64
}

var errTailInstalled = errors.New("frozen tail installed")

const readRetryInterval = time.Second

func (s commitSource) collection() *collectionSource {
	return &collectionSource{commitSource: s}
}

func (s *collectionSource) probe(ctx context.Context, height uint64) (protocol.Head, error) {
	for {
		head, err := s.installedHead(ctx, height)
		// Only a future height allows a shorter collection. An outage
		// says nothing about whether the original Batch can be reused.
		if errors.Is(err, prepared.ErrObjectNotFound) {
			if h := s.missing.Load(); h == 0 || height < h {
				s.missing.Store(height)
			}
			return protocol.Head{}, nil
		}
		if !prepared.TemporarilyUnavailable(err) {
			return head, err
		}
		select {
		case <-ctx.Done():
			return protocol.Head{}, context.Cause(ctx)
		case <-time.After(readRetryInterval):
		}
	}
}

// A readable header only wakes the collector. The next iteration checks
// the settlement parent and verifies the complete task and durable prefix.
func (s *collectionSource) checkTail(ctx context.Context) error {
	h := s.missing.Load()
	if h == 0 {
		return nil
	}
	check, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	_, err := s.installedHead(check, h)
	if err == nil {
		return errTailInstalled
	}
	if prepared.TemporarilyUnavailable(err) {
		return nil
	}
	return err
}

func (s *collectionSource) next(ctx context.Context, height uint64) ([]byte, error) {
	// Once retired, only retry the pending header. Without a frozen
	// candidate this height needs a signed source from an Archive.
	retired := false
	for {
		probeTail := retired
		if !retired && (s.capacity == nil || s.capacity.space()) {
			_, raw, err := s.read(ctx, height)
			switch {
			case errors.Is(err, prepared.ErrHistoryGone):
				if s.missing.Load() == 0 {
					return nil, fmt.Errorf("signed record at H%d: %w, use an Archive", height, err)
				}
				retired = true
			case !prepared.TemporarilyUnavailable(err):
				return raw, err
			}
			// Proof catch-up can turn a 404 into a 503 or 410 between
			// parent polls. Check now, within the record's deadline.
			probeTail = !errors.Is(err, prepared.ErrObjectNotFound)
		}
		if probeTail {
			if err := s.checkTail(ctx); err != nil {
				return nil, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-time.After(readRetryInterval):
		}
	}
}

type Capacity struct {
	MinFreeBytes      uint64
	MaxPendingBatches int
	dir               string
	last              time.Time
	paused            bool
	live              *prepared.Live
}

// An outstanding deadline belongs only to the original collection. After
// reparenting, resumeCollection may start a different Batch.
func (c *Capacity) canCollect(head, parent protocol.Head, deadline time.Time) bool {
	if !deadline.IsZero() && parent == head {
		return true
	}
	return c.canStart()
}

func (c *Capacity) canStart() bool {
	return c.space() && (c.MaxPendingBatches == 0 || c.live.Pending() < c.MaxPendingBatches)
}

func (c *Capacity) space() bool {
	var stat syscall.Statfs_t
	var free uint64
	err := syscall.Statfs(c.dir, &stat)
	if err == nil && stat.Bsize > 0 {
		free = uint64(stat.Bavail) * uint64(stat.Bsize)
		c.last = time.Now()
	}
	ok := free > c.MinFreeBytes
	if c.paused != !ok {
		log.Printf("builder free=%d minimum=%d paused=%t last_success=%v error=%v", free, c.MinFreeBytes, !ok, c.last, err)
	}
	if c.live != nil {
		c.live.Capacity(free, c.MinFreeBytes, c.last, !ok, c.MaxPendingBatches)
	}
	c.paused = !ok
	return ok
}

func RunWorkers(parent context.Context, dir, source, node, route, addr, proverTokenFile string, duration time.Duration, output io.Writer, limits Capacity, publish func(context.Context, *prepared.Live) error) (result error) {
	if duration <= 0 {
		return errors.New("positive duration required")
	}
	limits.dir = dir
	if dir == "" || node == "" {
		return errors.New("archive and node required")
	}
	img, err := genesis.BuildApproved(source, "contracts/out")
	if err != nil {
		return err
	}
	src := commitSource{capacity: &limits, url: node, schedule: img.Schedule}
	a, err := da.OpenArchive(dir, false)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, a.Close()) }()
	configured, err := jsonfile.Read[struct{ Network, Instance common.Hash }](route)
	if err != nil {
		return err
	}
	if configured.Network != img.NetworkInstanceID() || configured.Instance == (common.Hash{}) {
		return errors.New("unexpected settlement deployment")
	}
	if _, err = a.BoundTo(configured.Network); err != nil {
		return err
	}
	live := prepared.NewLive(a)
	if publish != nil {
		live.ExpectPublisher()
	}
	limits.live = live
	workers, ctx := errgroup.WithContext(parent)
	start := func(name string, run func() error) {
		workers.Go(func() error {
			err := run()
			live.Stop(name)
			if ctx.Err() != nil && (err == nil || errors.Is(err, context.Canceled)) {
				return nil
			}
			live.Invalidate()
			if err == nil {
				err = errors.New("unexpected worker exit")
			}
			return fmt.Errorf("%s: %w", name, err)
		})
	}
	start("API", func() error { return prepared.ServeOnline(ctx, a, addr, proverTokenFile, output, live) })
	if publish != nil {
		start("Publisher", func() error { return publish(ctx, live) })
	}
	start("Builder", func() error {
		defer live.Invalidate()
		return src.followCollections(ctx, a, img, duration, route, live)
	})
	return workers.Wait()
}

const pollInterval = 5 * time.Second
const probeTimeout = 5 * time.Second

// The Builder owns the full installed heads. Only the projected anchor and
// verified boundaries cross the Prepared API.
type buildCursor struct {
	installed      func(context.Context, uint64) (protocol.Head, error)
	schedule       protocol.Schedule
	archive        *da.Archive
	live           *prepared.Live
	route          func(context.Context) (prepared.Cursor, protocol.Head, error)
	start          prepared.Cursor
	accepted, head protocol.Head
}

func (b *buildCursor) read(ctx context.Context) (prepared.Cursor, protocol.Head, error) {
	check, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cursor, h, err := b.route(check)
	return cursor, h, errors.Join(err, check.Err())
}

func (b *buildCursor) recheck(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	c, h, err := b.route(ctx)
	if err != nil {
		return err
	}
	c.Version = b.start.Version
	if c != b.start || h != b.accepted {
		return prepared.ErrChanged
	}
	end, err := b.installed(ctx, b.head.H)
	if err != nil {
		return err
	}
	if end != b.head {
		return prepared.ErrChanged
	}
	return ctx.Err()
}

func (b *buildCursor) refresh(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			b.live.Invalidate()
		}
	}()
	b.start, b.accepted, err = b.read(ctx)
	if err != nil {
		return err
	}
	b.start.Version, _ = b.live.Resume(b.start)
	if b.start.Version == "" {
		b.live.Rebuild()
		b.head = b.accepted
	}
	installed := func(h uint64) (protocol.Head, error) {
		check, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		v, e := b.installed(check, h)
		// A missing candidate tail ends coverage at the last verified Batch.
		// The starting head itself must still be installed.
		if h > b.head.H && errors.Is(e, prepared.ErrObjectNotFound) {
			return protocol.Head{}, check.Err()
		}
		return v, errors.Join(e, check.Err())
	}
	var refs []prepared.Ref
	b.head, err = b.archive.WalkCovered(b.head, b.start.Target, b.schedule, installed, func(p da.Prepared, _ protocol.Head) { refs = append(refs, prepared.Reference(p)) })
	if err != nil {
		// Recheck from Accepted before treating a changed cached tip as fatal.
		if b.start.Version != "" {
			return errors.Join(prepared.ErrNotAvailable, err)
		}
		return err
	}
	if len(refs) > 0 {
		if err = b.recheck(ctx); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err = b.live.Extend(b.start, refs, time.Now().Add(pollInterval+probeTimeout)); err != nil {
		return err
	}
	b.start.Version, _ = b.live.Resume(b.start)
	return nil
}

func (b *buildCursor) probe(ctx context.Context) (da.SettlementTarget, protocol.Head, error) {
	err := b.recheck(ctx)
	if ctx.Err() != nil {
		return b.start.Target, b.accepted, context.Cause(ctx)
	}
	if err == nil {
		err = b.live.Extend(b.start, nil, time.Now().Add(pollInterval+probeTimeout))
	}
	if err == nil {
		return b.start.Target, b.accepted, nil
	}
	b.live.Invalidate()
	if prepared.TemporarilyUnavailable(err) || errors.Is(err, prepared.ErrChanged) {
		// A different target interrupts Collect without losing its durable timer.
		return da.SettlementTarget{}, protocol.Head{}, nil
	}
	return da.SettlementTarget{}, protocol.Head{}, err
}

func (s commitSource) followCollections(ctx context.Context, a *da.Archive, img *genesis.Image, duration time.Duration, route string, live *prepared.Live) error {
	b := buildCursor{installed: s.installedHead, schedule: s.schedule, archive: a, live: live, route: func(check context.Context) (prepared.Cursor, protocol.Head, error) {
		if err := s.verifyGenesis(check, img); err != nil {
			return prepared.Cursor{}, protocol.Head{}, err
		}
		return settlementRoute(check, route, img, a, s.installed(check))
	}}
	for ctx.Err() == nil {
		deadline, parent, err := a.SealExpiredCollection(ctx, s.schedule)
		if err == nil {
			var ready bool
			ready, err = probeCollection(ctx, deadline, b.refresh)
			if err == nil && !ready {
				continue
			}
		}
		if err == nil {
			if !s.capacity.canCollect(b.head, parent, deadline) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Second):
					continue
				}
			}
			err = collectWhileCurrent(ctx, a, s, duration, b.head, b.start.Target, b.accepted, b.probe)
		}
		if errors.Is(err, syscall.ENOSPC) {
			log.Printf("Builder archive full: %v", err)
			live.Invalidate()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
				continue
			}
		}
		if err != nil {
			return err
		}
	}
	return context.Cause(ctx)
}

// Bound upstream reads and the retry wait by the persisted local sealing deadline.
func probeCollection(ctx context.Context, deadline time.Time, probe func(context.Context) error) (bool, error) {
	check := ctx
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		check, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	err := probe(check)
	if prepared.TemporarilyUnavailable(err) || errors.Is(err, prepared.ErrChanged) {
		select {
		case <-check.Done():
		case <-time.After(time.Second):
		}
		return false, context.Cause(ctx)
	}
	if errors.Is(check.Err(), context.DeadlineExceeded) && (err == nil || errors.Is(err, context.DeadlineExceeded)) {
		return false, context.Cause(ctx)
	}
	return err == nil, err
}

func collectWhileCurrent(ctx context.Context, a *da.Archive, src commitSource, duration time.Duration, head protocol.Head, target da.SettlementTarget, accepted protocol.Head, routeHead func(context.Context) (da.SettlementTarget, protocol.Head, error)) error {
	// A changed parent invalidates the collecting path even while the
	// source is idle. Stable views leave its original timer running.
	collecting, stop := context.WithCancelCause(ctx)
	changed := errors.New("settlement parent changed")
	watched := make(chan struct{})
	source := src.collection()
	current := func(ctx context.Context) (da.SettlementTarget, protocol.Head, error) {
		next, parent, err := routeHead(ctx)
		if err == nil && next == target && parent == accepted {
			err = source.checkTail(ctx)
		}
		return next, parent, err
	}
	deadlines := make(chan time.Time, 1)
	go watchParent(collecting, stop, watched, changed, target, accepted, current, deadlines)
	// Only the archive knows when the first record became durable. Its read
	// context carries that same deadline on restart, regardless of duration.
	var notified time.Time
	load := func(request context.Context, h uint64) ([]byte, error) {
		if end, ok := request.Deadline(); ok && source.missing.Load() != 0 && !end.Equal(notified) {
			select {
			case deadlines <- end:
				notified = end
			case <-request.Done():
				return nil, context.Cause(request)
			}
		}
		return source.next(request, h)
	}
	policy := da.CollectionPolicy{Opening: src.opening, Anchor: src.anchor, Through: math.MaxUint64, MaxWait: duration, Compress: true, InstalledHead: source.probe}
	// Waiting for a record, opening or UPDATE reserves no capacity. Avoid
	// requesting more material when already paused, then recheck at admission.
	paused := errors.New("collection paused")
	policy.CheckCapacity = func(request context.Context, first bool) error {
		if src.capacity == nil {
			return context.Cause(request)
		}
		if first {
			if !src.capacity.canStart() {
				return paused
			}
		} else {
			// Backlog cannot displace an existing collection. Keep the
			// fetched record out of the encoder until space is available.
			for !src.capacity.space() {
				select {
				case <-request.Done():
					return context.Cause(request)
				case <-time.After(readRetryInterval):
				}
			}
		}
		return context.Cause(request)
	}
	_, err := a.Collect(collecting, head, target, src.schedule, policy, load)
	stop(nil)
	<-watched
	if cause := context.Cause(collecting); !errors.Is(cause, context.Canceled) {
		err = cause
	}
	if errors.Is(err, changed) || errors.Is(err, errTailInstalled) || errors.Is(err, paused) {
		return nil
	}
	return err
}

func watchParent(collecting context.Context, stop context.CancelCauseFunc, watched chan struct{}, changed error, target da.SettlementTarget, accepted protocol.Head, routeHead func(context.Context) (da.SettlementTarget, protocol.Head, error), deadlines <-chan time.Time) {
	defer close(watched)
	nextPoll := time.Now().Add(pollInterval)
	var deadline time.Time
	for {
		select {
		case <-collecting.Done():
			return
		case deadline = <-deadlines:
			// Leave time for reuse without postponing a parent check that
			// is already due sooner.
			now := time.Now()
			if midway := now.Add(deadline.Sub(now) / 2); midway.Before(nextPoll) {
				nextPoll = midway
			}
			continue
		case <-time.After(time.Until(nextPoll)):
		}
		// Keep the normal cadence on long collections. Bound retries in the
		// last window to the same one-second cadence as signed reads.
		check, cancel := collecting, func() {}
		delay := pollInterval
		if !deadline.IsZero() {
			left := time.Until(deadline)
			if left <= 0 {
				return
			}
			check, cancel = context.WithDeadline(collecting, deadline)
			delay = min(delay, max(readRetryInterval, left/2))
		}
		nextPoll = time.Now().Add(delay)
		newTarget, next, err := routeHead(check)
		expired := check.Err() != nil
		cancel()
		if expired {
			return
		}
		if prepared.TemporarilyUnavailable(err) {
			continue
		}
		if err != nil {
			stop(err)
			return
		}
		if newTarget != target || next != accepted {
			stop(changed)
			return
		}
	}
}
