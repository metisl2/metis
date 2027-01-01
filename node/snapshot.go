package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

const snapshotBaseKey = "metis/finalized-snapshot"

type installedBase struct {
	Header            protocol.ResultHeader
	Head              protocol.Head
	Native            state.BidState
	Source            sourceState
	OriginStorageRoot common.Hash
	Trust             chainsnapshot.Trust
	Sources           []chainsnapshot.Source
}

func collectSnapshotSources(s *chainsnapshot.Base, n *History, through uint64) error {
	first := uint64(1)
	if n.base != nil {
		first = n.base.Head.H + 1
		s.Sources = append(s.Sources, n.base.Sources...)
	}
	for i := first; i <= through; i++ {
		raw, err := storage.ReadArchiveSource(n.cl, i)
		if err != nil {
			return err
		}
		if len(raw) > 0 {
			record, err := n.Records().InstalledReplay(i)
			if err != nil {
				return err
			}
			if protocol.CommitResult(record.Header.Kind) != protocol.Normal {
				continue
			}
			var history l1source.History
			if err = json.Unmarshal(raw, &history); err != nil {
				return err
			}
			s.Sources = append(s.Sources, chainsnapshot.Source{Root: record.BuildContext().PublicationPlan, History: history})
		}
	}
	return nil
}

func (n *installer) authenticateSnapshot(s *chainsnapshot.Base, trust chainsnapshot.Trust, accepted checkpoint.VerifiedAccepted, indexSources bool) (*installedBase, error) {
	verified, err := s.Authenticate(n.image, accepted, n.ExecutionChain(), func(hash common.Hash, height uint64) *types.Header {
		return storage.ReadExecutionHeader(n.el, hash, height)
	})
	if err != nil {
		return nil, err
	}
	if indexSources {
		parent := n.image.GenesisAnchorRoot()
		for i, source := range verified.Sources {
			if err := n.indexSnapshotSource(parent, source.Root, source.Anchor, &s.Sources[i].History); err != nil {
				return nil, err
			}
			parent = source.Root
		}
	}
	return &installedBase{s.Header, verified.Head, verified.Native, sourceState{verified.Anchor, verified.Published, verified.Applied}, verified.OriginStorageRoot, trust, s.Sources}, nil
}

func (n *installer) indexSnapshotSource(parent, childRoot common.Hash, child l1source.Anchor, history *l1source.History) error {
	raw, err := json.Marshal(history)
	if err != nil {
		return err
	}
	input, err := n.image.AnchorBytes(child)
	if err != nil {
		return err
	}
	if err = storage.StoreSource(n.cl, parent, childRoot, childRoot, input, raw); err != nil {
		return err
	}
	rows := n.cl.NewBatch()
	err = storage.IndexPublishedSource(n.cl, rows, parent, childRoot, child.BeaconSlot)
	if err == nil {
		err = rows.Write()
	}
	rows.Close()
	if err != nil {
		return err
	}
	return nil
}

func (n *Node) restoreSnapshotBase() error {
	generation, err := readStateGeneration(n.cl)
	if err != nil {
		return err
	}
	var earlier *durableSnapshot
	hasBase, err := n.cl.Has([]byte(snapshotBaseKey))
	if err != nil {
		return err
	}
	if hasBase {
		data, err := n.cl.Get([]byte(snapshotBaseKey))
		if err != nil {
			return err
		}
		earlier = new(durableSnapshot)
		if err := json.Unmarshal(data, earlier); err != nil {
			return err
		}
	}
	saved := generation.Snapshot
	if saved == nil {
		saved = earlier
	}
	if saved == nil {
		return nil
	}
	h, err := saved.Base.Accepted(n.image, saved.Trust)
	if err != nil {
		return err
	}
	base, err := n.authenticateSnapshot(&saved.Base, saved.Trust, h, false)
	if err != nil {
		return err
	}
	n.useBase(base)
	if earlier == nil {
		return nil
	}
	if earlier == saved {
		n.historyBase = base
		return nil
	}
	n.historyBase, err = earlier.nativeBase(n.image)
	if err == nil {
		// Only the original publication and header survive state rotation.
		n.historyBase.Native = state.BidState{}
	}
	return err
}

// nativeBase opens the accepted CL state without opening the EL generation.
// This also works for read-only Builder input and a reclaimed EL generation.
func (s *durableSnapshot) nativeBase(image *genesis.Image) (*installedBase, error) {
	accepted, err := s.Base.Accepted(image, s.Trust)
	if err != nil {
		return nil, err
	}
	head, err := s.Base.OpenHead(image, accepted.StateAnchor)
	if err != nil {
		return nil, err
	}
	root := image.GenesisAnchorRoot()
	if sources := s.Base.Sources; len(sources) != 0 {
		root = sources[len(sources)-1].Root
	}
	native, err := s.Base.NativeState(image, root, head.ConsensusRoot, accepted.Outbox)
	if err != nil {
		return nil, err
	}
	return &installedBase{Header: s.Base.Header, Head: head, Trust: s.Trust, Source: sourceState{parentRoot: root}, Native: native}, nil
}

func (s *durableSnapshot) head(image *genesis.Image) (protocol.Head, error) {
	accepted, err := s.Base.Accepted(image, s.Trust)
	if err != nil {
		return protocol.Head{}, err
	}
	return s.Base.OpenHead(image, accepted.StateAnchor)
}

// InstalledResultHeader also opens the snapshot boundary, which has no replay record.
func (n *History) InstalledResultHeader(height uint64) (protocol.ResultHeader, error) {
	if n.historyBase != nil && n.historyBase.Head.H == height {
		return n.historyBase.Header, nil
	}
	replay, err := n.Records().InstalledReplay(height)
	return replay.Header, err
}

// SnapshotHead is the originally imported anchor, which bounds raw history.
func (n *History) SnapshotHead() (protocol.Head, bool) {
	if n.historyBase == nil {
		return protocol.Head{}, false
	}
	return n.historyBase.Head, true
}

// ImportedSnapshotTrust identifies the original history baseline even after later state rotations.
func (n *History) ImportedSnapshotTrust() (chainsnapshot.Trust, bool) {
	if n.historyBase == nil {
		return chainsnapshot.Trust{}, false
	}
	return n.historyBase.Trust, true
}

func (n *History) EarliestExecutionState() uint64 {
	if n.base != nil {
		return n.base.Head.E
	}
	return n.image.Execution.Number
}
func (n *installer) useBase(b *installedBase) {
	n.base = b
	n.working().useBase(b)
}

func (n *workingState) useBase(b *installedBase) {
	n.parentHead, n.parentLedger = protocol.Head{}, nil
	native := b.Native
	n.head, n.native, n.source = b.Head, &native, b.Source
	n.frozen.OriginStorageRoot = b.OriginStorageRoot
}

type durableSnapshot struct {
	Base  chainsnapshot.Base
	Trust chainsnapshot.Trust
}

func (n *Node) installSnapshot(s *chainsnapshot.Snapshot, trust chainsnapshot.Trust) error {
	accepted, err := s.Accepted(n.image, trust)
	h := accepted.StateAnchor
	if err != nil {
		return err
	}
	if n.frozen.OutboxDomain != (common.Hash{}) && h.E != n.image.Execution.Number {
		if err := s.VerifyOutbox(n.frozen.OutboxDomain, accepted.Outbox); err != nil {
			return err
		}
	}
	if err = n.installExecutionSnapshot(h, s); err != nil {
		return err
	}
	if n.afterSync != nil {
		n.afterSync("execution")
	}
	b, err := n.authenticateSnapshot(&s.Base, trust, accepted, true)
	if err != nil {
		return err
	}
	if err := n.restoreSnapshotPublicKeys(s); err != nil {
		return err
	}
	data, err := json.Marshal(durableSnapshot{s.Base, trust})
	if err != nil {
		return err
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	if n.frozen.OutboxDomain != (common.Hash{}) && h.E != n.image.Execution.Number {
		if err = storage.ArchiveRequests(rows, h.ExecutionHash, s.OutboxRequests); err != nil {
			return err
		}
	}
	if err = rows.Put([]byte(snapshotBaseKey), data); err != nil {
		return err
	}
	if err = storage.PublishRecord(n.cl, rows, b.Head); err != nil {
		return err
	}
	n.useBase(b)
	n.historyBase = b
	err = n.publishAdvance()
	if n.afterSync != nil {
		n.afterSync("published")
	}
	return err
}

// Complete the off-chain key store before publishing a snapshot's CommonHead.
func (n *Node) restoreSnapshotPublicKeys(s *chainsnapshot.Snapshot) error {
	network := protocol.NetworkInstanceID(n.image.NetworkInstanceID())
	keys := storage.NewPublicKeyStore(n.cl, network)
	expected, err := s.RegisteredKeys()
	if err != nil {
		return err
	}
	if len(expected) != len(s.PublicKeys) {
		return errors.New("incomplete snapshot public keys")
	}
	pending, err := s.PendingKeyIDs(n.image.Schedule)
	if err != nil {
		return err
	}
	for i, opening := range s.PublicKeys {
		if opening.Key != expected[i] {
			return errors.New("snapshot public key differs from authenticated ledger")
		}
		delete(pending, opening.Key.KeyID)
	}
	policy := protocol.ImplementedAlgorithms()
	for i, opening := range s.PendingPublicKeys {
		key := opening.Key
		if !pending[key.KeyID] || !policy.Allows(key.Algorithm) ||
			i > 0 && bytes.Compare(s.PendingPublicKeys[i-1].Key.KeyID[:], key.KeyID[:]) >= 0 {
			return errors.New("snapshot key has no eligible pending request or is out of order")
		}
	}
	for _, openings := range [][]chainsnapshot.PublicKeyOpening{s.PublicKeys, s.PendingPublicKeys} {
		for _, opening := range openings {
			if err := keys.Put(opening.Key.Algorithm, opening.Key.KeyID, opening.PublicKey); err != nil {
				return err
			}
		}
	}
	return nil
}

func (n *Node) installExecutionSnapshot(h protocol.StateAnchor, s *chainsnapshot.Snapshot) error {
	body, err := s.ExecutionBody(h, n.image.Execution.Number)
	if err != nil {
		return err
	}
	if err := execution.InstallPathState(n.stateDB, n.el, n.trie, h.ExecutionRoot, s.Accounts); err != nil {
		return err
	}
	headers := n.el.NewBatch()
	defer headers.Close()
	for _, header := range s.Headers {
		rawdb.WriteHeader(headers, header)
		rawdb.WriteCanonicalHash(headers, header.Hash(), header.Number.Uint64())
	}
	rawdb.WriteBody(headers, h.ExecutionHash, h.E, body)
	rawdb.WriteHeadBlockHash(headers, h.ExecutionHash)
	rawdb.WriteHeadHeaderHash(headers, h.ExecutionHash)
	if err := headers.Write(); err != nil {
		return err
	}
	if err := n.el.SyncKeyValue(); err != nil {
		return err
	}
	return nil
}

func (n *History) ExportSnapshot(ctx context.Context, trust chainsnapshot.Trust, reg checkpoint.Registration, evidence checkpoint.AcceptedEvidence) (*chainsnapshot.Snapshot, error) {
	archive := chainsnapshot.Archive{Image: n.image, History: n.readView(), Execution: n.el, Trie: n.trie,
		Replay: func(ctx context.Context, height uint64) (protocol.Head, state.BidState, error) {
			replay, err := n.replayedNode(ctx, height)
			if err != nil {
				return protocol.Head{}, state.BidState{}, err
			}
			return replay.head, *replay.native, nil
		},
		CollectSources: func(base *chainsnapshot.Base, height uint64) error { return collectSnapshotSources(base, n, height) },
	}
	return archive.Export(ctx, trust, reg, evidence)
}
