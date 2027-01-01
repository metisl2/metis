package node

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// OfflineBuilderInputs exposes only installed history and the two Batch inputs.
// Their readers share the lifetime of WithOfflineBuilderInputs.
type OfflineBuilderInputs struct {
	chainview.Records
	PublishedOpening  func(context.Context, protocol.Head) (genesis.PublishedOpening, error)
	PublicationAnchor func(context.Context, uint64, common.Hash) ([]byte, error)
}

func (v *History) PublishedOpening(ctx context.Context, parent protocol.Head) (genesis.PublishedOpening, error) {
	return v.readView().PublishedOpening(ctx, parent)
}

func (v *History) PublicationAnchor(ctx context.Context, h uint64, plan common.Hash) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := v.Records().InstalledReplay(h)
	if err != nil {
		return nil, err
	}
	if r.BuildContext().PublicationPlan != plan {
		return nil, errors.New("mismatched UPDATE plan")
	}
	raw, err := v.image.ReadAnchorInput(v.cl, plan)
	if err != nil {
		if ok, e := v.cl.Has(storage.SourceInputKey(plan)); e == nil && !ok {
			return nil, nil
		}
	}
	return raw, err
}

// WithOfflineRecords exposes installed records for read-only audits, even
// after a safety halt. It needs neither Builder inputs nor the state database.
func WithOfflineRecords(dir string, image *genesis.Image, read func(chainview.Records) error) error {
	return withOfflineHistory(dir, image, func(view *History, earlier *durableSnapshot) error {
		if earlier != nil {
			head, err := earlier.head(image)
			if err != nil {
				return err
			}
			view.historyBase = &installedBase{Head: head}
		}
		return read(view.Records())
	})
}

// WithOfflineBuilderInputs checks for a persisted halt before opening the
// native state or letting the Builder access its Prepared archive.
func WithOfflineBuilderInputs(dir string, image *genesis.Image, read func(OfflineBuilderInputs) error) error {
	return withOfflineHistory(dir, image, func(view *History, earlier *durableSnapshot) (err error) {
		// An offline Builder has no live node to report a persisted halt.
		if halted, err := storage.HasConflictEvidence(view.cl); err != nil {
			return err
		} else if halted {
			return consensus.ErrSafetyHalt
		}
		generation, err := readStateGeneration(view.cl)
		if err != nil {
			return err
		}
		kv, err := pebble.New(filepath.Join(dir, "genesis", generation.Directory, "kv"), 16, 16, "", true)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, kv.Close()) }()
		view.stateDB = rawdb.NewDatabase(kv)
		if earlier != nil {
			view.historyBase, err = earlier.nativeBase(image)
			if err != nil {
				return err
			}
			view.base = view.historyBase
		}
		if generation.Snapshot != nil {
			view.base, err = generation.Snapshot.nativeBase(image)
			if err != nil {
				return err
			}
		}
		return read(OfflineBuilderInputs{view.Records(), view.PublishedOpening, view.PublicationAnchor})
	})
}

// Open only the published CL and EL history. Leave startup recovery, the
// execution trie and the freezer untouched.
func withOfflineHistory(dir string, image *genesis.Image, read func(*History, *durableSnapshot) error) (err error) {
	if err := image.VerifyBase(dir); err != nil {
		return err
	}
	db, err := pebble.New(filepath.Join(dir, "genesis", "cl"), 16, 16, "", true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	anchor := image.GenesisAnchorRoot()
	genesisRecords := chainview.NewRecords(protocol.Head{}, image, nil, db, anchor, nil)
	head := genesisRecords.GenesisHead()
	if found, err := db.Has([]byte(storage.CommonHeadKey)); err != nil {
		return err
	} else if found {
		data, err := db.Get([]byte(storage.CommonHeadKey))
		if err != nil {
			return err
		}
		if err := protocol.UnmarshalSSZ(&head, data); err != nil {
			return err
		}
	}
	var earlier *durableSnapshot
	if found, err := db.Has([]byte(snapshotBaseKey)); err != nil {
		return err
	} else if found {
		data, err := db.Get([]byte(snapshotBaseKey))
		if err != nil {
			return err
		}
		earlier = new(durableSnapshot)
		if err := json.Unmarshal(data, earlier); err != nil {
			return err
		}
	}
	el, err := pebble.New(filepath.Join(dir, "genesis", "el"), 16, 16, "", true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, el.Close()) }()
	execution := rawdb.NewDatabase(el)
	if rawdb.ReadHeadBlockHash(execution) != head.ExecutionHash || rawdb.ReadHeadHeaderHash(execution) != head.ExecutionHash {
		return errors.New("execution installation differs from the published common head")
	}
	header := storage.ReadExecutionHeader(execution, head.ExecutionHash, head.E)
	if header == nil || header.Root != head.ExecutionRoot {
		return errors.New("execution header differs from the published common head")
	}
	view := &History{installedBackend: &installedBackend{image: image, cl: db, el: execution}}
	view.head = head
	return read(view, earlier)
}
