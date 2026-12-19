package publication

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/cockroachdb/pebble/v2"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/executor/indexer"
)

var ErrNoCompleted = errors.New("no retained completed publications to rebuild")

// Rebuild restores only the object coverage counters; it never rewinds queued
// responsibilities or removes remote objects. A crash can underestimate
// coverage, so a later ordinary publication rechecks the missing prefix.
func Rebuild(ctx context.Context, index *indexer.Index, ledger *pebble.DB, stores [2]Store, check RouteCheck) error {
	tasks, err := completedTasks(ledger)
	if err != nil {
		return err
	}
	prefix := fmt.Sprint(imt.TileFormatV1)
	if err = ledger.DeleteRange([]byte(prefix+"/"), []byte(prefix+"0"), pebble.Sync); err != nil {
		return err
	}
	for _, t := range tasks {
		if err = Publish(ctx, index, t.Height, t.Stage, t.Manifest, ledger, stores, false, check); err != nil {
			// A damaged public catalog may prevent the normal append. Only
			// a checked full repair may create discovery for this exact root.
			if repairErr := Publish(ctx, index, t.Height, t.Stage, t.Manifest, ledger, stores, true, check); repairErr != nil {
				return errors.Join(err, repairErr)
			}
		}
		for i, store := range stores {
			for _, dir := range catalogDirs(t.Manifest) {
				if err = store.repairCatalog(ctx, stores[1-i], dir, t.Manifest.RootRef); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func completedTasks(ledger *pebble.DB) ([]Task, error) {
	it, err := ledger.NewIter(&pebble.IterOptions{LowerBound: []byte("done/"), UpperBound: []byte("done0")})
	if err != nil {
		return nil, err
	}
	defer func() { _ = it.Close() }()
	var tasks []Task
	for it.First(); it.Valid(); it.Next() {
		var t Task
		if err = json.Unmarshal(it.Value(), &t); err != nil {
			return nil, err
		}
		if !bytes.Equal(it.Key(), completedKey(t)) || t.Manifest.TileFormatVersion != imt.TileFormatV1 {
			return nil, fmt.Errorf("invalid completed publication %s", it.Key())
		}
		tasks = append(tasks, t)
	}
	if err = it.Error(); err != nil {
		return nil, err
	}
	if len(tasks) == 0 {
		return nil, ErrNoCompleted
	}
	slices.SortStableFunc(tasks, func(a, b Task) int {
		if a.Manifest.Count < b.Manifest.Count {
			return -1
		}
		if a.Manifest.Count > b.Manifest.Count {
			return 1
		}
		return 0
	})
	return tasks, nil
}

// RunTask also freezes a one-shot invocation before it can expose the RootRef.
// After a process exit the regular service may resume its exact dependencies.
func RunTask(ctx context.Context, db *pebble.DB, t Task, publish func(context.Context, Task) error) error {
	if prior, ok, err := taskValue[Task](db, jobKey(t)); err != nil {
		return err
	} else if ok {
		if t.Manifest != prior.Manifest || t.Height != prior.Height {
			return errors.New("conflicting frozen publication")
		}
		t = prior
	}
	raw, err := freezeReference(db, t)
	if err != nil {
		return err
	}
	err = publish(ctx, t)
	if err != nil {
		return err
	}
	return finishTask(db, t, raw)
}

func freezeReference(db *pebble.DB, t Task) ([]byte, error) {
	key := collectKey(t)
	c, collecting, err := taskValue[candidate](db, key)
	if err != nil {
		return nil, err
	}
	collecting = collecting && c.Task.Manifest.RootRef == t.Manifest.RootRef
	if collecting && (c.Task.Manifest != t.Manifest || c.Task.Height != t.Height) {
		return nil, errors.New("conflicting collected publication")
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	b := db.NewBatch()
	defer func() { _ = b.Close() }()
	if err = b.Set(jobKey(t), raw, nil); err != nil {
		return nil, err
	}
	if collecting {
		if err = b.Delete(key, nil); err != nil {
			return nil, err
		}
	}
	if err = b.Commit(pebble.Sync); err != nil {
		return nil, err
	}
	return raw, nil
}
