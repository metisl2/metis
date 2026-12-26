package l1source

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

var observedKey = []byte(rollingHistoryPrefix + "observed")

// Collector follows Ethereum finality. Coverage checks delayed observations
// against authenticated historical evidence available outside the rolling window.
type Collector struct {
	Archive     *Archive
	Primary     Reference
	Independent Reference
	Coverage    func(Anchor) (bool, error)
	OnPrepared  func(Anchor, time.Time, int)

	awaitingReference *archivedAnchor
}

// Poll authenticates one finalized sample. A caller owns the polling loop.
func (c *Collector) Poll(ctx context.Context) (bool, error) {
	a := c.Archive
	if err := a.CheckActive(); err != nil {
		return false, err
	}
	state, initialized, err := readArchiveValue[archiveCursor](a.db, cursorKey)
	if err != nil {
		return false, err
	}
	if !initialized {
		return c.start(ctx, state)
	}
	if err := a.checkAuthority(); err != nil {
		return false, err
	}
	parent, err := a.entry(state.Tip)
	if err != nil {
		return false, err
	}
	if err := c.resolvePending(state); err != nil {
		return false, err
	}
	var v archivedAnchor
	if c.awaitingReference != nil {
		v = *c.awaitingReference
	} else {
		h, anchor, collectErr := c.Primary.Collect(ctx, a.authority, parent.Anchor)
		if h == nil {
			return false, collectErr
		}
		v = archivedAnchor{Anchor: anchor, Seen: time.Now(), History: *h}
		err = collectErr
	}
	child := v.Anchor
	order, err := c.compareObservation(state, parent.Anchor, v, err)
	if err != nil {
		return false, a.recordFailure(v, err)
	}
	if child.BeaconSlot <= parent.Anchor.BeaconSlot {
		return false, nil
	}
	if child.Number == parent.Anchor.Number {
		if order > 0 {
			return false, a.save(observedKey, v)
		}
		return false, nil
	}
	if err = v.History.checkSuccessor(parent.Anchor, child); err != nil {
		return false, a.recordFailure(v, err)
	}
	return c.confirm(ctx, state, &parent, v)
}

func (c *Collector) start(ctx context.Context, state archiveCursor) (bool, error) {
	a := c.Archive
	var v archivedAnchor
	if c.awaitingReference != nil {
		v = *c.awaitingReference
	} else {
		h, child, err := c.Primary.FinalizedEvidence(ctx, a.authority)
		if err != nil {
			return false, err
		}
		v = archivedAnchor{Anchor: child, Seen: time.Now(), History: *h}
	}
	if _, err := c.publishedCoverage(v.Anchor); err != nil {
		return false, a.recordFailure(v, err)
	}
	return c.confirm(ctx, state, nil, v)
}

func (c *Collector) confirm(ctx context.Context, state archiveCursor, parent *archivedAnchor, v archivedAnchor) (bool, error) {
	err := c.Independent.Confirm(ctx, v.Anchor)
	if errors.Is(err, ErrReferencePending) {
		// The reference can confirm this endpoint after the primary has moved on.
		c.awaitingReference = &v
		return false, err
	}
	c.awaitingReference = nil
	if err != nil {
		return false, err
	}
	v.Seen = time.Now()
	return true, c.Archive.append(state, parent, v, parent != nil)
}

func (c *Collector) resolvePending(state archiveCursor) error {
	a := c.Archive
	pending, exists, err := readArchiveValue[archivedAnchor](a.db, pendingKey)
	if err != nil || !exists {
		return err
	}
	if err := a.verifyEndpoint(pending); err != nil {
		return err
	}
	if err := c.checkDelayed(state, pending.Anchor); err != nil {
		return a.recordFailure(pending, err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	b := a.db.NewBatch()
	defer b.Close()
	if err := b.Delete(pendingKey); err != nil {
		return err
	}
	return a.commit(b)
}

func (c *Collector) compareObservation(state archiveCursor, parent Anchor, v archivedAnchor, err error) (int, error) {
	if err == nil {
		if v.Anchor.BeaconSlot < parent.BeaconSlot {
			err = c.checkDelayed(state, v.Anchor)
		} else {
			_, err = c.publishedCoverage(v.Anchor)
		}
	}
	err = c.Archive.checkInterval(parent, v.Anchor, &v.History, err)
	observed, retained, readErr := readArchiveValue[archivedAnchor](c.Archive.db, observedKey)
	if readErr != nil {
		return 0, readErr
	}
	order := 1
	if retained && v.Anchor.BeaconSlot > parent.BeaconSlot {
		if verifyErr := c.Archive.verifyObserved(parent, observed); verifyErr != nil {
			return 0, verifyErr
		}
		if err != nil {
			if _, compareErr := observed.History.CheckEndpoint(v.Anchor); compareErr != nil {
				err = compareErr
			}
		} else {
			order, err = v.History.CompareInterval(&observed.History)
		}
	}
	return order, err
}

func (a *Archive) save(key []byte, entry archivedAnchor) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.CheckActive(); err != nil {
		return err
	}
	b := a.db.NewBatch()
	defer b.Close()
	if bytes.Equal(key, conflictKey) {
		if err := a.putConflict(b, entry); err != nil {
			return err
		}
		return a.commit(b)
	}
	if err := putArchiveValue(b, key, entry); err != nil {
		return err
	}
	return a.commit(b)
}

func (a *Archive) recordFailure(v archivedAnchor, err error) error {
	switch {
	case errors.Is(err, ErrFinalityConflict):
		return errors.Join(err, a.save(conflictKey, v))
	case errors.Is(err, ErrCoverageMissing):
		return errors.Join(err, a.save(pendingKey, v))
	default:
		return err
	}
}

// Conflict returns the durable evidence needed to stop node signing.
func (a *Archive) Conflict() (*History, error) {
	if proof := a.haltProof.Load(); proof != nil {
		return proof, nil
	}
	v, ok, err := readArchiveValue[archivedAnchor](a.db, conflictKey)
	if err != nil || !ok {
		return nil, err
	}
	return &v.History, nil
}

func (c *Collector) publishedCoverage(child Anchor) (bool, error) {
	if c.Coverage == nil {
		return false, nil
	}
	return c.Coverage(child)
}

func (c *Collector) checkDelayed(state archiveCursor, child Anchor) error {
	covered, err := c.publishedCoverage(child)
	if err != nil {
		return err
	}
	a := c.Archive
	a.mu.Lock()
	current, _, err := readArchiveValue[archiveCursor](a.db, cursorKey)
	if err == nil {
		state = current
	}
	if err != nil {
		a.mu.Unlock()
		return err
	}
	if child.BeaconSlot < state.Floor {
		floor, err := a.verifiedFloor(state.Floor)
		repaired, ok, repairErr := readArchiveValue[archivedAnchor](a.db, repairedKey)
		a.mu.Unlock()
		if err != nil {
			return err
		}
		if _, err = child.CompareFinalized(floor); err != nil {
			return err
		}
		if covered || (child.BeaconSlot < state.First && c.Coverage == nil) {
			return nil
		}
		if repairErr != nil {
			return repairErr
		}
		if ok && child.BeaconSlot == repaired.Anchor.BeaconSlot {
			if err := a.verifyEndpoint(repaired); err != nil {
				return err
			}
			_, err := child.CompareFinalized(repaired.Anchor)
			return err
		}
		return fmt.Errorf("%w: observed slot %d, retained floor %d", ErrCoverageMissing, child.BeaconSlot, state.Floor)
	}
	it := a.db.NewIterator([]byte(entryPrefix), binary.BigEndian.AppendUint64(nil, child.BeaconSlot))
	defer a.mu.Unlock()
	defer it.Release()
	if !it.Next() {
		return it.Error()
	}
	var later archivedAnchor
	if err = json.Unmarshal(it.Value(), &later); err != nil {
		return err
	}
	if child.BeaconSlot == later.Anchor.BeaconSlot {
		if err := a.verifyEndpoint(later); err != nil {
			return err
		}
		_, err = child.CompareFinalized(later.Anchor)
		return err
	}
	if later.Parent >= child.BeaconSlot || later.Anchor.BeaconSlot < child.BeaconSlot {
		return ErrCoverageMissing
	}
	parent, err := a.verifiedFloor(later.Parent)
	if err != nil {
		return err
	}
	if _, err := a.verifiedRow(it.Key(), it.Value(), parent); err != nil {
		return errors.New("invalid stored delayed interval: " + err.Error())
	}
	if !later.History.Contains(child) {
		return ErrFinalityConflict
	}
	return nil
}

// Seed installs an explicitly authenticated fixture or CLI export starting point.
func (a *Archive) Seed(e Evidence, now time.Time) error {
	_, exists, err := a.Tip()
	if err != nil {
		return err
	}
	if exists {
		return errors.New("L1 archive is already initialized")
	}
	child, err := Authenticate(a.authority, e)
	if err != nil {
		return err
	}
	return a.append(archiveCursor{}, nil, archivedAnchor{Anchor: child, Seen: now, History: History{Evidence: e}}, false)
}

// Import extends the archive with an offline, independently verifiable interval.
func (a *Archive) Import(h History, now time.Time) error {
	state, ok, err := readArchiveValue[archiveCursor](a.db, cursorKey)
	if err != nil || !ok {
		return errors.Join(err, errors.New("L1 archive has no verified starting point"))
	}
	if err := a.checkAuthority(); err != nil {
		return err
	}
	parent, err := a.entry(state.Tip)
	if err != nil {
		return err
	}
	child, err := h.Successor(a.authority, parent.Anchor)
	v := archivedAnchor{Anchor: child, Seen: now, History: h}
	if err != nil {
		return a.recordFailure(v, a.checkInterval(parent.Anchor, child, &h, err))
	}
	c := Collector{Archive: a}
	if _, err := c.compareObservation(state, parent.Anchor, v, nil); err != nil {
		return a.recordFailure(v, err)
	}
	return a.append(state, &parent, v, true)
}

// Visit verifies the retained interval from its authenticated floor before
// visiting each successor. The floor proof is verified against the Authority.
func (a *Archive) Visit(visit func(History) error) (Anchor, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if h, err := a.Conflict(); err != nil || h != nil {
		return Anchor{}, errors.Join(ErrFinalityConflict, err)
	}
	state, ok, err := readArchiveValue[archiveCursor](a.db, cursorKey)
	if err != nil || !ok {
		return Anchor{}, errors.Join(err, errors.New("L1 archive has no verified starting point"))
	}
	if err := a.checkAuthority(); err != nil {
		return Anchor{}, err
	}
	parent, err := a.verifiedFloor(state.Floor)
	if err != nil {
		return Anchor{}, err
	}
	it := a.db.NewIterator([]byte(entryPrefix), binary.BigEndian.AppendUint64(nil, state.Floor))
	defer it.Release()
	for it.Next() {
		if binary.BigEndian.Uint64(it.Key()[len(entryPrefix):]) == state.Floor {
			continue
		}
		row, err := a.verifiedRow(it.Key(), it.Value(), parent)
		if err != nil {
			return Anchor{}, err
		}
		parent = row.Anchor
		if visit != nil {
			if err := visit(row.History); err != nil {
				return Anchor{}, err
			}
		}
	}
	if err = it.Error(); err != nil {
		return Anchor{}, err
	}
	if parent.BeaconSlot != state.Tip {
		return Anchor{}, errors.New("L1 archive cursor differs from verified tip")
	}
	if err := a.verifyObservedTip(parent); err != nil {
		return Anchor{}, err
	}
	return parent, nil
}

func (a *Archive) verifiedFloor(slot uint64) (Anchor, error) {
	floor, err := a.entry(slot)
	if err != nil {
		return Anchor{}, err
	}
	if floor.Anchor.BeaconSlot != slot {
		return Anchor{}, errors.New("L1 checkpoint slot mismatch")
	}
	return floor.Anchor, a.verifyEndpoint(floor)
}

func (a *Archive) verifyEndpoint(v archivedAnchor) error {
	tip, err := Authenticate(a.authority, v.History.Evidence)
	if err != nil || !sameAnchor(tip, v.Anchor) {
		return errors.Join(err, errors.New("L1 checkpoint differs from authenticated evidence"))
	}
	return nil
}

func (a *Archive) verifiedRow(key, raw []byte, parent Anchor) (archivedAnchor, error) {
	var row archivedAnchor
	if err := json.Unmarshal(raw, &row); err != nil {
		return archivedAnchor{}, err
	}
	if row.Parent != parent.BeaconSlot || row.Anchor.BeaconSlot != binary.BigEndian.Uint64(key[len(entryPrefix):]) {
		return archivedAnchor{}, errors.New("L1 archive index differs from verified interval")
	}
	child, err := row.History.Successor(a.authority, parent)
	if err != nil {
		return archivedAnchor{}, err
	}
	if !sameAnchor(child, row.Anchor) {
		return archivedAnchor{}, errors.New("L1 archive anchor differs from authenticated evidence")
	}
	return row, nil
}

func (a *Archive) verifyObservedTip(parent Anchor) error {
	if observed, ok, err := readArchiveValue[archivedAnchor](a.db, observedKey); err != nil {
		return err
	} else if ok {
		return a.verifyObserved(parent, observed)
	}
	return nil
}

func (a *Archive) verifyObserved(parent Anchor, observed archivedAnchor) error {
	child, err := observed.History.Successor(a.authority, parent)
	if !errors.Is(err, ErrNotSuccessor) || child.BeaconSlot <= parent.BeaconSlot || !sameAnchor(child, observed.Anchor) {
		return errors.New("invalid retained L1 Beacon-only observation")
	}
	return nil
}

func sameAnchor(left, right Anchor) bool {
	return left.Observation == right.Observation && left.Finality == right.Finality &&
		left.Execution == right.Execution && left.State == right.State &&
		left.Number == right.Number && left.Time == right.Time && left.BeaconSlot == right.BeaconSlot &&
		left.ForkVersion == right.ForkVersion && right.BaseFee != nil && right.BlobFee != nil &&
		left.BaseFee.Cmp(right.BaseFee) == 0 && left.BlobFee.Cmp(right.BlobFee) == 0
}

// Prepare constructs bounded witnesses from the currently published Metis
// anchor. RPC backfill runs independently from forward collection.
func (c *Collector) Prepare(ctx context.Context, parent Anchor, parentRoot common.Hash, identify func(Anchor) (common.Hash, error), maximum int) error {
	a := c.Archive
	if _, exists, err := a.Tip(); err != nil || !exists {
		return err
	}
	it := a.db.NewIterator([]byte(entryPrefix), binary.BigEndian.AppendUint64(nil, parent.BeaconSlot))
	defer it.Release()
	var previous *archivedAnchor
	var prefix *History
	var firstErr error
	for it.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var row archivedAnchor
		if err := json.Unmarshal(it.Value(), &row); err != nil {
			return err
		}
		if row.Anchor.BeaconSlot == parent.BeaconSlot {
			if _, err := row.Anchor.CompareFinalized(parent); err != nil {
				if check := a.verifyEndpoint(row); check != nil {
					return check
				}
				return a.recordFailure(row, err)
			}
			previous = &row
			continue
		}
		prepared, err := c.prepareCandidate(ctx, parent, parentRoot, identify, row, previous, prefix, maximum)
		if errors.Is(err, ErrFinalityConflict) || errors.Is(err, ErrHistoryTooLarge) {
			return err
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
		previous, prefix = &row, prepared
	}
	return errors.Join(firstErr, it.Error())
}

func (c *Collector) prepareCandidate(ctx context.Context, parent Anchor, parentRoot common.Hash, identify func(Anchor) (common.Hash, error), row archivedAnchor, previous *archivedAnchor, prefix *History, maximum int) (*History, error) {
	a := c.Archive
	root, err := identify(row.Anchor)
	if err != nil {
		return nil, err
	}
	if raw, found, err := a.Witness(parentRoot, root); err != nil {
		return nil, err
	} else if found {
		var h History
		err := json.Unmarshal(raw, &h)
		return &h, err
	}
	if err := a.verifyEndpoint(row); err != nil {
		return nil, err
	}
	h, err := c.prepareInterval(ctx, parent, row, previous, prefix, maximum)
	if err == nil {
		err = h.checkSuccessor(parent, row.Anchor)
	}
	err = a.checkInterval(parent, row.Anchor, h, err)
	if errors.Is(err, ErrNotSuccessor) && row.Anchor.Number == parent.Number && h != nil {
		// A verified Beacon-only prefix can connect the next execution advance.
		return h, nil
	}
	if err != nil {
		if h != nil {
			row.History = *h
		}
		return nil, a.recordFailure(row, err)
	}
	raw, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	if len(raw) > maximum {
		return nil, ErrHistoryTooLarge
	}
	if err := a.storeWitness(parent, parentRoot, root, h, candidate{candidateMeta{row.Anchor.BeaconSlot, row.Seen}, raw}); err != nil {
		return nil, err
	}
	if c.OnPrepared != nil {
		c.OnPrepared(row.Anchor, row.Seen, len(raw))
	}
	return h, nil
}

func (c *Collector) prepareInterval(ctx context.Context, parent Anchor, row archivedAnchor, previous *archivedAnchor, prefix *History, maximum int) (*History, error) {
	var h *History
	var err error
	switch {
	case previous == nil:
		// The first sample after the requested parent may already span it.
		// Otherwise fetch exactly the missing prefix from Ethereum.
		trimmed := row.History.TrimAncestry(parent)
		h = &trimmed
		if check := h.checkSuccessor(parent, row.Anchor); check != nil {
			if errors.Is(check, ErrFinalityConflict) && len(row.History.Beacon) > 0 && row.History.Beacon[len(row.History.Beacon)-1].Slot <= parent.BeaconSlot {
				return h, check
			}
			h, err = c.Primary.ConnectHistory(ctx, parent, row.Anchor, row.History.Evidence, maximum)
		}
	case previous.Anchor.BeaconSlot == parent.BeaconSlot:
		h = &row.History
	case prefix != nil:
		h = joinHistory(parent, *previous, row.History, prefix)
	default:
		h, err = c.Primary.ConnectHistory(ctx, parent, row.Anchor, row.History.Evidence, maximum)
	}
	return h, err
}

// TrimAncestry drops the prefix at and before the parent. Verify the resulting
// links against that parent before using the witness.
func (h History) TrimAncestry(parent Anchor) History {
	for i, header := range h.Execution {
		if header == nil || header.Number == nil {
			return h
		}
		if header.Number.Uint64() <= parent.Number {
			h.Execution = h.Execution[:i]
			break
		}
	}
	for i, header := range h.Beacon {
		if header.Slot <= parent.BeaconSlot {
			h.Beacon = h.Beacon[:i]
			break
		}
	}
	return h
}

func joinHistory(parent Anchor, between archivedAnchor, child History, prefix *History) *History {
	child.Beacon = append(slices.Clone(child.Beacon), between.History.Evidence.Light.Data.Finalized.Beacon)
	child.Beacon = append(child.Beacon, prefix.Beacon...)
	if between.Anchor.Number > parent.Number {
		child.Execution = append(slices.Clone(child.Execution), between.History.Evidence.Header)
		child.Execution = append(child.Execution, prefix.Execution...)
	}
	return &child
}

// RepairCoverage resolves a pending observation using an exported interval that
// demonstrably joins a retained checkpoint. It never moves the collection tip.
func (a *Archive) RepairCoverage(start Evidence, histories []History) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.CheckActive(); err != nil {
		return err
	}
	state, ok, err := readArchiveValue[archiveCursor](a.db, cursorKey)
	if err != nil || !ok {
		return errors.Join(err, ErrCoverageMissing)
	}
	if err := a.checkAuthority(); err != nil {
		return err
	}
	floor, err := a.verifiedFloor(state.Floor)
	if err != nil {
		return err
	}
	pending, ok, err := readArchiveValue[archivedAnchor](a.db, pendingKey)
	if err != nil || !ok {
		return errors.Join(err, errors.New("no delayed L1 observation awaiting coverage"))
	}
	if err := a.verifyEndpoint(pending); err != nil {
		return err
	}
	contradiction, err := a.repairOverlap(start, histories, pending.Anchor, floor)
	if err != nil {
		return err
	}
	b := a.db.NewBatch()
	defer b.Close()
	if contradiction {
		if err := a.putConflict(b, pending); err != nil {
			return err
		}
	} else if err := putArchiveValue(b, repairedKey, pending); err != nil {
		return err
	}
	if err := b.Delete(pendingKey); err != nil {
		return err
	}
	if err := a.commit(b); err != nil {
		return err
	}
	if contradiction {
		return ErrFinalityConflict
	}
	return nil
}

func (a *Archive) repairOverlap(start Evidence, histories []History, pending, floor Anchor) (bool, error) {
	parent, err := Authenticate(a.authority, start)
	if err != nil {
		return false, err
	}
	if parent.BeaconSlot > pending.BeaconSlot {
		return false, ErrCoverageMissing
	}
	resolved := parent.BeaconSlot == pending.BeaconSlot
	var contradiction bool
	if resolved {
		_, err := pending.CompareFinalized(parent)
		contradiction = errors.Is(err, ErrFinalityConflict)
	}
	joined := sameFinalized(parent, floor)
	for _, h := range histories {
		child, err := h.Successor(a.authority, parent)
		if err != nil {
			return false, err
		}
		if parent.BeaconSlot < pending.BeaconSlot && pending.BeaconSlot <= child.BeaconSlot {
			resolved = true
			contradiction = !h.Contains(pending)
		}
		if parent.BeaconSlot < floor.BeaconSlot && floor.BeaconSlot <= child.BeaconSlot {
			joined = h.Contains(floor)
		}
		parent = child
	}
	if !joined || !resolved {
		return false, ErrCoverageMissing
	}
	return contradiction, nil
}

func sameFinalized(left, right Anchor) bool {
	order, err := left.CompareFinalized(right)
	return err == nil && order == 0
}
