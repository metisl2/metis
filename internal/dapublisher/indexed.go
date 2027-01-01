package dapublisher

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/txmanager"
)

var errSource = errors.New("publication source mismatch")

type progress struct {
	Known               bool
	Accepted            prepared.Anchor
	Published, Prepared prepared.Boundary
	Batch               common.Hash
	Missing             []uint32
	OldestPending       *batchTimes `json:",omitempty"`
	cursor              prepared.Cursor
	evidence            *types.Header
}

// Times belong to the first gap in the selected chain. The sender's
// outstanding nonce may belong to a different Batch or an older branch.
type batchTimes struct {
	CollectionStartedAt   time.Time
	FinalizationStartedAt time.Time
	PreparedAt            time.Time
}

type selectionPlan struct {
	cursor prepared.Cursor
	ref    prepared.Ref
	mask   *big.Int
	head   *types.Header
}

func (a *account) preparedSource() prepared.Source {
	if a.source != nil {
		return a.source
	}
	return prepared.Remote(a.Prepared)
}

func (a *publicationRound) page(parent context.Context, c prepared.Cursor) (prepared.Page, error) {
	ctx, cancel := context.WithTimeout(parent, a.manager.Policy.RPCTimeout)
	defer cancel()
	p, e := a.preparedSource().Selected(ctx, c)
	if e != nil {
		return p, e
	}
	if ctx.Err() != nil {
		return p, ctx.Err()
	}
	if c.Version == "" {
		c.Version = p.Cursor.Version
	}
	if c.Version == "" || len(p.Batches) > da.MaxPreparedPage {
		return p, prepared.ErrChanged
	}
	seen := make(map[common.Hash]bool)
	for _, r := range p.Batches {
		if r.Parent != c.After || r.End.H <= r.Parent.H || r.End.BlockID == (common.Hash{}) || r.ID == (common.Hash{}) || seen[r.ID] {
			return p, prepared.ErrChanged
		}
		seen[r.ID] = true
		c.After = r.End
	}
	if c != p.Cursor || p.More && (len(p.Batches) == 0 || p.Prepared.H <= c.After.H) || !p.More && p.Prepared != c.After {
		return p, prepared.ErrChanged
	}
	return p, nil
}

func (a *publicationRound) resetProgress() {
	a.progress = progress{}
	a.confirmation = nil
	if a.live != nil {
		a.live.Progress(prepared.Cursor{})
	}
}

func (a *publicationRound) prefix(ctx context.Context, h *types.Header) error {
	proof := a.progress.evidence
	if proof == nil {
		return nil
	}
	if proof.Number.Cmp(h.Number) > 0 {
		return errViewChanged
	}
	return a.reader().checkCanonical(ctx, proof.Number.Uint64(), proof.Hash())
}

// Authenticate peer coverage before making any missing group eligible.
func (a *publicationRound) inspectBatch(ctx context.Context, ref prepared.Ref) (*big.Int, error) {
	p, e := readPreparedManifest(ctx, a.preparedSource(), ref.ID, 0, a.view.Network)
	if e != nil {
		return nil, e
	}
	if p.ID != ref.ID || prepared.Reference(p) != ref || prepared.End(p.Parent) != ref.Parent {
		return nil, prepared.ErrChanged
	}
	o := a.position(ref.ID, 0)
	o.bindIndex(p.Manifest, p.BlobVersionedHashes, p.PreparedAt)
	mask, e := a.reader().bitmap(ctx, o, a.view.Head)
	if e != nil {
		return nil, e
	}
	if e = o.saveIndex(a.manager); e != nil {
		return nil, e
	}
	if e = a.confirmBatch(ctx, o, mask); e != nil {
		return nil, e
	}
	if len(a.result.MissingGroups) > 0 {
		a.progress.OldestPending = &batchTimes{p.CollectionStartedAt, p.FinalizationStartedAt, p.PreparedAt}
	}
	return mask, nil
}

func (a *publicationRound) confirmBatch(ctx context.Context, o *publicationObservation, mask *big.Int) error {
	t := Task{BatchID: o.BatchID, All: true}
	a.result = newResult(t)
	end := uint32(da.GroupCount(len(o.BatchHashes))) // #nosec G115 -- at most 43 groups.
	for g := range end {
		a.result.MissingGroups = append(a.result.MissingGroups, g)
	}
	if _, e := a.confirmRequest(ctx, t, end, mask); e != nil {
		return e
	}
	for _, g := range a.result.MissingGroups {
		if mask.Bit(int(g)*da.BlobsPerGroup) != 0 {
			return errCarrierUnavailable
		}
	}
	return nil
}

func (a *publicationRound) discover(ctx context.Context, occupied bool) (task *Task, err error) {
	start := prepared.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor)
	p := &a.progress
	p.OldestPending = nil
	defer func() {
		if err != nil && !errors.Is(err, errPermission) && !errors.Is(err, errOutsidePermission) {
			p.Known = false
		}
		if errors.Is(err, prepared.ErrChanged) || errors.Is(err, errViewChanged) {
			a.resetProgress()
		}
	}()
	if p.cursor.Network != start.Network || p.cursor.Target != start.Target || p.Accepted != start.Anchor || p.cursor.Version == "" || a.prefix(ctx, a.view.Head) != nil {
		a.resetProgress()
		p.Accepted = start.Anchor
		p.Published = start.After
		p.cursor = start
	}
	for {
		page, e := a.page(ctx, p.cursor)
		if e != nil {
			return nil, e
		}
		p.cursor.Version = page.Cursor.Version
		p.Prepared = page.Prepared
		p.Known = true
		if a.live != nil {
			a.live.Progress(p.cursor)
		}
		for _, ref := range page.Batches {
			if p.Batch != ref.ID {
				a.confirmation = nil
			}
			p.Batch = ref.ID
			p.Missing = nil
			mask, e := a.inspectBatch(ctx, ref)
			if e != nil {
				return nil, e
			}
			p.Missing = a.result.MissingGroups
			if len(p.Missing) > 0 {
				return a.planMissing(ref, mask, occupied)
			}
			p.Batch = common.Hash{}
			p.Published = ref.End
			p.cursor.After = ref.End
			p.evidence = a.view.Head
			if a.live != nil {
				a.live.Progress(p.cursor)
			}
		}
		if !page.More {
			return nil, nil
		}
	}
}

func (a *publicationRound) planMissing(ref prepared.Ref, mask *big.Int, occupied bool) (*Task, error) {
	p := &a.progress
	a.plan = &selectionPlan{p.cursor, ref, mask, a.view.Head}
	// Keep the selection and coverage evidence for recovery. Only a free
	// account needs permission to admit watches for new work.
	if occupied {
		return nil, nil
	}
	if a.permit == "" {
		return nil, errPermission
	}
	permission, e := a.permissionFor(nil)
	if e != nil {
		return nil, e
	}
	first := a.position(ref.ID, 0)
	if e = first.load(a.manager); e != nil {
		return nil, e
	}
	missing, e := a.missingGroups(first, permission, mask)
	if e != nil {
		return nil, e
	}
	if e = savePositions(a.manager, missing, true); e != nil {
		return nil, e
	}
	return &Task{BatchID: ref.ID, GroupIndex: p.Missing[0]}, nil
}

// The exact parent boundary lets a frozen nonce recover independently of
// an earlier gap. A new request must also retain the entire Included prefix.
func (a *publicationAction) revalidate(ctx context.Context, h *types.Header, permit Permission, frozen bool, mask *big.Int) error {
	o := a.task
	plan := a.selection
	if plan == nil || plan.ref.ID != o.BatchID {
		return prepared.ErrChanged
	}
	if e := a.prefix(ctx, h); e != nil {
		a.resetProgress()
		if !frozen {
			return e
		}
	}
	if !frozen && a.progress.cursor != plan.cursor {
		return errViewChanged
	}
	if e := a.checkSelected(ctx, plan.cursor, plan.ref); e != nil {
		return e
	}
	if mask.Cmp(plan.mask) != 0 {
		return errViewChanged
	}
	if mask.Sign() != 0 {
		if plan.head.Number.Cmp(h.Number) > 0 {
			return errViewChanged
		}
		if e := a.reader().checkCanonical(ctx, plan.head.Number.Uint64(), plan.head.Hash()); e != nil {
			return e
		}
	}
	// The current group and original authorization have already been checked.
	// Losing another group's carrier cannot expand a frozen request's scope.
	if frozen {
		return nil
	}
	for g := range da.GroupCount(len(o.BatchHashes)) {
		if mask.Bit(g*da.BlobsPerGroup) == 0 && !permit.covers(uint32(g)) {
			return errOutsidePermission
		}
	}
	return nil
}

func (a *publicationRound) checkSelected(ctx context.Context, c prepared.Cursor, ref prepared.Ref) error {
	page, err := a.page(ctx, c)
	if err != nil {
		a.resetProgress()
		return err
	}
	if len(page.Batches) == 0 || page.Batches[0] != ref {
		return prepared.ErrChanged
	}
	return nil
}

func (a *publicationRound) recoveryPlan(ctx context.Context, o *publicationObservation) error {
	start := prepared.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor)
	page, e := a.page(ctx, start)
	if e != nil {
		return e
	}
	start.Version = page.Cursor.Version
	ref := prepared.Reference(da.Prepared{ID: o.BatchID, Manifest: o.Manifest})
	start.After = ref.Parent
	if e = a.checkSelected(ctx, start, ref); e != nil {
		return e
	}
	mask, e := a.reader().bitmap(ctx, o, a.view.Head)
	if e != nil {
		return e
	}
	observer := publicationRound{account: a.account, view: a.view}
	if e = observer.confirmBatch(ctx, o, mask); e != nil {
		return e
	}
	a.plan = &selectionPlan{start, ref, mask, a.view.Head}
	return nil
}

func (a *publicationRound) runIndexed(parent, ctx context.Context, n uint64, reconcileErr error, process func(context.Context, Task) error) error {
	a.plan = nil
	if reconcileErr != nil {
		return reconcileErr
	}
	r, e := a.manager.Record(n)
	occupied := e == nil
	if !occupied && !errors.Is(e, pebble.ErrNotFound) {
		return e
	}
	var pending *publicationObservation
	if occupied {
		pending, e = a.fromPublication(r.Intent.Publication)
		if e != nil {
			return e
		}
		if e = a.watch(parent, Task{BatchID: pending.BatchID, GroupIndex: pending.GroupIndex}, n, reconcileErr); e != nil {
			return e
		}
	}
	scan, cancel := context.WithTimeout(ctx, min(time.Minute, 3*a.manager.Policy.RPCTimeout))
	// Discovery checks inclusion, not finality. Only a task processed by
	// the worker can be skipped during the independent watch rotation.
	task, discoveryErr := a.discover(scan, occupied)
	cancel()
	if occupied {
		if r.PublicationSource != txmanager.Indexed {
			return errSource
		}
		if a.plan == nil || a.plan.ref.ID != pending.BatchID {
			if e = a.recoveryPlan(ctx, pending); e != nil {
				return e
			}
		}
		task = &Task{BatchID: pending.BatchID, GroupIndex: pending.GroupIndex}
	} else if discoveryErr != nil || task == nil {
		return discoveryErr
	}
	return errors.Join(process(ctx, *task), discoveryErr)
}
