package node

import (
	"context"
	"encoding/json"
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
	r, err := protocol.DecodeRecord(record)
	if err != nil {
		return protocol.Head{}, err
	}
	return n.verifyAuctionWitness(ctx, r, encoded, signer, observed)
}

func (n *Node) verifyAuctionWitness(ctx context.Context, r *protocol.Record, encoded []byte, signer *rolesigner.Signer, observed *protocol.PublicAuction) (protocol.Head, error) {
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
	if err := n.checkReplayAuction(r, signer, observed); err != nil {
		return protocol.Head{}, err
	}
	return next.Head, nil
}

func (n *Node) checkReplayAuction(r *protocol.Record, signer *rolesigner.Signer, observed *protocol.PublicAuction) error {
	if observed != nil {
		if err := n.VerifyPublicAuction(observed); err != nil {
			return err
		}
	}
	err := n.auction().CheckAuctionResult(r, signer, observed)
	if errors.Is(err, storage.ErrConflictingSigningIntent) && !errors.Is(err, consensus.ErrSafetyHalt) {
		// The Result is authenticated even when an unsigned local intent
		// prevents installation. Keep its signing preimage across restart.
		header := protocol.SignedHeader{Header: r.Header, Signature: r.Signature}
		return errors.Join(err, n.retainAuthenticatedHeader(header, nil))
	}
	return err
}

func (n *History) replayWitness(ctx context.Context, r *protocol.Record, encoded []byte, parent protocol.Head, source sourceState, frozen execution.NormalContext, anchor l1source.Anchor) (consensus.WitnessResult, error) {
	// Both callers have authenticated the publication plan of this exact record.
	round := consensus.Round{Head: parent, Image: n.image, Frozen: frozen,
		Published: source.parent, ParentPublication: source.parentRoot, AppliedPublication: source.applied,
		Planned: func(common.Hash) (l1source.Anchor, error) { return anchor, nil },
	}
	return round.VerifyWitness(ctx, r, encoded, func(disk ethdb.Database) core.ChainContext {
		return executionHeaders{parent, n.config, disk, n.image.Execution.Number}
	})
}

// ArchiveCursor retains the authenticated inputs needed by the next stateless
// replay. A failed attempt returns the same execution position with any
// authenticated L1 observations retained for the next source.
type ArchiveCursor struct {
	sources           sourceTrail
	Head              protocol.Head
	Published         l1source.Anchor
	Applied           common.Hash
	OriginStorageRoot common.Hash
}

func (n *History) GenesisArchiveCursor() ArchiveCursor {
	return ArchiveCursor{sourceTrail{}, n.Records().GenesisHead(), n.image.Anchor(), n.image.GenesisAnchorRoot(), n.image.FrozenExecution().OriginStorageRoot}
}

// CurrentArchiveCursor returns the verified inputs at the current recovery head.
func (n *Node) CurrentArchiveCursor() ArchiveCursor {
	return n.working().archiveCursor()
}

func (n *workingState) archiveCursor() ArchiveCursor {
	return ArchiveCursor{sourceTrail{}, n.head, n.source.parent, n.source.applied, n.frozen.OriginStorageRoot}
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

// AdvanceArchiveCursor checks the signed bundle against the authenticated parent.
// Only execution penalties return an isolated candidate opening.
func (n *History) AdvanceArchiveCursor(ctx context.Context, cur ArchiveCursor, r *protocol.Record, b storage.ReplayBundle) (ArchiveCursor, *consensus.CandidateOpening, error) {
	return n.advanceArchiveCursor(cur, r.BuildContext().PublicationPlan, b, func(round consensus.Round, headers func(ethdb.Database) core.ChainContext) (consensus.WitnessResult, error) {
		return round.VerifyWitness(ctx, r, b.Witness, headers)
	})
}

// AdvanceProvenArchiveCursor consumes a canonical record after authenticating
// the archive's complete proof or finalized manifest against installed history.
func (n *History) AdvanceProvenArchiveCursor(ctx context.Context, cur ArchiveCursor, r *protocol.ReplayRecord, b storage.ReplayBundle) (ArchiveCursor, *consensus.CandidateOpening, error) {
	return n.advanceArchiveCursor(cur, r.BuildContext().PublicationPlan, b, func(round consensus.Round, headers func(ethdb.Database) core.ChainContext) (consensus.WitnessResult, error) {
		return round.ReplayProofWitness(ctx, r, b.Witness, headers)
	})
}

// ObserveArchiveSource retains authenticated L1 evidence from a decoded
// base bundle when the remaining Witness could not be used. Neither the
// execution parent nor the publication advances on this path.
func (n *History) ObserveArchiveSource(cur ArchiveCursor, raw []byte) (ArchiveCursor, error) {
	_, _, err := n.observeArchiveSource(&cur, raw)
	return cur, err
}

func (n *History) observeArchiveSource(cur *ArchiveCursor, raw []byte) (l1source.Anchor, *l1source.History, error) {
	var h l1source.History
	if err := json.Unmarshal(raw, &h); err != nil {
		return l1source.Anchor{}, nil, err
	}
	parent := cur.Published
	child, err := h.Successor(n.image.SourceAuthority(), parent)
	err = cur.sources.compare(parent, child, &h, err)
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return child, nil, err
	}
	if conflict := n.checkArchiveObservation(parent, child, &h, err); conflict != nil {
		return child, nil, conflict
	}
	if conflict := cur.sources.observe(parent, child, &h, err); conflict != nil {
		return child, nil, conflict
	}
	return child, &h, err
}

func (n *History) advanceArchiveCursor(cur ArchiveCursor, plan common.Hash, b storage.ReplayBundle, replay func(consensus.Round, func(ethdb.Database) core.ChainContext) (consensus.WitnessResult, error)) (ArchiveCursor, *consensus.CandidateOpening, error) {
	parentRoot, err := n.image.AnchorRoot(cur.Published)
	if err != nil {
		return cur, nil, err
	}
	anchor := cur.Published
	var opening *l1source.History
	if plan != parentRoot || len(b.Source) > 0 {
		anchor, opening, err = n.observeArchiveSource(&cur, b.Source)
		if err != nil {
			return cur, nil, err
		}
		if plan == parentRoot {
			return cur, nil, errors.New("unexpected archive source for inherited publication plan")
		}
		anchor, err = n.image.ResolveOrigin(anchor, plan)
		if err != nil {
			return cur, nil, errors.New("archive source differs from signed publication plan")
		}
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
	if next.Head.E != cur.Head.E {
		if next.Head.H > n.head.H || next.Head.H <= n.Records().HistoryBaseHeight() {
			cur.sources.advance(cur.Published, anchor, opening, true)
		}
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
	// The published source leaf is opened too, for ReplayParent at this height.
	proof, err := s.SnapshotProof(&roles, state.TypedKey{Namespace: genesis.SourceAnchorNamespace})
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
