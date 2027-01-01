package node

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// WithOfflineRecords reads the published consensus history without running
// startup recovery or opening any writable state database.
func WithOfflineRecords(dir string, image *genesis.Image, read func(chainview.Records) error) (err error) {
	if err := image.VerifyBase(dir); err != nil {
		return err
	}
	db, err := openInstalledCL(dir, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	// A records callback has no Node.Halted state to consult after the
	// replay owner finishes transferring the conflict.
	if halted, err := storage.HasConflictEvidence(db); err != nil {
		return err
	} else if halted {
		return consensus.ErrSafetyHalt
	}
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
	var base *installedBase
	if found, err := db.Has([]byte(snapshotBaseKey)); err != nil {
		return err
	} else if found {
		data, err := db.Get([]byte(snapshotBaseKey))
		if err != nil {
			return err
		}
		var saved durableSnapshot
		if err := json.Unmarshal(data, &saved); err != nil {
			return err
		}
		boundary, err := saved.head(image)
		if err != nil {
			return err
		}
		base = &installedBase{Header: saved.Base.Header, Head: boundary, Trust: saved.Trust}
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
	// The CL and EL stores are locked read-only. No executed suffix is
	// available to the caller, so verify every consumed record on demand.
	n := &Node{head: head, installedBackend: &installedBackend{
		coordinator: new(Coordinator), image: image, config: image.RuntimeChainConfig(), cl: db, el: execution, historyBase: base, base: base,
		offline: true, authentication: newHistoryCache(func() uint64 { return 0 }), outboxDomain: image.FrozenExecution().OutboxDomain,
	}}
	generation, err := readStateGeneration(db)
	if err != nil {
		return err
	}
	if checkpoint := generation.Snapshot; checkpoint != nil {
		h, err := checkpoint.head(image)
		if err != nil {
			return err
		}
		n.base = &installedBase{Header: checkpoint.Base.Header, Head: h, Trust: checkpoint.Trust}
	}
	if err = n.reopenRecovery(context.Background(), head); err != nil {
		return err
	}
	return read(n.Records())
}
