package l1sync

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
)

// Each turn reserves one window for each scanner, two proof groups and
// two whole local Batches. Even the largest legal Batch can finish in a turn.
const (
	daProofGroupsPerTurn = 2
	daProofGroup         = 16
	daStall              = time.Minute
)

type backoff struct {
	until time.Time
	delay time.Duration
}

func (b *backoff) wait(now time.Time) {
	b.delay = min(max(6*time.Second, 2*b.delay), 5*time.Minute)
	b.until = now.Add(b.delay)
}

func (s *Sync) queryDA(ctx context.Context, independentFirst bool, query func(*ethclient.Client) error) error {
	refs := [2]l1source.Reference{s.primary, s.independent}
	if independentFirst {
		refs[0], refs[1] = refs[1], refs[0]
	}
	var failures error
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		el, err := ref.OpenExecution(ctx)
		if err == nil {
			err = query(el)
			el.Close()
		}
		if err == nil {
			return nil
		}
		failures = errors.Join(failures, err)
	}
	return failures
}

func (d *daTracker) stalled(now time.Time) bool {
	return !d.stalledSince.IsZero() && now.Sub(d.stalledSince) >= daStall
}

// A gap or a stalled local head needs a full sweep. Otherwise only
// look up the registration of a single outstanding BatchID.
func (d *daTracker) startRepair(target publication.Point, now time.Time) daScan {
	cursor := daScan{Target: target}
	x := d.index
	if x.missing == 0 || x.matched > 0 || d.stalled(now) {
		return cursor
	}
	for id, c := range x.pending {
		if c.Manifest.StartHeight == 0 {
			cursor.Lookup = id
			break
		}
	}
	return cursor
}

func (s *Sync) scanDA(ctx context.Context, start uint64, target publication.Point, repair bool, clock func() time.Time) bool {
	d := &s.da
	x := d.index
	cursor, retry := &x.work.Scan, &d.scanRetry
	if repair {
		cursor, retry = &x.work.Repair, &d.repairRetry
		if cursor.Target.Number != 0 {
			if cursor.Target.Number > target.Number {
				return false
			}
			target = cursor.Target
		}
	}
	now := clock()
	if now.Before(retry.until) {
		return false
	}
	if start > target.Number {
		if repair {
			*cursor = daScan{}
		}
		return false
	}
	from := max(start, cursor.Through+1)
	if from > target.Number {
		return false
	}
	to := from + min(target.Number-from, publication.LogWindow-1)
	filter := ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from), ToBlock: new(big.Int).SetUint64(to),
		Addresses: []common.Address{s.route.Address}, Topics: [][]common.Hash{{publication.BatchRegistered, publication.DAPublished}},
	}
	if repair && cursor.Target.Number == 0 {
		*cursor = d.startRepair(target, now)
	}
	if cursor.Lookup != (common.Hash{}) {
		filter.Topics = [][]common.Hash{{publication.BatchRegistered}, {cursor.Lookup}}
	}
	var logs []types.Log
	err := s.queryDA(ctx, repair && !d.repairPrimary, func(el *ethclient.Client) error {
		return l1source.Request(ctx, func(ctx context.Context) (err error) {
			for {
				logs, err = el.FilterLogs(ctx, filter)
				if err == nil || from == to || !publication.LogQueryTooLarge(err) {
					return err
				}
				// Keep the lower bound and the original repair target fixed.
				to = from + (to-from)/2
				filter.ToBlock.SetUint64(to)
			}
		})
	})
	if err != nil {
		d.failure(ctx, daScanError, err)
		retry.wait(clock())
		return false
	}
	s.discoverWindow(ctx, logs, from, to, cursor.Lookup, repair)
	cursor.Through, cursor.Target = to, target
	if repair && to == target.Number {
		x.finishRepair(*cursor)
		// The primary may recover while the other EL silently omits a
		// window. Alternate completed rounds until coverage advances.
		d.repairPrimary = !d.repairPrimary
		*cursor = daScan{}
		retry.wait(clock())
	} else if !repair {
		*retry = backoff{}
	}
	return true
}

// Repeats may refer to registrations below the scan floor. A successful
// sweep covers only its original target and (for a lookup) the requested
// ID. Keep newer hints from concurrent forward progress and all Manifests.
func (x *daIndex) finishRepair(cursor daScan) {
	if cursor.Lookup != (common.Hash{}) {
		if c := x.pending[cursor.Lookup]; c != nil && c.Manifest.StartHeight == 0 && c.HintBlock <= cursor.Target.Number {
			x.remove(cursor.Lookup)
		}
		return
	}
	if x.missing > 0 {
		for id, c := range x.pending {
			if c.Manifest.StartHeight == 0 && c.HintBlock <= cursor.Target.Number {
				x.remove(id)
			}
		}
	}
}

func (s *Sync) discoverDA(ctx context.Context, event types.Log) {
	x := s.da.index
	id := event.Topics[1]
	c := x.pending[id]
	var m da.BatchManifest
	if event.Topics[0] == publication.BatchRegistered {
		b, err := publication.ParseRegistered(event, s.route)
		if err != nil {
			return
		}
		m = b.Manifest
		if m.EndHeight <= x.prefix.Head.H || !m.ValidPublicationRange(s.da.schedule) {
			x.remove(id)
			return
		}
	} else {
		limit := 0 // An unbound hint can only identify a registration to fetch.
		if c != nil && c.Manifest.StartHeight != 0 {
			limit = c.Manifest.BlobCount()
		}
		if _, _, err := publication.Extent(event, id, limit); err != nil {
			return
		}
	}
	if c == nil {
		c = &daCandidate{}
		x.pending[id] = c
		x.dirty[id] = true
		if m.StartHeight == 0 {
			x.missing++
			telemetry.Log(ctx, slog.LevelDebug, "DA registration missing", "batch", id)
		}
	} else if c.Manifest.StartHeight == 0 && m.StartHeight != 0 {
		x.missing--
	}
	if c.Proof.Number != 0 {
		return
	}
	if event.BlockNumber > c.HintBlock {
		c.HintBlock = event.BlockNumber
		x.dirty[id] = true
	}
	if m.StartHeight != 0 {
		c.Manifest = m
	}
	if c.Manifest.StartHeight != 0 && !c.Check {
		c.Check = true
		x.dirty[id] = true
		x.proofs = append(x.proofs, id)
	}
}

func (s *Sync) proveDA(ctx context.Context, anchor l1source.Anchor, clock func() time.Time) bool {
	x := s.da.index
	// Failed groups go to the back as individual requests. A malformed
	// opening must not keep a healthy neighbour in a failing group.
	checked := false
	left := min(len(x.proofs), daProofGroupsPerTurn*daProofGroup)
	for group := 0; group < daProofGroupsPerTurn && left > 0; group++ {
		ids, remaining := x.proofGroup(left, clock(), anchor.Number)
		left = remaining
		if len(ids) == 0 {
			break
		}
		var masks map[common.Hash]common.Hash
		err := s.queryDA(ctx, false, func(el *ethclient.Client) error {
			p, err := s.route.Proof(ctx, el, anchor.Execution, checkpoint.PublicationProofSlots(ids))
			if err != nil {
				return err
			}
			masks, err = checkpoint.VerifyPublicationsAt(anchor.State, s.route.AcceptedRoute, ids, p)
			return err
		})
		if err != nil {
			s.da.failure(ctx, daProofError, err)
		} else {
			checked = true
		}
		for _, id := range ids {
			c := x.pending[id]
			if err != nil {
				c.retry.wait(clock())
				if !c.Solo {
					c.Solo = true
					x.dirty[id] = true
				}
				x.proofs = append(x.proofs, id)
				continue
			}
			// Registration atomically sets at least one bit. A proved
			// zero at or beyond the hint excludes this candidate.
			if masks[id] == (common.Hash{}) {
				x.remove(id)
				continue
			}
			x.dirty[id] = true
			c.retry = backoff{}
			c.Check, c.Solo = false, false
			full, ok := c.Manifest.PublicationMask()
			if err := da.ValidateBitmap(c.Manifest.BlobCount(), masks[id].Big()); err != nil {
				telemetry.Log(ctx, slog.LevelWarn, "Inconsistent DA publication bitmap", "batch", id, "bitmap", masks[id], "error", err)
			} else if ok && full == masks[id] {
				c.Proof = publication.Point{Number: anchor.Number, Hash: anchor.Execution}
				x.history = append(x.history, id)
			}
			telemetry.Log(ctx, slog.LevelDebug, "Verified DA publication bitmap", "batch", id, "bitmap", masks[id], "l1", anchor.Number, "hash", anchor.Execution)
		}
	}
	return checked
}

func (x *daIndex) proofGroup(left int, now time.Time, through uint64) ([]common.Hash, int) {
	var ids []common.Hash
	for left > 0 && len(ids) < daProofGroup {
		id := x.proofs[0]
		c := x.pending[id]
		if c != nil && c.Solo && !now.Before(c.retry.until) && len(ids) > 0 {
			break
		}
		left--
		x.proofs = x.proofs[1:]
		if c == nil || !c.Check {
			continue
		}
		if c.HintBlock > through || now.Before(c.retry.until) {
			x.proofs = append(x.proofs, id)
			continue
		}
		ids = append(ids, id)
		if c.Solo {
			break
		}
	}

	return ids, left
}

func (s *Sync) discoverWindow(ctx context.Context, logs []types.Log, from, to uint64, lookup common.Hash, repair bool) {
	// Process registrations last so even reversed responses and already
	// covered IDs do not leave spurious missing preimages in this window.
	for _, topic := range []common.Hash{publication.DAPublished, publication.BatchRegistered} {
		for _, event := range logs {
			if event.Removed || event.Address != s.route.Address || event.BlockNumber < from || event.BlockNumber > to ||
				len(event.Topics) != 2 || event.Topics[0] != topic {
				continue
			}
			if lookup != (common.Hash{}) && (topic != publication.BatchRegistered || event.Topics[1] != lookup) {
				continue
			}
			// During a full rescan registrations themselves queue proofs.
			// Replaying a repeat alone must not recreate a retired lookup.
			if repair && topic == publication.DAPublished && s.da.index.pending[event.Topics[1]] == nil {
				continue
			}
			s.discoverDA(ctx, event)
		}
	}
}
