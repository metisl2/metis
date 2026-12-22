package publication

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/executor/imt"
)

var ErrNoCompleted = errors.New("no retained completed publications to rebuild")

// rebuildArchive restores only the object coverage counters; it never rewinds queued
// responsibilities or removes remote objects. A crash can underestimate
// coverage, so a later ordinary publication rechecks the missing prefix.
func (p Publisher) rebuildArchive(ctx context.Context, work string) error {
	ledger := p.Ledger
	tasks, err := completedTasks(ledger)
	if err != nil {
		return err
	}
	prefix := fmt.Sprint(imt.TileFormatV1)
	if err = ledger.DeleteRange([]byte(prefix+"/"), []byte(prefix+"0"), pebble.Sync); err != nil {
		return err
	}
	for _, t := range tasks {
		if err = p.PublishPermanent(ctx, work, t); err != nil {
			// A damaged public catalog may prevent the normal append. Only
			// a checked full repair may create discovery for this exact root.
			if repairErr := p.RepairPermanent(ctx, work, t); repairErr != nil {
				return errors.Join(err, repairErr)
			}
		}
		for _, dir := range catalogDirs(t.Manifest) {
			if err = p.Store.repairCatalog(ctx, ledger, dir, t.Manifest.RootRef); err != nil {
				return err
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

func (s Store) PublishFirstProof(ctx context.Context, digest common.Hash, proof []byte) error {
	return s.immutable(ctx, fmt.Sprintf("v1/first-proofs/%s.bin", digest), proof)
}

// Rebuild restores the retained bytes of first and live proofs, including
// withdrawn branches. Only completed archive jobs can restore discovery.
func (p Publisher) Rebuild(ctx context.Context, work string) error {
	db, store := p.Ledger, p.Store
	var retained bool
	first := visitRetained(db, "first-bytes", func(key, proof []byte) error {
		retained = true
		digest := crypto.Keccak256Hash(proof)
		if !bytes.Equal(key, []byte(digest.Hex())) {
			return errors.New("retained first proof digest mismatch")
		}
		return store.PublishFirstProof(ctx, digest, proof)
	})
	live := visitRetained(db, "material", func(key, raw []byte) error {
		retained = true
		var intent liveIntent
		if err := json.Unmarshal(raw, &intent); err != nil {
			return err
		}
		t := intent.Task
		if !bytes.Equal(key, []byte(t.Manifest.RootRef.Hex())) {
			return errors.New("retained live task identity mismatch")
		}
		upload, err := p.prepare(t, func(f frozenEvidence) error {
			return f.verifyLive(p.Image, intent.Post)
		})
		if err != nil {
			return err
		}
		return upload.write(ctx, publicationCursor{})
	})
	archive := p.rebuildArchive(ctx, work)
	// The ledger can contain only live publications before the first
	// independently finalized endpoint.
	if retained && errors.Is(archive, ErrNoCompleted) {
		archive = nil
	}
	return errors.Join(first, live, archive)
}

func visitRetained(db *pebble.DB, name string, visit func([]byte, []byte) error) error {
	prefix := []byte(name + "/")
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: []byte(name + "0")})
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	for it.First(); it.Valid(); it.Next() {
		if err := visit(it.Key()[len(prefix):], it.Value()); err != nil {
			return err
		}
	}
	return it.Error()
}
