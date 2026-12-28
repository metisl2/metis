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
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

// OfflineRecords exposes only installed history and the two Batch inputs.
// Their readers share the lifetime of WithOfflineRecords.
type OfflineRecords struct {
	chainview.Records
	PublishedOpening  func(context.Context, protocol.Head) (genesis.PublishedOpening, error)
	PublicationAnchor func(context.Context, uint64, common.Hash) ([]byte, error)
}

func (v *History) PublishedOpening(ctx context.Context, parent protocol.Head) (genesis.PublishedOpening, error) {
	var zero genesis.PublishedOpening
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	publication, err := v.InstalledPublication(parent.H)
	if err != nil {
		return zero, err
	}
	if publication == nil || publication.Head != parent {
		return zero, errors.New("unmatched Published opening parent")
	}
	native, err := v.NativeAtHead(parent)
	if err != nil {
		return zero, err
	}
	return genesis.PublishedProof(&native.Tree, v.image.NetworkInstanceID(), publication.AnchorRoot)
}

func (v *History) PublicationAnchor(ctx context.Context, h uint64, plan common.Hash) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := v.Records().InstalledReplay(h)
	if err != nil {
		return nil, err
	}
	if r.Public().Body().BuildContext().PublicationPlan != plan {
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

// WithOfflineRecords reads the published consensus history without running
// startup recovery or opening any writable state database.
func WithOfflineRecords(dir string, image *genesis.Image, read func(OfflineRecords) error) (err error) {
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
	generation, err := readStateGeneration(db)
	if err != nil {
		return err
	}
	kv, err := pebble.New(filepath.Join(dir, "genesis", generation.Directory, "kv"), 16, 16, "", true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, kv.Close()) }()
	// The read-only view needs only the authenticated CL checkpoint and
	// per-root native snapshots. Leave the execution trie and freezer closed.
	backend := &installedBackend{image: image, cl: db, el: execution, stateDB: rawdb.NewDatabase(kv)}
	if earlier != nil {
		backend.historyBase, err = earlier.nativeBase(image, publishedRoot(&earlier.Base, image))
		if err != nil {
			return err
		}
		backend.base = backend.historyBase
	}
	if generation.Checkpoint != nil {
		backend.base, err = generation.Checkpoint.nativeBase(image, generation.Checkpoint.Published)
		if err != nil {
			return err
		}
	}
	view := &History{head: head, installedBackend: backend}
	return read(OfflineRecords{view.Records(), view.PublishedOpening, view.PublicationAnchor})
}

func publishedRoot(s *chainsnapshot.Base, image *genesis.Image) common.Hash {
	if sources := s.Sources; len(sources) != 0 {
		return sources[len(sources)-1].Root
	}
	return image.GenesisAnchorRoot()
}

func (s *durableSnapshot) nativeBase(image *genesis.Image, root common.Hash) (*installedBase, error) {
	accepted, err := s.Base.Accepted(image, s.Trust)
	if err != nil {
		return nil, err
	}
	head, err := s.Base.OpenHead(image, accepted.StateAnchor)
	if err != nil {
		return nil, err
	}
	native, err := s.Base.NativeState(image, root, head.ConsensusRoot, accepted.Outbox)
	if err != nil {
		return nil, err
	}
	return &installedBase{Header: s.Base.Header, Head: head, Native: native, Trust: s.Trust,
		Source: sourceState{parentRoot: root, applied: s.Applied}, OriginStorageRoot: s.OriginStorageRoot, Sources: s.Base.Sources}, nil
}
