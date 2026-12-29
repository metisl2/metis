package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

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

// External snapshots must be constructible from an independently verifiable
// sequence of native proofs, including before the current state generation.
func collectSnapshotSources(s *chainsnapshot.Base, n *History, through uint64, supplement func(uint64) (*l1source.History, error)) error {
	first := uint64(1)
	root := n.image.GenesisAnchorRoot()
	if n.historyBase != nil {
		first = n.historyBase.Head.H + 1
		root = n.historyBase.Source.parentRoot
		s.Sources = append(s.Sources, n.historyBase.Sources...)
	}
	for h := first; h <= through; h++ {
		record, err := n.Records().InstalledPublicReplay(h)
		if err != nil {
			return err
		}
		_, next := record.Publication(root)
		if next == root {
			continue
		}
		history, err := n.snapshotHistory(h, root, next, supplement)
		if err != nil {
			return fmt.Errorf("snapshot missing native History at H%d: %w", h, err)
		}
		s.Sources = append(s.Sources, chainsnapshot.Source{Root: next, History: history})
		root = next
	}
	if _, err := s.OpenSources(n.image); err != nil {
		return fmt.Errorf("authenticate snapshot source chain: %w", err)
	}
	return nil
}

// A supplement can fill an absent proof only. OpenSources authenticates the
// entire chain against the expected roots before export, without caching it.
func (n *History) snapshotHistory(h uint64, root, next common.Hash, supplement func(uint64) (*l1source.History, error)) (l1source.History, error) {
	var history l1source.History
	if supplement != nil {
		has, err := storage.HasArchivedSourceHistory(n.cl, root, next)
		if err != nil {
			return history, err
		}
		if !has {
			src, err := supplement(h)
			if err != nil {
				return history, err
			}
			if src == nil {
				return history, storage.ErrPublishedSourceMissing
			}
			return *src, nil
		}
	}
	raw, carried, err := storage.ReadSourceHistory(n.cl, root, next)
	if err != nil {
		return history, err
	}
	if err := json.Unmarshal(raw, &history); err != nil || !carried {
		return history, err
	}
	input, err := n.image.ReadAnchorInput(n.cl, root)
	if err != nil {
		return history, err
	}
	parent, err := n.image.PublishedAnchor(input, root)
	if err != nil {
		return history, err
	}
	return history.TrimAncestry(parent), nil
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

func (n *Node) restoreSnapshotBase(ctx context.Context) error {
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
	saved := generation.Checkpoint
	if earlier != nil {
		n.historyBase, err = n.reopenImportedBase(earlier, saved)
		if err != nil {
			return err
		}
	}
	if saved == nil {
		if n.historyBase != nil {
			n.useBase(n.historyBase)
		}
		return nil
	}
	h, err := saved.Base.Accepted(n.image, saved.Trust)
	if err != nil {
		return err
	}
	base, err := n.authenticateCheckpoint(saved, h)
	if err != nil {
		return err
	}
	if err := n.verifyCheckpointHistory(ctx, base); err != nil {
		return err
	}
	n.useBase(base)
	return nil
}

func (n *Node) reopenImportedBase(imported *durableSnapshot, saved *stateCheckpoint) (*installedBase, error) {
	if saved == nil || imported.Base.Header.ExecutionHash == saved.Base.Header.ExecutionHash {
		// With a CL-only suffix the original EL trie still authenticates Applied.
		accepted, err := imported.Base.Accepted(n.image, imported.Trust)
		if err != nil {
			return nil, err
		}
		base, err := n.authenticateSnapshot(&imported.Base, imported.Trust, accepted, false)
		if err != nil {
			return nil, err
		}
		if base.Source.applied != imported.Applied || base.OriginStorageRoot != imported.OriginStorageRoot {
			return nil, errors.New("imported L1Origin differs from installed snapshot")
		}
		return base, nil
	}
	// After a later NORMAL replaces the trie, earlier CL-only endpoints
	// still need the projection verified at the original snapshot import.
	sources, err := imported.Base.OpenSources(n.image)
	if err != nil {
		return nil, err
	}
	published, previous := sources.Tip(n.image)
	if imported.OriginStorageRoot == (common.Hash{}) || imported.Applied != published.Root && imported.Applied != previous.Root {
		return nil, errors.New("invalid imported L1Origin reference")
	}
	base, err := imported.nativeBase(n.image, published.Root)
	if err != nil {
		return nil, err
	}
	base.Source.parent = published.Anchor
	return base, nil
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
	replay, err := n.Records().InstalledPublicReplay(height)
	return replay.Header(), err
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
	Base                       chainsnapshot.Base
	Trust                      chainsnapshot.Trust
	Applied, OriginStorageRoot common.Hash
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
	data, err := json.Marshal(durableSnapshot{Base: s.Base, Trust: trust, Applied: b.Source.applied, OriginStorageRoot: b.OriginStorageRoot})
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

type capturedState struct {
	snapshot          chainsnapshot.Snapshot
	accepted          checkpoint.VerifiedAccepted
	source            sourceState
	originStorageRoot common.Hash
}

func (n *History) captureState(ctx context.Context, trust chainsnapshot.Trust, reg checkpoint.Registration, evidence checkpoint.AcceptedEvidence) (*capturedState, error) {
	var result capturedState
	s := &result.snapshot
	s.Registration, s.Evidence = reg, evidence
	accepted, err := s.Accepted(n.image, trust)
	if err != nil {
		return nil, err
	}
	replay, err := n.replayedNode(ctx, accepted.H)
	if err != nil {
		return nil, fmt.Errorf("replay snapshot history to H%d: %w", accepted.H, err)
	}
	h := replay.head
	box, err := n.InstalledOutbox(h)
	if err != nil || h.Anchor(box) != accepted.StateAnchor {
		return nil, errors.Join(err, errors.New("archive differs from finalized record"))
	}
	s.Header, err = n.InstalledResultHeader(h.H)
	if err != nil {
		return nil, err
	}
	archive := chainsnapshot.Archive{Image: n.image, History: n.readView(), Execution: n.el, Trie: n.trie}
	if err = s.Capture(archive, h, *replay.native); err != nil {
		return nil, err
	}
	result.accepted, result.source, result.originStorageRoot = accepted, replay.source, replay.frozen.OriginStorageRoot
	return &result, nil
}

func (n *History) ExportSnapshot(ctx context.Context, trust chainsnapshot.Trust, reg checkpoint.Registration, evidence checkpoint.AcceptedEvidence, supplement func(uint64) (*l1source.History, error)) (*chainsnapshot.Snapshot, error) {
	state, err := n.captureState(ctx, trust, reg, evidence)
	if err != nil {
		return nil, err
	}
	if err := collectSnapshotSources(&state.snapshot.Base, n, state.accepted.H, supplement); err != nil {
		return nil, err
	}
	if publishedRoot(&state.snapshot.Base, n.image) != state.source.parentRoot {
		return nil, errors.New("snapshot source chain differs from the installed publication")
	}
	return &state.snapshot, nil
}
