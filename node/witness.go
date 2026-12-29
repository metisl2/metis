package node

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

func (n *installer) encodeWitness(el *stateless.Witness, next *state.BidState) ([]byte, error) {
	parent, err := n.native.WitnessParent(next)
	if err != nil {
		return nil, err
	}
	rows, err := consensus.NativeValues(parent)
	if err != nil {
		return nil, err
	}
	proof, err := parent.SnapshotProof(next)
	if err != nil {
		return nil, err
	}
	return rlp.EncodeToBytes(&consensus.Witness{Parent: n.head, NativeValues: rows, Proof: proof, EL: el})
}

// VerifyWitness replays a signed record from the caller's trusted common head,
// the approved Genesis, separately authenticated source, exported native values and EL read set.
func (n *Node) VerifyWitness(ctx context.Context, record, encoded []byte) (protocol.Head, error) {
	return n.VerifyAuctionWitness(ctx, record, encoded, nil, nil)
}

// VerifyAuctionWitness authenticates the final record before comparing it to
// active validator signatures collected by this node and its winner signer.
func (n *Node) VerifyAuctionWitness(ctx context.Context, record, encoded []byte, signer *rolesigner.Signer, observed *protocol.PublicAuction) (protocol.Head, error) {
	r, err := protocol.DecodeSignedRecord(record)
	if err != nil {
		return protocol.Head{}, err
	}
	return n.verifyAuctionWitness(ctx, &r, encoded, signer, observed)
}

func (n *Node) verifyAuctionWitness(ctx context.Context, r *protocol.SignedRecord, encoded []byte, signer *rolesigner.Signer, observed *protocol.PublicAuction) (protocol.Head, error) {
	// Resolve independently authenticated source material outside the isolated
	// witness database, then verify signing obligations in the live node.
	anchor, err := n.working().planned(r.BuildContext().PublicationPlan)
	if err != nil {
		return protocol.Head{}, err
	}
	next, err := n.replayWitness(ctx, r, encoded, n.head, n.source, n.frozen, anchor)
	if err != nil {
		return protocol.Head{}, err
	}
	if err := n.checkReplayAuction(*r, signer, observed); err != nil {
		return protocol.Head{}, err
	}
	return next.Head, nil
}

func (n *Node) checkReplayAuction(r protocol.SignedRecord, signer *rolesigner.Signer, observed *protocol.PublicAuction) error {
	if observed != nil {
		if err := n.VerifyPublicAuction(observed); err != nil {
			return err
		}
	}
	err := n.auction().CheckAuctionResult(r, signer, observed)
	if errors.Is(err, storage.ErrConflictingSigningIntent) && !errors.Is(err, consensus.ErrSafetyHalt) {
		// The Result is authenticated even when an unsigned local intent
		// prevents installation. Keep its signing preimage across restart.
		header := r.SignedHeader()
		return errors.Join(err, n.retainAuthenticatedHeader(header, nil))
	}
	return err
}

func (n *History) replayWitness(ctx context.Context, r *protocol.SignedRecord, encoded []byte, parent protocol.Head, source sourceState, frozen execution.NormalContext, anchor l1source.Anchor) (consensus.WitnessResult, error) {
	// Both callers have authenticated the publication plan of this exact record.
	round := consensus.Round{Head: parent, Image: n.image, Frozen: frozen,
		Published: source.parent, ParentPublication: source.parentRoot, AppliedPublication: source.applied,
		Planned: func(common.Hash) (l1source.Anchor, error) { return anchor, nil },
	}
	next, opened, err := round.VerifyMaterialWitness(ctx, *r, encoded, func(disk ethdb.Database) core.ChainContext {
		return executionHeaders{parent, n.config, disk, n.image.Execution.Number}
	})
	if err == nil {
		*r = opened
	}
	return next, err
}

// ArchiveCursor retains the inputs needed by the next stateless replay.
// A speculative download cursor has no authority to publish history.
type ArchiveCursor struct {
	Head              protocol.Head
	Published         l1source.Anchor
	Applied           common.Hash
	OriginStorageRoot common.Hash
	sources           tentativeSources
}

func (n *History) GenesisArchiveCursor() ArchiveCursor {
	return ArchiveCursor{Head: n.Records().GenesisHead(), Published: n.image.Anchor(), Applied: n.image.GenesisAnchorRoot(), OriginStorageRoot: n.image.FrozenExecution().OriginStorageRoot}
}

// CurrentArchiveCursor returns the verified inputs at the current recovery head.
func (n *Node) CurrentArchiveCursor() ArchiveCursor {
	return n.working().archiveCursor()
}

func (n *workingState) archiveCursor() ArchiveCursor {
	return ArchiveCursor{Head: n.head, Published: n.source.parent, Applied: n.source.applied, OriginStorageRoot: n.frozen.OriginStorageRoot}
}

// IndexPublishedSource binds a completed UPDATE to the download's private
// staging file. Its source can be read again until installation starts.
func (cur *ArchiveCursor) IndexPublishedSource(parent l1source.Anchor, read func() ([]byte, error)) {
	cur.sources.index(parent, read)
}

// ResumeAfterSnapshot uses installed state for execution. Native snapshot
// coverage includes Published but can omit a CL-only candidate above it.
func (n *History) ResumeAfterSnapshot(prefix, installed ArchiveCursor) (ArchiveCursor, error) {
	if n.historyBase == nil || prefix.Head != n.historyBase.Head {
		return ArchiveCursor{}, errors.New("reconstructed proof prefix differs from authenticated snapshot")
	}
	if candidate := prefix.sources.candidate; candidate != nil && candidate.FinalizedSlot() > installed.Published.BeaconSlot {
		installed.sources.candidate = candidate
	}
	return installed, nil
}

// ArchiveCursorAt reopens a trusted installed parent for checking a bundle
// that an Archive already passed during its incremental replay.
func (n *History) ArchiveCursorAt(ctx context.Context, height uint64) (ArchiveCursor, error) {
	if height == 0 {
		return n.GenesisArchiveCursor(), nil
	}
	replay, err := n.replayedNode(ctx, height)
	if err != nil {
		return ArchiveCursor{}, err
	}
	return replay.archiveCursor(), nil
}

// Check a historical cursor against all retained observations in this view.
func (n *History) archiveVerifier() *workingState {
	return n.working(&n.installedState, &replayCursor{source: n.publishedSource})
}

// AdvanceArchiveCursor checks the signed bundle against the authenticated parent.
// Only execution penalties return an isolated candidate opening. The caller
// serializes any authenticated finality conflict with installation and signing.
func (n *History) AdvanceArchiveCursor(ctx context.Context, cur ArchiveCursor, r protocol.SignedRecord, b storage.ReplayBundle, anchors RecoveredAnchors, halt sourceHalt) (ArchiveCursor, *consensus.CandidateOpening, error) {
	work := n.archiveVerifier()
	work.recoveredAnchors = anchors
	return work.advanceArchiveCursor(cur, signedPlan(r), b, halt, func(round consensus.Round, headers func(ethdb.Database) core.ChainContext) (consensus.WitnessResult, error) {
		result, _, err := round.VerifyMaterialWitness(ctx, r, b.Witness, headers)
		return result, err
	})
}

// AdvanceProvenArchiveCursor consumes a canonical record under the writer
// after authenticating the archive's proof or finalized manifest.
func (n *Node) AdvanceProvenArchiveCursor(ctx context.Context, cur ArchiveCursor, r *protocol.NativeReplay, b storage.ReplayBundle, anchors RecoveredAnchors) (ArchiveCursor, *consensus.CandidateOpening, error) {
	work := n.working()
	work.recoveredAnchors = anchors
	return work.advanceProvenCursor(ctx, cur, r, b, n.HaltL1Source)
}

// CheckReplayBundle tries one untrusted download against a tentative parent.
// The coordinator confirms a reported conflict separately from installing the range.
func (n *History) CheckReplayBundle(ctx context.Context, cur ArchiveCursor, r *protocol.NativeReplay, b storage.ReplayBundle) (ArchiveCursor, error) {
	work := n.archiveVerifier()
	conflict := func(*l1source.History, *l1source.History) error { return l1source.ErrFinalityConflict }
	next, _, err := work.advanceProvenCursor(ctx, cur, r, b, conflict)
	return next, err
}

func (work *workingState) advanceProvenCursor(ctx context.Context, cur ArchiveCursor, r *protocol.NativeReplay, b storage.ReplayBundle, halt sourceHalt) (ArchiveCursor, *consensus.CandidateOpening, error) {
	return work.advanceArchiveCursor(cur, provenPlan(new(r.Public())), b, halt, func(round consensus.Round, headers func(ethdb.Database) core.ChainContext) (consensus.WitnessResult, error) {
		return round.ReplayProofWitness(ctx, r, b.Witness, headers)
	})
}

func (n *workingState) advanceArchiveCursor(cur ArchiveCursor, build replayPlan, b storage.ReplayBundle, halt sourceHalt, replay func(consensus.Round, func(ethdb.Database) core.ChainContext) (consensus.WitnessResult, error)) (ArchiveCursor, *consensus.CandidateOpening, error) {
	parentRoot, err := n.image.AnchorRoot(cur.Published)
	if err != nil {
		return cur, nil, err
	}
	anchor, proof, err := n.verifyArchiveSource(cur, parentRoot, build, b.Source, halt)
	if err != nil {
		return cur, nil, err
	}
	frozen := n.image.FrozenExecution()
	frozen.OriginStorageRoot = cur.OriginStorageRoot
	round := consensus.Round{Head: cur.Head, Image: n.image, Frozen: frozen, Published: cur.Published, ParentPublication: parentRoot, AppliedPublication: cur.Applied, Planned: func(common.Hash) (l1source.Anchor, error) { return anchor, nil }}
	next, err := replay(round, func(disk ethdb.Database) core.ChainContext {
		return executionHeaders{cur.Head, n.config, disk, n.image.Execution.Number}
	})
	if err != nil {
		return cur, nil, err
	}
	cur.sources.advance(proof, next.Head.E != cur.Head.E)
	if next.Head.E != cur.Head.E {
		cur.Published, cur.Applied, cur.OriginStorageRoot = anchor, parentRoot, next.OriginStorageRoot
	}
	cur.Head = next.Head
	return cur, next.Candidate, nil
}

// storeNative writes the successor's recoverable typed preimages under its immutable root.
type nativeSnapshot struct {
	Values [][]byte
	Proof  state.Frontier
}

func (n *installer) storeNative(s state.BidState) error {
	s, err := s.WitnessParent(nil)
	if err != nil {
		return err
	}
	values, err := consensus.NativeValues(s)
	if err != nil {
		return err
	}
	// The role RPC needs the authenticated rotation index even after pruning
	// the transition witnesses used to reconstruct the full ledger.
	roles := s
	roles.Tree.Track()
	for index := range roles.Members {
		if _, err := roles.PendingRotationBySequencer(index); err != nil {
			return err
		}
	}
	// A Batch can start at any installed Head. Even a CL-only transition
	// that never accessed Published must leave this path available.
	proof, err := s.SnapshotProof(&roles, genesis.PublishedPath(n.image.NetworkInstanceID()))
	if err != nil {
		return err
	}
	data, err := rlp.EncodeToBytes(nativeSnapshot{values, proof})
	if err != nil {
		return err
	}
	root := s.Tree.Root()
	return n.stateDB.Put(storage.NativeSnapshotKey(common.Hash(root)), data)
}
