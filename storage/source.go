package storage

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
)

var ErrPublishedSourceMissing = errors.New("missing published source interval")

const publishedSourcePrefix = "l1-published-slot/"

// A CL-only UPDATE does not advance publication. Keep one reference to
// the highest such observation until a published interval covers its slot.
// This is evidence for conflict checks, never a proposal for local signing.
const replayCandidateKey = "l1-replay-candidate"

func replayCandidate(db ethdb.KeyValueReader) (slot, height uint64, err error) {
	raw, err := readOptional(db, []byte(replayCandidateKey))
	if err != nil || raw == nil {
		return 0, 0, err
	}
	if len(raw) != 16 {
		return 0, 0, errors.New("invalid replay source candidate")
	}
	return binary.BigEndian.Uint64(raw), binary.BigEndian.Uint64(raw[8:]), nil
}

// IndexReplayCandidate shares the publication batch with the replayed height.
func IndexReplayCandidate(db ethdb.KeyValueReader, batch ethdb.Batch, slot, height uint64, published bool) error {
	previous, _, err := replayCandidate(db)
	if err != nil || previous > slot {
		return err
	}
	if published {
		if previous == 0 {
			return nil
		}
		return batch.Delete([]byte(replayCandidateKey))
	}
	var ref [16]byte
	binary.BigEndian.PutUint64(ref[:], slot)
	binary.BigEndian.PutUint64(ref[8:], height)
	return batch.Put([]byte(replayCandidateKey), ref[:])
}

// ReplayCandidate returns the existing archived opening above the installed publication.
func ReplayCandidate(db ethdb.KeyValueReader, publishedSlot uint64) ([]byte, error) {
	slot, height, err := replayCandidate(db)
	if err != nil || slot <= publishedSlot {
		return nil, err
	}
	ref, err := ReadRequired(db, ArchiveSourceKey(height))
	if err != nil {
		return nil, err
	}
	return ReadRequired(db, ref)
}

func SourceInputKey(root common.Hash) []byte {
	return append([]byte("l1-input/"), root[:]...)
}

func observedSourceKey(parent common.Hash) []byte {
	return append([]byte("l1-proposal/"), parent[:]...)
}

const (
	sourceWitnessPrefix = "l1-history/"
	sourceRefPrefix     = "l1-history-ref/"
)

func sourceKey(prefix string, parent, child common.Hash) []byte {
	key := append([]byte(prefix), parent[:]...)
	return append(key, child[:]...)
}

func SourceWitnessKey(parent, child common.Hash) []byte {
	return sourceKey(sourceWitnessPrefix, parent, child)
}

func ReplaySourceKey(parent, child common.Hash) []byte {
	return sourceKey("replay-source/", parent, child)
}

func LatestObservedSource(db ethdb.KeyValueReader, parent common.Hash) (common.Hash, bool, error) {
	key := observedSourceKey(parent)
	exists, err := db.Has(key)
	if err != nil || !exists {
		return common.Hash{}, false, err
	}
	raw, err := db.Get(key)
	return common.BytesToHash(raw), true, err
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
	if err := b.Put(sourceKey(sourceRefPrefix, parent, root), witnessKey); err != nil {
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
}

func PublishedSource(db SourceReader, slot uint64) ([]byte, error) {
	interval := db.NewIterator([]byte(publishedSourcePrefix), binary.BigEndian.AppendUint64(nil, slot))
	defer interval.Release()
	if !interval.Next() {
		if err := interval.Error(); err != nil {
			return nil, err
		}
		return nil, ErrPublishedSourceMissing
	}
	return db.Get(interval.Value())
}

// HasArchivedSourceHistory reports an exact durable replay or staged proof.
func HasArchivedSourceHistory(db ethdb.KeyValueReader, parent, child common.Hash) (bool, error) {
	has, err := db.Has(ReplaySourceKey(parent, child))
	if err != nil || has {
		return has, err
	}
	return db.Has(sourceKey(sourceRefPrefix, parent, child))
}

// ReadSourceHistory reads the installed replay copy of a source history, else
// the staged proof its reference names. A history held by neither is
// ErrMissingRow.
func ReadSourceHistory(db ethdb.KeyValueReader, parent, child common.Hash) (history []byte, carried bool, err error) {
	replay := ReplaySourceKey(parent, child)
	installed, err := db.Has(replay)
	if err != nil {
		return nil, false, err
	}
	if installed {
		history, err := ReadRequired(db, replay)
		return history, false, err
	}
	ref, err := ReadRequired(db, sourceKey(sourceRefPrefix, parent, child))
	if err != nil {
		return nil, false, err
	}
	history, err = ReadRequired(db, ref)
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
	refKey := sourceKey(sourceRefPrefix, parent, child)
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
	if err := batch.Put(slotKey, installed); err != nil {
		return err
	}
	raw, err := db.Get(observedSourceKey(parent))
	if err != nil {
		return err
	}
	tip := common.BytesToHash(raw)
	if tip == child {
		return nil
	}
	ref, err := db.Get(sourceKey(sourceRefPrefix, parent, tip))
	if err != nil {
		return err
	}
	if err = batch.Put(sourceKey(sourceRefPrefix, child, tip), ref); err != nil {
		return err
	}
	return batch.Put(observedSourceKey(child), tip[:])
}
