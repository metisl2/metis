package l1sync

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
)

// PollDA owns the publication index. No network operation holds a history
// generation pin, the settlement publication mutex or the node coordinator.
func (s *Sync) PollDA(ctx context.Context) error {
	d := &s.da
	if d.index == nil {
		if err := s.restoreDA(); err != nil {
			d.failure(ctx, daIndexError, err)
			return nil
		}
	}
	anchor, err := s.finalizedAnchor()
	if err != nil {
		if !errors.Is(err, l1source.ErrReferencePending) {
			d.failure(ctx, daScanError, err)
		}
		anchor = l1source.Anchor{}
	}
	return s.advanceDA(ctx, anchor, time.Now)
}

func (s *Sync) advanceDA(ctx context.Context, anchor l1source.Anchor, clock func() time.Time) error {
	d := &s.da
	x := d.index
	// The authenticated tip can advance while local history or a durable
	// write is unavailable. Only the scan cursor depends on that work.
	if anchor.Number != 0 {
		d.status.Target, d.status.TargetHash = anchor.Number, anchor.Execution
	}
	// Complete interrupted writes and publication before making any
	// further L1 reads or using a newer prefix to discard work.
	if x.writePending || x.publishPending {
		s.flushDA(ctx, 0)
		return nil
	}
	previous, work := x.prefix, x.work
	local, start, err := s.daBase()
	if err != nil {
		d.failure(ctx, daHistoryError, err)
		return nil
	}
	checked := false
	if anchor.Number != 0 {
		target := publication.Point{Number: anchor.Number, Hash: anchor.Execution}
		checked = s.scanDA(ctx, start, target, false, clock)
		now := clock()
		if local > x.prefix.Head.H && d.stalledSince.IsZero() {
			d.stalledSince = now
		}
		if x.work.Repair.Target.Number != 0 || x.missing > 0 || x.matched > 0 || d.stalled(now) {
			checked = s.scanDA(ctx, start, target, true, clock) || checked
		}
		if anchor.Number >= x.work.Scan.Through && anchor.Number >= s.route.FromBlock {
			checked = s.proveDA(ctx, anchor, clock) || checked
		}
	}
	matched := s.matchDA(ctx, local)
	if matched || previous != x.prefix {
		x.merge()
	}
	if ctx.Err() != nil {
		d.index = nil // discard the interrupted turn, including its cursors
		return ctx.Err()
	}
	if x.prefix != previous {
		d.stalledSince, d.repairRetry, d.repairPrimary = time.Time{}, backoff{}, false
		x.work.Repair = daScan{}
	}
	x.writePending = x.reset || len(x.dirty) > 0 || work != x.work || x.prefix != previous
	var success int64
	if checked {
		success = clock().Unix()
	}
	s.flushDA(ctx, success)
	return nil
}

func (s *Sync) flushDA(ctx context.Context, success int64) {
	d := &s.da
	if d.index.writePending {
		if err := s.commitDA(); err != nil {
			d.failure(ctx, daIndexError, err)
			return
		}
	}
	if success != 0 {
		d.status.LastSuccess = success
	}
	before := d.status
	if err := s.publishDA(); err != nil {
		d.failure(ctx, daHistoryError, err)
	}
	if before.Pending != d.status.Pending || before.Matched != d.status.Matched {
		x := d.index
		telemetry.Log(ctx, slog.LevelInfo, "DA publication backlog changed",
			"committed_height", x.prefix.Head.H, "pending", d.status.Pending, "missing_registration", x.missing,
			"history_queue", len(x.history), "matched_after_gap", d.status.Matched)
	}
}

func (s *Sync) daBase() (uint64, uint64, error) {
	h, release := s.openHistory()
	defer release()
	floor, id, err := h.DAFloor()
	if err != nil {
		return 0, 0, err
	}
	x := s.da.index
	base := x.prefix.Head
	if floor != nil && floor.H > base.H {
		base = *floor
	}
	start := s.route.FromBlock
	if base.H != 0 && base.BlockID == s.da.scanBase {
		start = max(start, s.da.scanFrom)
	} else if base.H != 0 {
		pub, err := h.InstalledPublication(base.H)
		if err != nil {
			return 0, 0, err
		}
		if pub == nil || pub.Head != base {
			return 0, 0, errors.New("missing DA prefix publication")
		}
		s.da.scanBase, s.da.scanFrom = base.BlockID, pub.ExecutionNumber
		start = max(start, pub.ExecutionNumber)
	}
	if base.H > x.prefix.Head.H {
		x.prefix.Head, x.prefix.AcceptedID, x.prefix.Proof = base, id, publication.Point{}
	}
	return h.Head().H, start, nil
}

func (s *Sync) matchDA(ctx context.Context, local uint64) bool {
	x := s.da.index
	matched := false
	budget := 2
	for left := min(len(x.history), 32); left > 0 && budget > 0 && ctx.Err() == nil; left-- {
		id := x.history[0]
		x.history = x.history[1:]
		c := x.pending[id]
		if c == nil {
			continue
		}
		if c.Manifest.EndHeight > local {
			x.history = append(x.history, id)
			continue
		}
		budget--
		ok, wait, err := s.matchCandidate(ctx, c)
		if err != nil {
			s.da.failure(ctx, daHistoryError, err)
		}
		switch {
		case wait || err != nil:
			x.history = append(x.history, id)
		case !ok:
			telemetry.Log(ctx, slog.LevelWarn, "Excluded DA publication differing from installed history", "batch", id)
			x.remove(id)
		default:
			c.Matched, x.dirty[id], matched = true, true, true
			x.matched++
			telemetry.Log(ctx, slog.LevelInfo, "Matched finalized DA publication", "batch", id, "start", c.Manifest.StartHeight, "end", c.Manifest.EndHeight, "l1", c.Proof.Number, "hash", c.Proof.Hash)
		}
	}
	return matched
}

func (s *Sync) matchCandidate(ctx context.Context, c *daCandidate) (match, wait bool, err error) {
	h, release := s.openHistory()
	defer release()
	r := h.Records()
	m := c.Manifest
	if m.StartHeight <= r.HistoryBaseHeight() || m.EndHeight > r.Head().H {
		return false, true, nil
	}
	parent, err := r.InstalledHeadAt(m.StartHeight - 1)
	if err != nil {
		return false, false, err
	}
	tail, err := r.InstalledHeadAt(m.EndHeight)
	if err != nil {
		return false, false, err
	}
	if parent.BlockID != m.ParentBlockID || tail.BlockID != m.LastBlockID {
		return false, false, nil
	}
	if c.Tail == tail {
		return true, false, nil
	}
	published, err := h.PublicationRoot(parent)
	if err != nil {
		return false, false, errors.Join(err, errors.New("missing installed Batch parent publication"))
	}
	match, err = m.MatchPublication(ctx, s.da.schedule, published, r.InstalledPublicReplay)
	if match {
		c.Tail = tail
	}
	return match, false, err
}

// Only whole, locally matched Batches participate. Their union can extend
// across overlaps even though acceptRange requires exact adjacency.
func (x *daIndex) merge() {
	var intervals []*daCandidate
	for _, c := range x.pending {
		if c.Matched {
			intervals = append(intervals, c)
		}
	}
	slices.SortFunc(intervals, func(a, b *daCandidate) int { return cmp.Compare(a.Manifest.StartHeight, b.Manifest.StartHeight) })
	for _, c := range intervals {
		if c.Manifest.StartHeight-1 > x.prefix.Head.H {
			break
		}
		if c.Tail.H > x.prefix.Head.H {
			x.prefix.Head, x.prefix.Proof, x.prefix.AcceptedID = c.Tail, c.Proof, common.Hash{}
		}
	}
	for id, c := range x.pending {
		if c.Manifest.EndHeight != 0 && c.Manifest.EndHeight <= x.prefix.Head.H {
			x.remove(id)
		}
	}
}
