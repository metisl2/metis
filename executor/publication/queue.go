package publication

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/l1source"
)

// Task is a frozen reference to durable staging bytes from the finality producer.
type Task struct {
	Manifest   Manifest `json:"manifest"`
	Height     uint64   `json:"height,string"`
	Stage      string   `json:"stage"`
	FinalEpoch bool     `json:"finalEpoch"`
}

type candidate struct {
	Task     Task
	Deadline time.Time
}

func collectKey(t Task) []byte {
	return []byte(fmt.Sprintf("collect/%d/%s/%020d", t.Manifest.TileFormatVersion, t.Manifest.Tree, t.Manifest.Epoch))
}

func jobKey(t Task) []byte       { return []byte("frozen/" + t.Manifest.RootRef.Hex()) }
func completedKey(t Task) []byte { return []byte("done/" + t.Manifest.RootRef.Hex()) }

func taskValue[T any](db *pebble.DB, key []byte) (T, bool, error) {
	var v T
	raw, c, err := db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return v, false, nil
	}
	if err != nil {
		return v, false, err
	}
	defer func() { _ = c.Close() }()
	err = json.Unmarshal(raw, &v)
	return v, true, err
}

// Observe is called by the single coordinator. A later candidate may coalesce
// before its original deadline. Frozen tasks retain their exact RootRef.
func Observe(db *pebble.DB, t Task, now time.Time, collect time.Duration) error {
	if collect < 0 || t.Manifest.Count == 0 || t.Stage == "" {
		return errors.New("incomplete publication task")
	}
	if _, ok, err := taskValue[Task](db, completedKey(t)); err != nil || ok {
		return err
	}
	if _, ok, err := taskValue[Task](db, jobKey(t)); err != nil || ok {
		return err
	}
	key := collectKey(t)
	prior, ok, err := taskValue[candidate](db, key)
	if err != nil {
		return err
	}
	b := db.NewBatch()
	defer func() { _ = b.Close() }()
	if err := collectTask(b, key, prior, ok, t, now, collect); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

// Promote freezes an already exposed reference independently of newer
// candidates. Only an identical collection entry is superseded.
func Promote(db *pebble.DB, t Task) error {
	if _, ok, err := taskValue[Task](db, completedKey(t)); err != nil || ok {
		return err
	}
	if _, ok, err := taskValue[Task](db, jobKey(t)); err != nil || ok {
		return err
	}
	_, err := freezeReference(db, t)
	return err
}

// Drain processes only active candidates and unfinished jobs. Completion is
// recorded after both discovery indexes are reconciled. Independent roots
// continue when an origin, an indexed height or a proof is unavailable.
func (p Publisher) Drain(ctx context.Context, work string, now time.Time, timeout time.Duration) error {
	return drain(ctx, p.Ledger, now, func(ctx context.Context, t Task) error {
		jobCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if err := p.publishRetained(jobCtx, work, t); err != nil {
			if errors.Is(err, l1source.ErrFinalityConflict) {
				return Stop(p.Ledger, t.Manifest.RootRef.Hex(), err)
			}
			return err
		}
		log.Printf("published RootRef %s at H%d", t.Manifest.RootRef, t.Height)
		return nil
	})
}

func drain(ctx context.Context, db *pebble.DB, now time.Time, publish func(context.Context, Task) error) error {
	if err := freezeDue(db, now); err != nil {
		return err
	}
	jobs, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte("frozen/"), UpperBound: []byte("frozen0")})
	if err != nil {
		return err
	}
	defer func() { _ = jobs.Close() }()
	var faults []error
	for jobs.First(); jobs.Valid(); jobs.Next() {
		if err = ctx.Err(); err != nil {
			return err
		}
		var t Task
		if err = json.Unmarshal(jobs.Value(), &t); err != nil {
			return err
		}
		result := publish(ctx, t)
		if result != nil {
			faults = append(faults, fmt.Errorf("%s: %w", t.Manifest.RootRef, result))
			if errors.Is(result, l1source.ErrFinalityConflict) {
				return errors.Join(faults...)
			}
			continue
		}
		err = finishTask(db, t, jobs.Value())
		if err != nil {
			return err
		}
	}
	return errors.Join(append(faults, jobs.Error())...)
}

func freeze(b *pebble.Batch, t Task) error {
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return b.Set(jobKey(t), raw, nil)
}

func collectTask(b *pebble.Batch, key []byte, prior candidate, ok bool, t Task, now time.Time, collect time.Duration) error {
	if ok && prior.Task.Manifest.Count == t.Manifest.Count && prior.Task.Manifest.RootIdentity != t.Manifest.RootIdentity {
		return errors.New("conflicting publication candidate")
	}
	// Another evidence bundle for exactly this root must remain independently discoverable.
	alternate := ok && prior.Task.Manifest.RootIdentity == t.Manifest.RootIdentity && prior.Task.Manifest.RootRef != t.Manifest.RootRef
	if alternate || (ok && !now.Before(prior.Deadline)) {
		if err := freeze(b, prior.Task); err != nil {
			return err
		}
		if err := b.Delete(key, nil); err != nil {
			return err
		}
		if prior.Task.Manifest.RootRef == t.Manifest.RootRef {
			return nil
		}
		ok = alternate && now.Before(prior.Deadline)
	}
	if ok && prior.Task.Manifest.Count > t.Manifest.Count && !t.FinalEpoch {
		return nil
	}
	deadline := now.Add(collect)
	if ok {
		deadline = prior.Deadline
	}
	return scheduleCandidate(b, key, t, now, deadline)
}

func freezeDue(db *pebble.DB, now time.Time) error {
	due, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte("collect/"), UpperBound: []byte("collect0")})
	if err != nil {
		return err
	}
	for due.First(); due.Valid(); due.Next() {
		var c candidate
		if err = json.Unmarshal(due.Value(), &c); err != nil {
			break
		}
		if c.Deadline.After(now) {
			continue
		}
		raw, e := json.Marshal(c.Task)
		if e != nil {
			err = e
			break
		}
		b := db.NewBatch()
		err = b.Set(jobKey(c.Task), raw, nil)
		if err == nil {
			err = b.Delete(due.Key(), nil)
		}
		if err == nil {
			err = b.Commit(pebble.Sync)
		}
		_ = b.Close()
		if err != nil {
			break
		}
	}
	err = errors.Join(err, due.Error(), due.Close())
	if err != nil {
		return err
	}
	return nil
}

func scheduleCandidate(b *pebble.Batch, key []byte, t Task, now, deadline time.Time) error {
	if t.FinalEpoch || !deadline.After(now) {
		if err := freeze(b, t); err != nil {
			return err
		}
		if err := b.Delete(key, nil); err != nil {
			return err
		}
	} else {
		raw, err := json.Marshal(candidate{t, deadline})
		if err != nil {
			return err
		}
		if err := b.Set(key, raw, nil); err != nil {
			return err
		}
	}

	return nil
}

func StagedEpochsKey(domain common.Hash) []byte {
	return append([]byte("staged-epochs/"), domain[:]...)
}

func finishTask(db *pebble.DB, t Task, raw []byte) error {
	b := db.NewBatch()
	defer func() { _ = b.Close() }()
	key := completedKey(t)
	if err := b.Set(key, raw, nil); err != nil {
		return err
	}
	if err := b.Delete(jobKey(t), nil); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}
