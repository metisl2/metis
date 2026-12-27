package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
)

func CompactSourceHistory(db ethdb.Compacter, start, end uint64) error {
	if err := db.Compact(ArchiveSourceKey(start), append(ArchiveSourceKey(end), 0)); err != nil {
		return err
	}
	for _, prefix := range []string{replaySourcePrefix, sourceWitnessPrefix, sourceRefPrefix, sourceOwnerPrefix, proposalSourcePrefix, publishedSourcePrefix} {
		limit := []byte(prefix)
		limit[len(limit)-1]++ // All prefixes end with '/'.
		if err := db.Compact([]byte(prefix), limit); err != nil {
			return err
		}
	}
	return nil
}

// SourceUse comes from an authenticated installed UPDATE. Deferred uses
// reopen a staged candidate after the height's direct link was retired.
type SourceUse struct {
	Height, Slot uint64
	Parent, Plan common.Hash
	Deferred     bool
}

type SourceRelease struct {
	Released, Retained, Bytes uint64
	Deferred                  []uint64
}

type sourceObject struct {
	use          SourceUse
	held, active bool
	links        [][]byte
}

// ReleaseSourceHistory stages the complete change in the caller's CL batch.
// Heights own replay-source values, and multiple carried proposals can own
// the same l1-history value. The rolling collector has a separate namespace.
func ReleaseSourceHistory(ctx context.Context, db ethdb.KeyValueStore, rows ethdb.Batch, uses []SourceUse, live common.Hash, preserve bool) (SourceRelease, error) {
	var out SourceRelease
	if len(uses) == 0 {
		return out, nil
	}
	objects := make(map[string]*sourceObject)
	unlink := make(map[uint64][]byte)
	for _, use := range uses {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if err := collectSourceUse(db, objects, unlink, use, preserve); err != nil {
			return out, err
		}
	}
	if err := checkSourceOwners(ctx, db, objects, unlink, live); err != nil {
		return out, err
	}
	for h, owner := range unlink {
		if err := rows.Delete(owner); err != nil {
			return out, err
		}
		if err := rows.Delete(ArchiveSourceKey(h)); err != nil {
			return out, err
		}
	}
	for key, object := range objects {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if err := out.stageObject(db, rows, []byte(key), object); err != nil {
			return out, err
		}
	}
	slices.Sort(out.Deferred)
	return out, nil
}

func collectSourceUse(db ethdb.KeyValueReader, objects map[string]*sourceObject, unlink map[uint64][]byte, use SourceUse, preserve bool) error {
	if !use.Deferred {
		key := ReplaySourceKey(use.Parent, use.Plan)
		ref, err := db.Get(ArchiveSourceKey(use.Height))
		if err != nil || !bytes.Equal(ref, key) {
			return errors.Join(err, errors.New("installed history reference changed"))
		}
		owner := sourceOwnerKey(use.Height, use.Parent, use.Plan)
		if ok, err := db.Has(owner); err != nil || !ok {
			return errors.Join(err, errors.New("missing installed history owner"))
		}
		if !preserve {
			unlink[use.Height] = owner
		}
		objects[string(key)] = &sourceObject{use: use, held: preserve}
	}
	ref, err := readOptional(db, sourceRefKey(use.Parent, use.Plan))
	if err != nil {
		return err
	}
	if ref == nil {
		// A retry after the candidate and its locator were released is a
		// no-op. A live locator without its interval is an incomplete handoff.
		if use.Deferred {
			current, ok, err := LatestObservedSource(db, use.Parent)
			if err != nil || ok && current == use.Plan {
				return errors.Join(err, errors.New("missing deferred source reference"))
			}
		}
		return nil
	}
	if len(ref) != len(sourceWitnessPrefix)+2*common.HashLength || !bytes.HasPrefix(ref, []byte(sourceWitnessPrefix)) || !bytes.HasSuffix(ref, use.Plan[:]) {
		return errors.New("invalid staged source reference")
	}
	if prior := objects[string(ref)]; prior != nil {
		if prior.use.Slot != use.Slot {
			return errors.New("inconsistent staged source slot")
		}
		prior.held = prior.held || preserve && !use.Deferred
		return nil
	}
	objects[string(ref)] = &sourceObject{use: use, held: preserve && !use.Deferred}
	return nil
}

// A proof can be carried across parents and reused by several heights.
// Inspect every link of the affected Plans, including links outside this batch.
func checkSourceOwners(ctx context.Context, db ethdb.KeyValueStore, objects map[string]*sourceObject, unlink map[uint64][]byte, live common.Hash) error {
	seen := make(map[common.Hash]bool)
	for _, obj := range objects {
		plan := obj.use.Plan
		if !seen[plan] {
			if err := checkPlanOwners(ctx, db, objects, unlink, live, plan); err != nil {
				return err
			}
			seen[plan] = true
		}
	}
	return nil
}

func checkPlanOwners(ctx context.Context, db ethdb.KeyValueStore, objects map[string]*sourceObject, unlink map[uint64][]byte, live, plan common.Hash) error {
	staged := make(map[common.Hash]*sourceObject)
	prefix := append([]byte(sourceRefPrefix), plan[:]...)
	refs := db.NewIterator(prefix, nil)
	defer refs.Release()
	for refs.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		o := objects[string(refs.Value())]
		if o == nil {
			continue
		}
		k := refs.Key()
		if len(k) != len(prefix)+common.HashLength || !bytes.HasPrefix(refs.Value(), []byte(sourceWitnessPrefix)) {
			return errors.New("invalid shared source reference")
		}
		parent := common.Hash(k[len(prefix):])
		staged[parent] = o
		o.links = append(o.links, bytes.Clone(k))
		proposal, ok, err := LatestObservedSource(db, parent)
		if err != nil {
			return err
		}
		if ok && proposal == plan {
			o.links = append(o.links, observedSourceKey(parent))
			o.active = o.active || parent == live
		}
	}
	if err := refs.Error(); err != nil {
		return err
	}
	prefix = append([]byte(sourceOwnerPrefix), plan[:]...)
	owners := db.NewIterator(prefix, nil)
	defer owners.Release()
	for owners.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		k := owners.Key()
		if len(k) != len(prefix)+common.HashLength+8 {
			return errors.New("invalid installed source owner")
		}
		h := binary.BigEndian.Uint64(k[len(k)-8:])
		if bytes.Equal(unlink[h], k) {
			continue
		}
		parent := common.Hash(k[len(prefix) : len(k)-8])
		key := ReplaySourceKey(parent, plan)
		if ref, err := db.Get(ArchiveSourceKey(h)); err != nil || !bytes.Equal(ref, key) {
			return errors.Join(err, errors.New("inconsistent installed source owner"))
		}
		if o := objects[string(key)]; o != nil {
			o.held = true
		}
		if o := staged[parent]; o != nil {
			o.held = true
		}
	}
	return owners.Error()
}

func (r *SourceRelease) stageObject(db ethdb.KeyValueReader, rows ethdb.Batch, key []byte, o *sourceObject) error {
	raw, err := db.Get(key)
	if err != nil || len(raw) == 0 {
		return errors.Join(err, errors.New("missing referenced history proof"))
	}
	slotKey := binary.BigEndian.AppendUint64([]byte(publishedSourcePrefix), o.use.Slot)
	index, err := readOptional(db, slotKey)
	if err != nil {
		return err
	}
	if bytes.Equal(index, key) {
		if bytes.HasPrefix(key, []byte(sourceWitnessPrefix)) {
			// Snapshot imports own their original native proof independently.
			o.held = true
		} else {
			o.links = append(o.links, slotKey)
		}
	}
	if o.held || o.active {
		r.Retained++
		if o.active && !o.held {
			r.Deferred = append(r.Deferred, o.use.Height)
		}
		return nil
	}
	for _, link := range o.links {
		if err := rows.Delete(link); err != nil {
			return err
		}
	}
	if err := rows.Delete(key); err != nil {
		return err
	}
	r.Released++
	r.Bytes += uint64(len(raw))
	return nil
}
