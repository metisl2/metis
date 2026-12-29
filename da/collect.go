package da

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
)

type CollectionPolicy struct {
	// Opening authenticates the Published root at the selected Batch boundary.
	Opening func(context.Context, protocol.Head) (genesis.PublishedOpening, error)
	// Anchor supplies the installed UPDATE preimage. nil, nil means unavailable.
	Anchor   func(context.Context, uint64, common.Hash) ([]byte, error)
	Through  uint64
	MaxWait  time.Duration
	Compress bool
	// CheckCapacity runs before fetching the opening and at admission of
	// every new record. Only the first record needs backlog capacity.
	// Later calls may wait for disk space until the original deadline.
	CheckCapacity func(ctx context.Context, first bool) error
	// InstalledHead checks a frozen tail independently of signature retention.
	// A zero Head means the source has not reached the height yet.
	InstalledHead func(context.Context, uint64) (protocol.Head, error)
	// WatchTail asks a blocking source to wake collection when a locally
	// complete candidate's missing header becomes available.
	WatchTail func(uint64)
	// ReadInstalled allows a nonblocking signed probe and repair of another
	// target's selection. Omit it when material reads may wait for the source.
	ReadInstalled func(context.Context, uint64) ([]byte, error)
}

type collection struct {
	Opening  genesis.PublishedOpening
	Parent   protocol.Head
	Target   SettlementTarget
	First    time.Time
	Deadline time.Time
	End      uint64
	Compress bool
	// Decided at local sealing, after the last durable admission.
	keepSelection bool
}

func recordKey(h uint64) []byte { return binary.BigEndian.AppendUint64([]byte{'r'}, h) }

// Collect receives only jointly installed records. load must honor context cancellation;
// when caught up it may wait for the next commit until the collection deadline.
// through provides an explicit operational sealing boundary.
func (a *Archive) Collect(ctx context.Context, parent protocol.Head, target SettlementTarget, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) (Prepared, error) {
	if policy.Through <= parent.H || policy.MaxWait <= 0 {
		return Prepared{}, errors.New("invalid collection range or duration")
	}
	a.writer.Lock()
	defer a.writer.Unlock()
	if a.handoffErr != nil {
		return Prepared{}, a.handoffErr
	}
	current, hasSelection, err := a.selected(parent, taskSlot(parent.H+1, target))
	if err != nil {
		return Prepared{}, err
	}
	fresh := collection{Parent: parent, Target: target, End: parent.H, Compress: policy.Compress}
	active, err := a.resumeCollection(ctx, fresh, schedule, policy.Through, hasSelection)
	if err != nil {
		return Prepared{}, err
	}
	for {
		search := frozenSearch{active: active, policy: policy}
		if hasSelection {
			search.selected = &current
		}
		choice, err := a.chooseFrozen(ctx, &search, schedule, load)
		if err != nil {
			return Prepared{}, err
		}
		useSelected := hasSelection && choice != nil && choice.ID == current.ID
		// Preserve the replacement as a separate task before a potentially
		// blocking repair. If the timer ran out first, seal locally and
		// repeat the selection without the expired prefix.
		if hasSelection && !active.First.IsZero() && (useSelected || active.expired()) {
			if err := a.sealPending(ctx, active, schedule); err != nil {
				return Prepared{}, err
			}
			active = fresh
			if !useSelected {
				continue
			}
		}
		if choice == nil || active.expired() {
			return a.collectActive(ctx, active, schedule, policy, load)
		}
		if useSelected {
			if err := a.ensureSelected(ctx, current, schedule, policy, load); err != nil {
				return Prepared{}, err
			}
		}
		return *choice, a.selectPreparedTask(*choice, active, useSelected)
	}
}

func (a *Archive) ensureSelected(ctx context.Context, p Prepared, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) error {
	err := a.verifyFrozen(p, schedule)
	if errors.Is(err, errUnusableArtifact) && load != nil {
		err = a.repair(ctx, p, schedule, policy, load)
	}
	if err != nil {
		return err
	}
	if p.Manifest.EndHeight > policy.Through {
		return fmt.Errorf("frozen batch ends at %d, exceeds requested end height %d", p.Manifest.EndHeight, policy.Through)
	}
	return nil
}

// The current target owns its selection even when it also appears in the
// shared candidate index. Only other tasks may be skipped on failed repair.
type frozenSearch struct {
	active            collection
	policy            CollectionPolicy
	selected          *Prepared
	pending           []Prepared
	probedAlternative bool
}

func (a *Archive) chooseFrozen(ctx context.Context, search *frozenSearch, schedule protocol.Schedule, load func(context.Context, uint64) ([]byte, error)) (*Prepared, error) {
	if search.active.expired() {
		return nil, nil
	}
	probe := ctx
	if !search.active.First.IsZero() {
		var cancel context.CancelFunc
		probe, cancel = context.WithDeadline(ctx, search.active.Deadline)
		defer cancel()
	}
	p, err := a.probeFrozen(probe, search, schedule, load)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && search.active.expired() {
		return nil, nil
	}
	if err != nil || search.active.expired() {
		return nil, err
	}
	return p, ctx.Err()
}

func (a *Archive) probeFrozen(ctx context.Context, search *frozenSearch, schedule protocol.Schedule, load func(context.Context, uint64) ([]byte, error)) (*Prepared, error) {
	if p := search.selected; p != nil {
		if ok, err := a.installedTail(ctx, *p, search, load); err != nil || ok {
			return p, err
		}
	}
	if search.policy.InstalledHead == nil && search.policy.ReadInstalled == nil {
		return nil, nil
	}
	alternative, found, err := a.findCandidate(ctx, search, schedule)
	if err != nil {
		return nil, err
	}
	// Local verification can take long enough for the source to catch up,
	// even when the selected task is the only candidate. Defer arming the
	// watch until the last source check under the collection deadline.
	refresh := search.probedAlternative || len(search.pending) != 0
	var pending []Prepared
	if !found && len(search.pending) != 0 {
		pending = search.pending
		slices.SortFunc(pending, func(a, b Prepared) int {
			return cmp.Compare(a.Manifest.EndHeight, b.Manifest.EndHeight)
		})
		pending, err = a.skipUnusableTails(ctx, search.active, pending, schedule)
		if err != nil {
			return nil, err
		}
	}
	if p := search.selected; p != nil && refresh {
		search.pending = nil
		if ok, err := a.installedTail(ctx, *p, search, load); err != nil || ok {
			return p, err
		}
		// A conflicting header rules out the selection but not other tasks.
		if len(search.pending) == 0 && len(pending) != 0 && pending[0].ID == p.ID {
			pending, err = a.skipUnusableTails(ctx, search.active, pending[1:], schedule)
			if err != nil {
				return nil, err
			}
		}
	}
	if found {
		return &alternative, nil
	}
	if len(pending) != 0 {
		search.policy.WatchTail(pending[0].Manifest.EndHeight)
	}
	return nil, nil
}

// A future header alone cannot replace a retired signature. Check the
// nearest tails first and stop at the first locally complete candidate.
func (a *Archive) skipUnusableTails(ctx context.Context, active collection, pending []Prepared, schedule protocol.Schedule) ([]Prepared, error) {
	for len(pending) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ok, err := a.usableCandidate(active, pending[0], schedule)
		if err != nil && !errors.Is(err, errUnusableArtifact) && !errors.Is(err, ErrPreparedInputReleased) {
			return nil, err
		}
		if ok {
			break
		}
		pending = pending[1:]
	}
	return pending, nil
}

func (a *Archive) usableCandidate(active collection, p Prepared, schedule protocol.Schedule) (bool, error) {
	if err := a.verifyFrozen(p, schedule); err != nil {
		return false, err
	}
	return a.matchesCollection(active, p)
}

// Prefer complete local inputs to any repair that needs the source's
// signatures. A damaged optional artifact must not hide a usable alternative.
func (a *Archive) findCandidate(ctx context.Context, search *frozenSearch, schedule protocol.Schedule) (Prepared, bool, error) {
	active, policy := search.active, search.policy
	prefix := candidatePrefix(active.Parent.H + 1)
	it := a.db.NewIterator(prefix, binary.BigEndian.AppendUint64(nil, ^policy.Through))
	defer it.Release()
	var repairs []Prepared
	for it.Next() {
		if err := ctx.Err(); err != nil {
			return Prepared{}, false, err
		}
		key := it.Key()[len(prefix):]
		if len(key) != 8+common.HashLength {
			return Prepared{}, false, errors.New("invalid prepared candidate key")
		}
		end := ^binary.BigEndian.Uint64(key)
		if end < active.End {
			break
		}
		id := common.Hash(key[8:])
		if search.selected != nil && id == search.selected.ID {
			continue
		}
		search.probedAlternative = true
		p, ok, err := a.matchParent(active.Parent, id)
		if err == nil && ok {
			if p.Manifest.EndHeight != end {
				continue
			}
			ok, err = a.installedTail(ctx, p, search, policy.ReadInstalled)
		}
		if err == nil && ok {
			ok, err = a.usableCandidate(active, p, schedule)
			if errors.Is(err, errUnusableArtifact) && policy.ReadInstalled != nil {
				repairs = append(repairs, p)
			}
		}
		if errors.Is(err, errUnusableArtifact) || errors.Is(err, ErrPreparedInputReleased) {
			continue
		}
		if err != nil || ok {
			return p, ok, err
		}
	}
	if err := it.Error(); err != nil {
		return Prepared{}, false, err
	}
	return a.repairCandidates(ctx, active, schedule, policy, repairs)
}

func (a *Archive) repairCandidates(ctx context.Context, active collection, schedule protocol.Schedule, policy CollectionPolicy, repairs []Prepared) (Prepared, bool, error) {
	for _, p := range repairs {
		err := a.repair(ctx, p, schedule, policy, policy.ReadInstalled)
		if errors.Is(err, errUnusableArtifact) || errors.Is(err, ErrPreparedInputReleased) {
			continue
		}
		if err != nil {
			return Prepared{}, false, err
		}
		if ok, err := a.matchesCollection(active, p); err != nil || ok {
			return p, ok, err
		}
	}
	return Prepared{}, false, nil
}

// Compare canonical inputs, preserving the original frozen signatures even
// when a source has signed the same record again.
func (a *Archive) matchesCollection(active collection, p Prepared) (bool, error) {
	if active.First.IsZero() {
		return true, nil
	}
	if active.End > p.Manifest.EndHeight {
		return false, nil
	}
	if err := active.Opening.Verify(p.Manifest.NetworkInstanceID, active.Parent.ConsensusRoot); err != nil {
		return false, err
	}
	a.handoff.RLock()
	defer a.handoff.RUnlock()
	for h := p.Manifest.StartHeight; ; h++ {
		raw, err := a.db.Get(recordKey(h))
		if err != nil {
			return false, err
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			return false, err
		}
		replay, err := r.PublicReplay()
		if err != nil {
			return false, err
		}
		frozen, err := a.pinnedReplay(p.ID, h)
		if err != nil || !replay.Equal(frozen.PublicReplay) {
			return false, err
		}
		if h == active.End {
			return true, nil
		}
	}
}

func (a *Archive) resumeCollection(ctx context.Context, fresh collection, schedule protocol.Schedule, through uint64, selected bool) (collection, error) {
	previous, err := a.pendingCollection()
	if err != nil || previous.First.IsZero() {
		return fresh, err
	}
	if previous.Parent == fresh.Parent {
		sameTarget := previous.Target == fresh.Target
		if sameTarget && previous.End > through {
			return collection{}, fmt.Errorf("durable collection ends at %d, exceeds requested end height %d", previous.End, through)
		}
		// A replacement keeps its own deadline while the selected tail is
		// absent. Only a target without a selection can adopt another prefix.
		if previous.End <= through && (sameTarget || !selected) {
			previous.Target = fresh.Target
			return previous, nil
		}
	}
	// Even the tail probe for a frozen retry can block. Seal the displaced
	// prefix under its original target before any upstream reads.
	return fresh, a.sealPending(ctx, previous, schedule)
}

// A replacement can be interrupted while its frozen predecessor's tail is
// missing upstream. Seal locally, but leave that task selected until a live
// probe confirms it can be replaced. The new Batch remains available for reuse.
func (a *Archive) sealPending(ctx context.Context, pending collection, schedule protocol.Schedule) error {
	selected, err := a.db.Has(taskSlot(pending.Parent.H+1, pending.Target))
	if err != nil {
		return err
	}
	pending.keepSelection = selected
	_, err = a.collectActive(ctx, pending, schedule, CollectionPolicy{Through: pending.End}, nil)
	return err
}

func (a *Archive) collectActive(ctx context.Context, active collection, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) (Prepared, error) {
	batch := batchStream{previous: replayLink{parent: active.Parent}}
	if err := batch.collect(ctx, a, &active, schedule, policy, load); err != nil {
		return Prepared{}, err
	}
	finalizing := time.Now()
	m, err := batch.finish(active.Parent, active.End)
	if err != nil {
		return Prepared{}, err
	}
	m, blobs, hashes, err := packManifest(m, batch.stream, batch.keys)
	if err != nil {
		return Prepared{}, err
	}
	return a.freeze(ctx, active, finalizing, m, blobs, hashes, schedule)
}

// Check even a selection reached after a gap against the source's current tail.
func (a *Archive) installedTail(ctx context.Context, p Prepared, search *frozenSearch, load func(context.Context, uint64) ([]byte, error)) (bool, error) {
	// A final release permanently closes this ID. A missing tail must
	// not make the collector wait for an unusable signing witness.
	if err := a.checkWitnessOpen(p.ID); err != nil {
		return false, err
	}
	if policy := search.policy; policy.InstalledHead != nil {
		end := p.Manifest.EndHeight
		tail, err := policy.InstalledHead(ctx, end)
		if err == nil && tail.H == 0 && policy.WatchTail != nil && end >= search.active.End && end <= policy.Through {
			search.pending = append(search.pending, p)
		}
		return tail.H == end && tail.BlockID == p.Manifest.LastBlockID, err
	} else {
		raw, err := load(ctx, p.Manifest.EndHeight)
		if err != nil || raw == nil {
			return false, err
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			return false, err
		}
		root, err := protocol.HashTreeRoot(&r.Header)
		if err != nil {
			return false, err
		}
		if common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root))) != p.Manifest.LastBlockID {
			return false, nil
		}
	}
	return true, nil
}

func (a *Archive) pendingCollection() (collection, error) {
	var pending collection
	ok, err := a.db.Has([]byte(activeKey))
	if err != nil || !ok {
		return pending, err
	}
	raw, err := a.db.Get([]byte(activeKey))
	if err == nil {
		err = json.Unmarshal(raw, &pending)
	}
	return pending, err
}

// SealExpiredCollection seals expired durable input locally. An outstanding deadline
// bounds source and settlement checks before the collector can accept new input.
func (a *Archive) SealExpiredCollection(ctx context.Context, schedule protocol.Schedule) (time.Time, protocol.Head, error) {
	a.writer.Lock()
	defer a.writer.Unlock()
	if a.handoffErr != nil {
		return time.Time{}, protocol.Head{}, a.handoffErr
	}
	pending, err := a.pendingCollection()
	if err != nil || pending.First.IsZero() {
		return time.Time{}, protocol.Head{}, err
	}
	if !pending.expired() {
		return pending.Deadline, pending.Parent, nil
	}
	return time.Time{}, protocol.Head{}, a.sealPending(ctx, pending, schedule)
}

func (active collection) expired() bool {
	now := time.Now()
	return !active.First.IsZero() && (now.Before(active.First) || !now.Before(active.Deadline))
}

func (active *collection) accept(a *Archive, h uint64, raw, anchor []byte, policy CollectionPolicy) error {
	if active.First.IsZero() {
		active.First = time.Now()
		active.Deadline = active.First.Add(policy.MaxWait)
	}
	active.End = h
	b, err := json.Marshal(active)
	if err != nil {
		return err
	}
	tx := a.db.NewBatch()
	defer tx.Close()
	if err = tx.Put(recordKey(h), raw); err != nil {
		return err
	}
	if anchor != nil {
		if err = tx.Put(append(recordKey(h), 'a'), anchor); err != nil {
			return err
		}
	}
	if err = tx.Put([]byte(activeKey), b); err != nil {
		return err
	}
	if err = tx.Write(); err != nil {
		return err
	}
	if err = a.db.SyncKeyValue(); err != nil {
		return err
	}
	return nil
}

// Resolve the batch boundary and conditional preimage from the durable
// collection first. A nil admission without an error seals the existing prefix.
func (active *collection) prepare(ctx context.Context, a *Archive, batch *batchStream, h uint64, raw []byte, schedule protocol.Schedule, policy CollectionPolicy) (*admission, error) {
	recorded := h <= active.End
	first := len(batch.steps) == 0
	if first && !recorded && policy.CheckCapacity != nil {
		if err := policy.CheckCapacity(ctx, true); err != nil {
			return nil, err
		}
	}
	open := func() (common.Hash, error) {
		if !recorded {
			if policy.Opening == nil {
				return common.Hash{}, errors.New("missing Published opening source")
			}
			opening, err := policy.Opening(ctx, active.Parent)
			if err != nil {
				return common.Hash{}, err
			}
			active.Opening = opening
		}
		return active.Opening.ParentPublishedAnchorRoot, nil
	}
	encoded, err := batch.admit(h, raw, schedule, recorded, open, func(plan common.Hash) ([]byte, error) {
		if recorded {
			return a.db.Get(append(recordKey(h), 'a'))
		}
		if policy.Anchor == nil {
			return nil, errors.New("missing UPDATE anchor source")
		}
		return policy.Anchor(ctx, h, plan)
	})
	if err != nil {
		return nil, err
	}
	if encoded == nil {
		if recorded {
			return nil, errors.New("durable collection conflicts with current schedule or capacity")
		}
		if first {
			return nil, errors.New("first replay record exceeds batch capacity")
		}
		return nil, nil
	}
	if first {
		if err := active.Opening.Verify(encoded.next.network, active.Parent.ConsensusRoot); err != nil {
			return nil, fmt.Errorf("invalid Published opening: %w", err)
		}
	}
	if !recorded && policy.CheckCapacity != nil {
		if err := policy.CheckCapacity(ctx, first); err != nil {
			return nil, err
		}
	}
	return encoded, nil
}

// A single deadline bounds the signed read, required UPDATE and capacity
// wait. Only the collection timer can turn a timeout into a local seal.
func (active *collection) next(ctx context.Context, a *Archive, batch *batchStream, h uint64, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) ([]byte, *admission, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	request := ctx
	var raw []byte
	var err error
	if h <= active.End {
		raw, err = a.db.Get(recordKey(h))
	} else {
		if !active.First.IsZero() {
			if active.expired() {
				return nil, nil, nil
			}
			var cancel context.CancelFunc
			request, cancel = context.WithDeadline(ctx, active.Deadline)
			defer cancel()
		}
		raw, err = load(request, h)
		if err == nil && active.expired() {
			return nil, nil, nil
		}
	}
	var encoded *admission
	if raw != nil && err == nil {
		encoded, err = active.prepare(request, a, batch, h, raw, schedule, policy)
	}
	if errors.Is(request.Err(), context.DeadlineExceeded) && ctx.Err() == nil && (err == nil || errors.Is(err, context.DeadlineExceeded)) {
		return nil, nil, nil
	}
	return raw, encoded, err
}

func (batch *batchStream) collect(ctx context.Context, a *Archive, active *collection, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) error {
	for h := active.Parent.H + 1; ; h++ {
		recorded := h <= active.End
		raw, encoded, err := active.next(ctx, a, batch, h, schedule, policy, load)
		if err != nil {
			return err
		}
		if encoded == nil {
			break
		}
		// Preflight may outlast the read deadline. Check before appending
		// to the encoder, but always replay the entire durable prefix.
		if !recorded && active.expired() {
			break
		}
		full, err := batch.commit(encoded, active.Compress)
		if err != nil {
			return err
		}
		if !recorded {
			if err := active.accept(a, h, raw, encoded.anchor, policy); err != nil {
				return err
			}
		}
		// A different segment layout on restart can hit the soft target
		// earlier. Always include the complete durable prefix before freezing.
		if h >= active.End && (full || h >= policy.Through) {
			break
		}
	}
	return nil
}
