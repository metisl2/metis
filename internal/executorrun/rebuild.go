package executorrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
)

func Rebuild(ctx context.Context, config string) error {
	cfg, err := jsonfile.Read[struct{ Proof *proofConfig }](config)
	if err != nil {
		return err
	}
	if cfg.Proof == nil {
		return errors.New("missing proof service configuration")
	}
	c := cfg.Proof
	image, err := genesis.BuildApproved(c.Network, c.Contracts)
	if err != nil {
		return err
	}
	index, err := indexer.OpenReadOnly(c.Database)
	if err != nil {
		return err
	}
	defer func() { _ = index.Close() }()
	stores, ledger, err := c.Stores.open(ctx, c.Database)
	if err != nil {
		return err
	}
	defer func() { _ = ledger.Close() }()
	err = rebuildLedger(ctx, index, ledger, stores, image, c.routeWork())
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return stopPublication(ledger, c.routeWork(), err)
	}
	return err
}

func replicateFirstProof(ctx context.Context, stores [2]publication.Store, digest common.Hash, proof []byte) error {
	for _, s := range stores {
		if err := s.Immutable(ctx, fmt.Sprintf("v1/first-proofs/%s.bin", digest), proof); err != nil {
			return err
		}
	}
	return nil
}

// An orphaned opening stays recoverable. Restoring immutable bytes never
// reactivates a pointer, authenticates a branch or adds a catalog entry.
func rebuildLedger(ctx context.Context, index *indexer.Index, db *pebble.DB, stores [2]publication.Store, image *genesis.Image, work string) error {
	var retained bool
	first := visitRetained(db, "first-bytes", func(key, proof []byte) error {
		retained = true
		digest := crypto.Keccak256Hash(proof)
		if !bytes.Equal(key, []byte(digest.Hex())) {
			return errors.New("retained first proof digest mismatch")
		}
		return replicateFirstProof(ctx, stores, digest, proof)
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
		return publication.Upload(ctx, index, t.Height, t.Stage, t.Manifest, db, stores, publication.Repair, func(_ context.Context, f publication.FrozenEvidence) error {
			if err := f.Snapshot.MatchAccepted(intent.Post); err != nil {
				return err
			}
			return verifyFrozen(image, intent.Post, f)
		})
	})
	archive := publication.Rebuild(ctx, index, db, stores, frozenRoute(work, image))
	// The ledger can contain only live publications before the first
	// independently finalized endpoint.
	if retained && errors.Is(archive, publication.ErrNoCompleted) {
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
