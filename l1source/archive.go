package l1source

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
)

const (
	DefaultAnchorMaturity = time.Minute
	DefaultRetention      = 14 * 24 * time.Hour

	rollingHistoryPrefix = "l1-rolling-history/"
	entryPrefix          = rollingHistoryPrefix + "slot/"
	candidatePrefix      = rollingHistoryPrefix + "interval/"
	candidateMetaPrefix  = rollingHistoryPrefix + "interval-index/"
	pinPrefix            = rollingHistoryPrefix + "pin/"
)

var (
	ErrHistoryTooLarge = errors.New("L1 history exceeds the source evidence limit")
	ErrCoverageMissing = errors.New("coverage missing for delayed finalized L1 observation")
)

// Archive owns the rolling L1 namespace of an already-open CL database.
type Archive struct {
	db        ethdb.KeyValueStore
	authority Authority
	mu        sync.Mutex
	haltProof atomic.Pointer[History]

	// CheckInterval compares an authenticated endpoint with installed replay
	// facts. An incomplete ancestry proof is never supplied as coverage.
	CheckInterval func(parent, child Anchor, verified *History) error
}

type archivedAnchor struct {
	Anchor  Anchor
	Parent  uint64
	Seen    time.Time
	History History
}

type archiveCursor struct {
	First, Floor, Tip uint64
}

type candidateMeta struct {
	Slot uint64
	Seen time.Time
}

type candidate struct {
	candidateMeta
	Raw json.RawMessage
}

var (
	authorityKey = []byte(rollingHistoryPrefix + "authority")
	cursorKey    = []byte(rollingHistoryPrefix + "cursor")
	pendingKey   = []byte(rollingHistoryPrefix + "pending")
	repairedKey  = []byte(rollingHistoryPrefix + "repaired")
	conflictKey  = []byte(rollingHistoryPrefix + "conflict")
)

func NewArchive(db ethdb.KeyValueStore, authority Authority) *Archive {
	return &Archive{db: db, authority: authority}
}

func slotKey(slot uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(entryPrefix), slot)
}

func intervalKey(parent, child common.Hash) []byte {
	key := append([]byte(candidatePrefix), parent[:]...)
	return append(key, child[:]...)
}

func pinKey(height uint64, auction common.Hash) []byte {
	return append(binary.BigEndian.AppendUint64([]byte(pinPrefix), height), auction[:]...)
}

func readArchiveValue[T any](db ethdb.KeyValueReader, key []byte) (value T, present bool, err error) {
	present, err = db.Has(key)
	if err != nil || !present {
		return value, present, err
	}
	raw, err := db.Get(key)
	if err != nil {
		return value, false, err
	}
	err = json.Unmarshal(raw, &value)
	return value, err == nil, err
}

func putArchiveValue[T any](batch ethdb.Batch, key []byte, value T) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return batch.Put(key, raw)
}

func (a *Archive) commit(batch ethdb.Batch) error {
	if err := batch.Write(); err != nil {
		return err
	}
	return a.db.SyncKeyValue()
}

func (a *Archive) entry(slot uint64) (archivedAnchor, error) {
	v, ok, err := readArchiveValue[archivedAnchor](a.db, slotKey(slot))
	if err == nil && !ok {
		err = fmt.Errorf("missing L1 archive checkpoint at slot %d", slot)
	}
	return v, err
}

func (a *Archive) Tip() (Anchor, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	state, ok, err := readArchiveValue[archiveCursor](a.db, cursorKey)
	if err != nil || !ok {
		return Anchor{}, false, err
	}
	if err := a.checkAuthority(); err != nil {
		return Anchor{}, false, err
	}
	v, err := a.entry(state.Tip)
	return v.Anchor, err == nil, err
}

func (a *Archive) checkAuthority() error {
	raw, err := a.db.Get(authorityKey)
	if err != nil {
		return err
	}
	configured, err := json.Marshal(a.authority)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, configured) {
		return errors.New("L1 archive belongs to a different Ethereum Authority")
	}
	return nil
}

// CheckActive gates new signing and archive writes once authenticated conflict
// evidence has been persisted.
func (a *Archive) CheckActive() error {
	if a.haltProof.Load() != nil {
		return ErrFinalityConflict
	}
	conflict, err := a.db.Has(conflictKey)
	if conflict {
		return ErrFinalityConflict
	}
	return err
}

func (a *Archive) putConflict(batch ethdb.Batch, entry archivedAnchor) error {
	// Stop new activity even when the storage device fails to record the proof.
	a.haltProof.CompareAndSwap(nil, &entry.History)
	return putArchiveValue(batch, conflictKey, entry)
}

func (a *Archive) append(state archiveCursor, previous *archivedAnchor, v archivedAnchor, clearPending bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.CheckActive(); err != nil {
		return err
	}
	b := a.db.NewBatch()
	defer b.Close()
	if previous == nil {
		if err := putArchiveValue(b, authorityKey, a.authority); err != nil {
			return err
		}
		state = archiveCursor{First: v.Anchor.BeaconSlot, Floor: v.Anchor.BeaconSlot}
	} else {
		pending, err := a.db.Has(pendingKey)
		if err != nil {
			return err
		}
		if pending {
			return ErrCoverageMissing
		}
		// Retention can advance the floor while the RPC request is outstanding.
		current, found, err := readArchiveValue[archiveCursor](a.db, cursorKey)
		if err != nil || !found || current.Tip != previous.Anchor.BeaconSlot {
			return errors.Join(err, errors.New("L1 archive tip changed during collection"))
		}
		state = current
		v.Parent = previous.Anchor.BeaconSlot
	}
	state.Tip = v.Anchor.BeaconSlot
	if err := putArchiveValue(b, slotKey(state.Tip), v); err != nil {
		return err
	}
	if err := putArchiveValue(b, cursorKey, state); err != nil {
		return err
	}
	if clearPending {
		if err := b.Delete(observedKey); err != nil {
			return err
		}
	}
	return a.commit(b)
}

func (a *Archive) witness(parent, child common.Hash) (candidate, bool, error) {
	return readArchiveValue[candidate](a.db, intervalKey(parent, child))
}

func (a *Archive) HasWitness(parent, child common.Hash) (bool, error) {
	return a.db.Has(intervalKey(parent, child))
}

// Witness returns the proof for exactly the given parent and child.
func (a *Archive) Witness(parent, child common.Hash) ([]byte, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v, ok, err := a.witness(parent, child)
	return v.Raw, ok, err
}

func (a *Archive) storeWitness(base Anchor, parent, child common.Hash, h *History, v candidate) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.CheckActive(); err != nil {
		return err
	}
	key := intervalKey(parent, child)
	prefix := append([]byte(candidateMetaPrefix), parent[:]...)
	meta := append(prefix, child[:]...)
	if old, ok, err := a.witness(parent, child); err != nil {
		return err
	} else if ok {
		if bytes.Equal(old.Raw, v.Raw) {
			return nil
		}
		v.Seen = old.Seen
	}
	if err := a.checkSibling(base, parent, child, h); err != nil {
		return err
	}
	b := a.db.NewBatch()
	defer b.Close()
	if err := putArchiveValue(b, key, v); err != nil {
		return err
	}
	if err := putArchiveValue(b, meta, v.candidateMeta); err != nil {
		return err
	}
	return a.commit(b)
}

// CheckReplayWitness compares an independently verified replay witness with
// the rolling evidence for the same parent before the record is installed.
func (a *Archive) CheckReplayWitness(base Anchor, parent, child common.Hash, h *History) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.checkSibling(base, parent, child, h)
}

func (a *Archive) checkSibling(base Anchor, parent, child common.Hash, h *History) error {
	if err := a.CheckActive(); err != nil {
		return err
	}
	previous, err := LatestWitness(a.db, a.authority, base, parent, child)
	if err != nil || previous == nil {
		return err
	}
	_, err = h.CompareInterval(previous)
	if !errors.Is(err, ErrFinalityConflict) {
		return err
	}
	b := a.db.NewBatch()
	defer b.Close()
	if saveErr := a.putConflict(b, archivedAnchor{History: *h}); saveErr != nil {
		return errors.Join(err, saveErr)
	}
	return errors.Join(err, a.commit(b))
}

// LatestWitness reopens the newest native candidate for a published parent.
// A verified newest sibling covers all earlier finalized endpoints. An absent
// path or a damaged local locator is never an authenticated contradiction.
func LatestWitness(db interface {
	ethdb.KeyValueReader
	ethdb.Iteratee
}, authority Authority, base Anchor, parent, exclude common.Hash) (*History, error) {
	prefix := append([]byte(candidateMetaPrefix), parent[:]...)
	latest, ok, err := candidateBefore(db, prefix, exclude, time.Time{})
	if err != nil || !ok {
		return nil, err
	}
	old, found, err := readArchiveValue[candidate](db, intervalKey(parent, latest.root))
	if err != nil || !found {
		return nil, errors.Join(err, errors.New("missing indexed L1 candidate"))
	}
	var previous History
	if err = json.Unmarshal(old.Raw, &previous); err != nil {
		return nil, err
	}
	tip, err := previous.Successor(authority, base)
	if err != nil {
		return nil, errors.New("invalid stored sibling proof: " + err.Error())
	}
	if tip.BeaconSlot != latest.Slot {
		return nil, errors.New("stored sibling slot differs from candidate index")
	}
	return &previous, nil
}

// AcceptWitness verifies a remotely obtained witness before making it available
// to local signing. Identify computes the canonical, consensus-facing Anchor root.
func (a *Archive) AcceptWitness(parent Anchor, parentRoot, target common.Hash, raw []byte, identify func(Anchor) (common.Hash, error), now time.Time) error {
	return a.acceptWitness(parent, parentRoot, &target, raw, identify, now)
}

// OfferWitness verifies an offline candidate with no signed target yet.
func (a *Archive) OfferWitness(parent Anchor, raw []byte, identify func(Anchor) (common.Hash, error), now time.Time) error {
	root, err := identify(parent)
	if err != nil {
		return err
	}
	return a.acceptWitness(parent, root, nil, raw, identify, now)
}

func (a *Archive) acceptWitness(parent Anchor, parentRoot common.Hash, target *common.Hash, raw []byte, identify func(Anchor) (common.Hash, error), now time.Time) error {
	var h History
	if err := json.Unmarshal(raw, &h); err != nil {
		return err
	}
	// Authenticate the claimed endpoint before checking its relationship to the
	// parent. An unrelated finalized endpoint is not evidence for this request.
	child, err := Authenticate(a.authority, h.Evidence)
	if err != nil {
		return err
	}
	actual, err := identify(child)
	if err != nil || (target != nil && actual != *target) {
		return errors.Join(errors.New("L1 witness endpoint differs from signed plan"), err)
	}
	if err := a.checkInterval(parent, child, &h, h.checkSuccessor(parent, child)); err != nil {
		observation := archivedAnchor{Anchor: child, Seen: now, History: h}
		return a.recordFailure(observation, err)
	}
	return a.storeWitness(parent, parentRoot, actual, &h, candidate{candidateMeta{child.BeaconSlot, now}, raw})
}

func (a *Archive) checkInterval(parent, child Anchor, proof *History, err error) error {
	if a.CheckInterval == nil || child.BeaconSlot <= parent.BeaconSlot || errors.Is(err, ErrFinalityConflict) {
		return err
	}
	if err != nil && !errors.Is(err, ErrNotSuccessor) {
		proof = nil
	}
	if check := a.CheckInterval(parent, child, proof); check != nil {
		return check
	}
	return err
}

type indexedCandidate struct {
	root common.Hash
	candidateMeta
}

// candidateBefore selects the newest available candidate subject to an age
// cutoff and an optional excluded identity. A zero time omits the cutoff.
func candidateBefore(db ethdb.Iteratee, prefix []byte, exclude common.Hash, cutoff time.Time) (indexedCandidate, bool, error) {
	var newest indexedCandidate
	found := false
	it := db.NewIterator(prefix, nil)
	defer it.Release()
	for it.Next() {
		root := common.BytesToHash(it.Key()[len(prefix):])
		if root == exclude {
			continue
		}
		var v candidateMeta
		if err := json.Unmarshal(it.Value(), &v); err != nil {
			return newest, false, err
		}
		if !cutoff.IsZero() && v.Seen.After(cutoff) {
			continue
		}
		if !found || v.Slot > newest.Slot {
			newest, found = indexedCandidate{root, v}, true
		}
	}
	return newest, found, it.Error()
}

// Select implements Validator's local publication policy.
func (a *Archive) Select(parent common.Hash, now time.Time, maturity time.Duration) (common.Hash, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	prefix := append([]byte(candidateMetaPrefix), parent[:]...)
	newest, ok, err := candidateBefore(a.db, prefix, common.Hash{}, time.Time{})
	if err != nil || !ok {
		return common.Hash{}, false, err
	}
	cutoff := now.Add(-maturity)
	other, found, err := candidateBefore(a.db, prefix, newest.root, cutoff)
	if err != nil || found {
		return other.root, found, err
	}
	// Count identities independently of their age, because an immature
	// runner-up still prevents the latest candidate from being selected.
	_, multiple, err := candidateBefore(a.db, prefix, newest.root, time.Time{})
	return newest.root, !multiple && !newest.Seen.After(cutoff), err
}

// Pin holds the exact witness across the separate signing journal's commit.
func (a *Archive) Pin(height, attempt uint64, auction, parent, child common.Hash) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.CheckActive(); err != nil {
		return err
	}
	if parent == child {
		return nil
	}
	key := intervalKey(parent, child)
	ok, err := a.db.Has(key)
	if err != nil || !ok {
		return errors.Join(ErrCoverageMissing, err)
	}
	b := a.db.NewBatch()
	defer b.Close()
	if err := b.Put(pinKey(height, auction), append(binary.BigEndian.AppendUint64(nil, attempt), key...)); err != nil {
		return err
	}
	return a.commit(b)
}

// ReconcilePins removes reservations that never reached the signing journal.
// Call it after opening the journal and before accepting new responsibilities.
func (a *Archive) ReconcilePins(height uint64, active func(height, attempt uint64) (bool, error)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	b := a.db.NewBatch()
	defer b.Close()
	it := a.db.NewIterator([]byte(pinPrefix), nil)
	defer it.Release()
	for it.Next() {
		h := binary.BigEndian.Uint64(it.Key()[len(pinPrefix):])
		keep := false
		if h > height {
			var err error
			keep, err = active(h, binary.BigEndian.Uint64(it.Value()))
			if err != nil {
				return err
			}
		}
		if !keep {
			if err := b.Delete(it.Key()); err != nil {
				return err
			}
		}
	}
	if err := it.Error(); err != nil {
		return err
	}
	if b.ValueSize() == 0 {
		return nil
	}
	return a.commit(b)
}

// CandidateSeen reads the durable observation time used by the local Open policy.
func (a *Archive) CandidateSeen(parent, child common.Hash) (time.Time, error) {
	prefix := append([]byte(candidateMetaPrefix), parent[:]...)
	v, ok, err := readArchiveValue[candidateMeta](a.db, append(prefix, child[:]...))
	if !ok {
		return time.Time{}, errors.Join(err, ErrCoverageMissing)
	}
	return v.Seen, err
}

// Size reports logical rolling bytes, independent of Pebble's compaction lag.
func (a *Archive) Size() (bytes uint64, err error) {
	it := a.db.NewIterator([]byte(rollingHistoryPrefix), nil)
	defer it.Release()
	for it.Next() {
		bytes += uint64(len(it.Key()) + len(it.Value()))
	}
	return bytes, it.Error()
}

// Prune advances the authenticated floor and removes expired unreferenced
// intervals. Installed heights can no longer hold signing obligations.
func (a *Archive) Prune(now time.Time, retention time.Duration, height uint64, parent common.Hash) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.CheckActive(); err != nil {
		return err
	}
	b := a.db.NewBatch()
	defer b.Close()
	pinned, err := a.expirePins(b, height)
	if err != nil {
		return err
	}
	if retention > 0 {
		cutoff := now.Add(-retention)
		if err := a.expireCandidates(b, cutoff, parent, pinned); err != nil {
			return err
		}
		if err := a.advanceFloor(b, cutoff); err != nil {
			return err
		}
	}
	if b.ValueSize() == 0 {
		return nil
	}
	return a.commit(b)
}

func (a *Archive) expirePins(b ethdb.Batch, height uint64) (map[string]bool, error) {
	pinned := make(map[string]bool)
	pins := a.db.NewIterator([]byte(pinPrefix), nil)
	for pins.Next() {
		if binary.BigEndian.Uint64(pins.Key()[len(pinPrefix):]) <= height {
			if err := b.Delete(pins.Key()); err != nil {
				pins.Release()
				return nil, err
			}
		} else {
			pinned[string(pins.Value()[8:])] = true
		}
	}
	err := pins.Error()
	pins.Release()
	if err != nil {
		return nil, err
	}
	return pinned, nil
}

func (a *Archive) expireCandidates(b ethdb.Batch, cutoff time.Time, parent common.Hash, pinned map[string]bool) error {
	// Keep the oldest usable interval for the currently published parent, so
	// an outage does not remove the only bounded route forward.
	fallback, err := a.oldestCandidate(parent)
	if err != nil {
		return err
	}
	candidates := a.db.NewIterator([]byte(candidateMetaPrefix), nil)
	defer candidates.Release()
	for candidates.Next() {
		proof := append([]byte(candidatePrefix), candidates.Key()[len(candidateMetaPrefix):]...)
		if pinned[string(proof)] || bytes.Equal(candidates.Key(), fallback) {
			continue
		}
		var v candidateMeta
		if err := json.Unmarshal(candidates.Value(), &v); err != nil {
			return err
		}
		if !v.Seen.After(cutoff) {
			if err := b.Delete(candidates.Key()); err != nil {
				return err
			}
			if err := b.Delete(proof); err != nil {
				return err
			}
		}
	}
	if err := candidates.Error(); err != nil {
		return err
	}
	return nil
}

func (a *Archive) oldestCandidate(parent common.Hash) ([]byte, error) {
	var fallback []byte
	var fallbackSlot uint64
	active := append([]byte(candidateMetaPrefix), parent[:]...)
	it := a.db.NewIterator(active, nil)
	defer it.Release()
	for it.Next() {
		var v candidateMeta
		if err := json.Unmarshal(it.Value(), &v); err != nil {
			return nil, err
		}
		if fallback == nil || v.Slot < fallbackSlot {
			fallback, fallbackSlot = bytes.Clone(it.Key()), v.Slot
		}
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	return fallback, nil
}

func (a *Archive) advanceFloor(b ethdb.Batch, cutoff time.Time) error {
	state, ok, err := readArchiveValue[archiveCursor](a.db, cursorKey)
	if err != nil {
		return err
	}
	pending, err := a.db.Has(pendingKey)
	if err != nil {
		return err
	}
	if !ok || pending || state.Floor >= state.Tip {
		return nil
	}
	entries := a.db.NewIterator([]byte(entryPrefix), binary.BigEndian.AppendUint64(nil, state.Floor))
	defer entries.Release()
	var floor archivedAnchor
	for entries.Next() {
		var v archivedAnchor
		if err := json.Unmarshal(entries.Value(), &v); err != nil {
			return err
		}
		floor = v
		if v.Anchor.BeaconSlot == state.Tip || v.Seen.After(cutoff) {
			break
		}
		if err := b.Delete(entries.Key()); err != nil {
			return err
		}
	}
	if err := entries.Error(); err != nil {
		return err
	}
	if floor.Anchor.BeaconSlot <= state.Floor {
		return nil
	}
	state.Floor = floor.Anchor.BeaconSlot
	floor.Parent = 0
	floor.History.Beacon, floor.History.Execution = nil, nil
	if err := putArchiveValue(b, slotKey(state.Floor), floor); err != nil {
		return err
	}
	return putArchiveValue(b, cursorKey, state)
}

// Checkpoint returns the finality evidence for the oldest retained Anchor.
func (a *Archive) Checkpoint() (Evidence, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	state, ok, err := readArchiveValue[archiveCursor](a.db, cursorKey)
	if err != nil || !ok {
		return Evidence{}, errors.Join(err, errors.New("L1 archive has no verified starting point"))
	}
	v, err := a.entry(state.Floor)
	return v.History.Evidence, err
}

// Count reports retained successor intervals, excluding the floor.
func (a *Archive) Count() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	it := a.db.NewIterator([]byte(entryPrefix), nil)
	defer it.Release()
	count := 0
	for it.Next() {
		count++
	}
	return max(0, count-1), it.Error()
}
