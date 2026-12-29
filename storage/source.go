package storage

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
)

var ErrPublishedSourceMissing = errors.New("missing published source interval")

const (
	publishedSourcePrefix = "l1-published-slot/"
	replayEndpointPrefix  = "l1-replay-endpoint/"
	replaySourcePrefix    = "replay-source/"
	proposalSourcePrefix  = "l1-proposal/"
)

func SourceInputKey(root common.Hash) []byte {
	return append([]byte("l1-input/"), root[:]...)
}

func observedSourceKey(parent common.Hash) []byte {
	return append([]byte(proposalSourcePrefix), parent[:]...)
}

const (
	sourceWitnessPrefix = "l1-history/"
	sourceRefPrefix     = "l1-history-by-plan/"
	sourceOwnerPrefix   = "replay-source-owner/"
)

func sourceKey(prefix string, parent, child common.Hash) []byte {
	key := append([]byte(prefix), parent[:]...)
	return append(key, child[:]...)
}

func SourceWitnessKey(parent, child common.Hash) []byte {
	return sourceKey(sourceWitnessPrefix, parent, child)
}

func ReplaySourceKey(parent, child common.Hash) []byte {
	return sourceKey(replaySourcePrefix, parent, child)
}

// Group carried proposals and installed owners by Plan. Retirement only
// visits the Plans whose references are changing in the current batch.
func sourceRefKey(parent, plan common.Hash) []byte {
	return sourceKey(sourceRefPrefix, plan, parent)
}

func sourceOwnerKey(height uint64, parent, plan common.Hash) []byte {
	return binary.BigEndian.AppendUint64(sourceKey(sourceOwnerPrefix, plan, parent), height)
}

// LinkReplaySource stages both directions of a native UPDATE association.
func LinkReplaySource(rows ethdb.KeyValueWriter, height uint64, parent, plan common.Hash) error {
	if err := rows.Put(ArchiveSourceKey(height), ReplaySourceKey(parent, plan)); err != nil {
		return err
	}
	return rows.Put(sourceOwnerKey(height, parent, plan), nil)
}

// StoreReplaySource stages the already verified candidate preimage, including
// a CL-only retry. Only a separately retained native history earns a reference.
func StoreReplaySource(rows ethdb.KeyValueWriter, replay *protocol.PublicReplay, parent common.Hash, input []byte, native bool) error {
	update, _ := replay.Publication(parent)
	if !update {
		if len(input) != 0 {
			return errors.New("unexpected inherited anchor preimage")
		}
		return nil
	}
	if len(input) == 0 {
		return errors.New("missing update anchor preimage")
	}
	plan := replay.Body().BuildContext().PublicationPlan
	if err := rows.Put(SourceInputKey(plan), input); err != nil {
		return err
	}
	if native {
		return LinkReplaySource(rows, replay.Header().Height, parent, plan)
	}
	return nil
}

func LatestObservedSource(db ethdb.KeyValueReader, parent common.Hash) (common.Hash, bool, error) {
	key := observedSourceKey(parent)
	exists, err := db.Has(key)
	if err != nil || !exists {
		return common.Hash{}, false, err
	}
	raw, err := db.Get(key)
	if err != nil || len(raw) != common.HashLength {
		return common.Hash{}, false, errors.Join(err, errors.New("invalid observed source locator"))
	}
	return common.Hash(raw), true, nil
}

func StoreSource(db ethdb.KeyValueStore, parent, root, newest common.Hash, input, history []byte) error {
	b := db.NewBatch()
	defer b.Close()
	if err := b.Put(SourceInputKey(root), input); err != nil {
		return err
	}
	witnessKey := SourceWitnessKey(parent, root)
	if err := b.Put(witnessKey, history); err != nil {
		return err
	}
	if err := b.Put(sourceRefKey(parent, root), witnessKey); err != nil {
		return err
	}
	if err := b.Put(observedSourceKey(parent), newest[:]); err != nil {
		return err
	}
	if err := b.Write(); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

type SourceReader interface {
	ethdb.KeyValueReader
	ethdb.Iteratee
	ethdb.ReverseIteratee
}

// A replay endpoint records an authenticated fact, not a native Observation
// or a promise of ancestry coverage. Repeated candidates share one locator.
func IndexReplayEndpoint(db ethdb.Iteratee, rows ethdb.KeyValueWriter, slot, height uint64) error {
	if height == 0 {
		return errors.New("invalid replay endpoint height")
	}
	prefix := []byte(replayEndpointPrefix)
	start := binary.BigEndian.AppendUint64(nil, slot)
	it := db.NewIterator(prefix, start)
	defer it.Release()
	raw := binary.BigEndian.AppendUint64(nil, height)
	if it.Next() {
		if len(it.Key()) != len(prefix)+8 {
			return errors.New("invalid replay endpoint key")
		}
		first, earliest, err := replayEndpointBounds(it.Value())
		if err != nil || first > height {
			return errors.Join(err, errors.New("invalid replay endpoint height"))
		}
		if binary.BigEndian.Uint64(it.Key()[len(prefix):]) == slot {
			return checkEndpointOverlap(it, first, earliest) // Keep the first occurrence.
		}
		// An earlier CL-only UPDATE reached a later slot. Store the first
		// height that reached or passed this slot, inherited from the next
		// higher endpoint. Later installs cannot lower that bound.
		raw = binary.BigEndian.AppendUint64(raw, earliest)
	}
	if err := it.Error(); err != nil {
		return err
	}
	return rows.Put(append(prefix, start...), raw)
}

// The optional second height is present only for out-of-order endpoints.
// It bounds the search for an overlapping native interval, never its trust.
func replayEndpointBounds(raw []byte) (first, earliest uint64, err error) {
	if len(raw) != 8 && len(raw) != 16 {
		return 0, 0, errors.New("invalid replay endpoint locator")
	}
	first = binary.BigEndian.Uint64(raw)
	earliest = first
	if len(raw) == 16 {
		earliest = binary.BigEndian.Uint64(raw[8:])
		if earliest >= first {
			return 0, 0, errors.New("invalid replay endpoint overlap")
		}
	}
	if earliest == 0 {
		return 0, 0, errors.New("invalid replay endpoint height")
	}
	return first, earliest, nil
}

// A slot's lower bound is the minimum of its own first occurrence and
// the next higher slot's bound. Check that relation with one iterator step.
func checkEndpointOverlap(it ethdb.Iterator, first, earliest uint64) error {
	want := first
	if it.Next() {
		if len(it.Key()) != len(replayEndpointPrefix)+8 {
			return errors.New("invalid replay endpoint key")
		}
		_, next, err := replayEndpointBounds(it.Value())
		if err != nil {
			return err
		}
		want = min(first, next)
	}
	if want != earliest {
		return errors.New("inconsistent replay endpoint overlap")
	}
	return it.Error()
}

// CheckReplayEndpoint bounds the first occurrence by the current height.
// For an earlier occurrence the caller must also match its installed Plan.
func CheckReplayEndpoint(db ethdb.Iteratee, slot, height uint64) (uint64, error) {
	prefix := []byte(replayEndpointPrefix)
	start := binary.BigEndian.AppendUint64(nil, slot)
	it := db.NewIterator(prefix, start)
	defer it.Release()
	if !it.Next() || !bytes.Equal(it.Key(), append(prefix, start...)) {
		return 0, errors.Join(it.Error(), errors.New("missing replay endpoint locator"))
	}
	first, earliest, err := replayEndpointBounds(it.Value())
	if err != nil || first > height {
		return 0, errors.Join(err, errors.New("invalid replay endpoint height"))
	}
	return first, checkEndpointOverlap(it, first, earliest)
}

// VisitReplayEndpoints returns the immediately following point, the interval
// (parent,slot], and the preceding point when the interval is empty. An exact
// match is visited only once. The caller verifies each locator against Replay.
func VisitReplayEndpoints(db SourceReader, parent, slot, head uint64, visit func(slot, height, earliest uint64) error) error {
	prefix := []byte(replayEndpointPrefix)
	start := binary.BigEndian.AppendUint64(nil, slot)
	scan := func(it ethdb.Iterator, forward bool) error {
		defer it.Release()
		for it.Next() {
			if len(it.Key()) != len(prefix)+8 {
				return errors.New("invalid replay endpoint locator")
			}
			point := binary.BigEndian.Uint64(it.Key()[len(prefix):])
			height, earliest, err := replayEndpointBounds(it.Value())
			if err != nil {
				return err
			}
			if height > head {
				continue
			}
			if forward && point == slot {
				break // The reverse scan includes an exact match.
			}
			if forward {
				if err := checkEndpointOverlap(it, height, earliest); err != nil {
					return err
				}
			}
			if err := visit(point, height, earliest); err != nil {
				return err
			}
			if forward || point <= parent {
				break
			}
		}
		return it.Error()
	}
	if err := scan(db.NewIterator(prefix, start), true); err != nil {
		return err
	}
	return scan(db.NewReverseIterator(prefix, start), false)
}

// VisitReplaySourceRefs visits only retained references that can span the
// observation. Stop once the monotonically advancing parent passes the slot.
func VisitReplaySourceRefs(db ethdb.Iteratee, base, earliest, head uint64, visit func(height uint64, parent, plan common.Hash) (bool, error)) error {
	prefix := []byte(recordSourcePrefix)
	it := db.NewIterator(prefix, binary.BigEndian.AppendUint64(nil, earliest))
	defer it.Release()
	for it.Next() {
		if len(it.Key()) != len(prefix)+8 {
			return errors.New("invalid installed source height")
		}
		h := binary.BigEndian.Uint64(it.Key()[len(prefix):])
		if h > head {
			break
		}
		if h <= base {
			continue
		}
		ref, ok := bytes.CutPrefix(it.Value(), []byte(replaySourcePrefix))
		if !ok || len(ref) != 2*common.HashLength {
			return errors.New("invalid replay source reference")
		}
		if stop, err := visit(h, common.Hash(ref), common.Hash(ref[common.HashLength:])); err != nil || stop {
			return err
		}
	}
	return it.Error()
}

// SourceInterval describes the actual stored proof, which may start
// before the parent that consumed it or after a gap in retained coverage.
type SourceInterval struct {
	Parent, Plan common.Hash
	Slot         uint64
	History      []byte
}

func PublishedSource(db SourceReader, slot uint64) (SourceInterval, error) {
	var out SourceInterval
	interval := db.NewIterator([]byte(publishedSourcePrefix), binary.BigEndian.AppendUint64(nil, slot))
	defer interval.Release()
	if !interval.Next() {
		if err := interval.Error(); err != nil {
			return out, err
		}
		return out, ErrPublishedSourceMissing
	}
	ref := interval.Value()
	suffix := bytes.TrimPrefix(ref, []byte(replaySourcePrefix))
	if len(suffix) == len(ref) {
		suffix = bytes.TrimPrefix(ref, []byte(sourceWitnessPrefix))
	}
	if len(suffix) == len(ref) || len(suffix) != 2*common.HashLength || len(interval.Key()) != len(publishedSourcePrefix)+8 {
		return out, errors.New("invalid published source reference")
	}
	out.Parent, out.Plan = common.Hash(suffix[:common.HashLength]), common.Hash(suffix[common.HashLength:])
	out.Slot = binary.BigEndian.Uint64(interval.Key()[len(publishedSourcePrefix):])
	var err error
	out.History, err = readOptional(db, ref)
	if err == nil && out.History == nil {
		return out, ErrPublishedSourceMissing
	}
	return out, err
}

// HasArchivedSourceHistory reports an exact durable replay or staged proof.
func HasArchivedSourceHistory(db ethdb.KeyValueReader, parent, child common.Hash) (bool, error) {
	has, err := db.Has(ReplaySourceKey(parent, child))
	if err != nil || has {
		return has, err
	}
	ref, err := readOptional(db, sourceRefKey(parent, child))
	if err != nil || ref == nil {
		return false, err
	}
	if !bytes.HasPrefix(ref, []byte(sourceWitnessPrefix)) || len(ref) != len(sourceWitnessPrefix)+2*common.HashLength || !bytes.HasSuffix(ref, child[:]) {
		return false, errors.New("invalid native source reference")
	}
	return db.Has(ref)
}

func ReadSourceHistory(db ethdb.KeyValueReader, parent, child common.Hash) (history []byte, carried bool, err error) {
	replay := ReplaySourceKey(parent, child)
	installed, err := db.Has(replay)
	if err != nil {
		return nil, false, err
	}
	if installed {
		history, err := db.Get(replay)
		return history, false, err
	}
	ref, err := db.Get(sourceRefKey(parent, child))
	if err != nil {
		return nil, false, err
	}
	history, err = db.Get(ref)
	return history, !bytes.Equal(ref, SourceWitnessKey(parent, child)), err
}

// IndexPublishedReplaySource points historical conflict checks at the installed
// replay proof. The rolling collector may reclaim its copy independently.
func IndexPublishedReplaySource(batch ethdb.Batch, parent, child common.Hash, slot uint64) error {
	key := binary.BigEndian.AppendUint64([]byte(publishedSourcePrefix), slot)
	return batch.Put(key, ReplaySourceKey(parent, child))
}

func IndexPublishedSource(db ethdb.KeyValueReader, batch ethdb.Batch, parent, child common.Hash, slot uint64) error {
	slotKey := binary.BigEndian.AppendUint64([]byte(publishedSourcePrefix), slot)
	refKey := sourceRefKey(parent, child)
	has, err := db.Has(refKey)
	if err != nil {
		return err
	}
	if !has {
		return IndexPublishedReplaySource(batch, parent, child, slot)
	}
	installed, err := db.Get(refKey)
	if err != nil {
		return err
	}
	return batch.Put(slotKey, installed)
}

// CarryObservedSource retains an existing verified suffix when the published
// parent moves forward. The new parent itself may have no native proof.
func CarryObservedSource(db ethdb.KeyValueReader, batch ethdb.Batch, parent, child, tip common.Hash) error {
	ref, err := db.Get(sourceRefKey(parent, tip))
	if err != nil {
		return err
	}
	if err = batch.Put(sourceRefKey(child, tip), ref); err != nil {
		return err
	}
	return batch.Put(observedSourceKey(child), tip[:])
}
