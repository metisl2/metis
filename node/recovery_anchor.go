package node

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// ObserveReplayHistory handles a supplied observation at an installed height
// under the writer. It never stages a new publication candidate.
func (n *Node) ObserveReplayHistory(r *protocol.ReplayRecord, src *l1source.History) error {
	err := n.ValidateReplayHistory(r, src)
	if src != nil && errors.Is(err, l1source.ErrFinalityConflict) {
		return n.haltSource(src)
	}
	return err
}

// ValidateReplayHistory checks an overlapping height against its original
// parent. A supplied proof is checked independently of any cached observation.
func (n *Node) ValidateReplayHistory(r *protocol.ReplayRecord, src *l1source.History) error {
	build := r.BuildContext()
	if err := n.image.Schedule.CheckProduction(build, r.Attempt()); err != nil {
		return err
	}
	head, err := n.Records().InstalledHeadAt(build.Parent.H)
	if err != nil || head != build.Parent {
		return errors.Join(err, errors.New("missing installed History parent"))
	}
	root, err := n.History().PublicationRoot(head)
	if err != nil {
		return err
	}
	if update, _ := r.Publication(root); !update {
		if src != nil {
			return errors.New("unexpected History for INHERIT")
		}
		return nil
	}
	return n.working().validateUpdateHistory(build, root, src)
}

func (n *workingState) validateUpdateHistory(build protocol.BuildContext, root common.Hash, src *l1source.History) error {
	parent, err := n.sourceAnchor(root)
	if err != nil {
		return err
	}
	var child l1source.Anchor
	if src == nil {
		data, carried, readErr := storage.ReadSourceHistory(n.cl, root, build.PublicationPlan)
		if readErr != nil {
			return readErr
		}
		var h l1source.History
		if err = json.Unmarshal(data, &h); err != nil {
			return err
		}
		if carried {
			h = h.TrimAncestry(parent)
		}
		child, err = h.Successor(n.image.SourceAuthority(), parent)
	} else {
		child, err = n.replaySuccessor(parent, src)
	}
	if err != nil {
		return err
	}
	next, err := n.image.UpdateRoot(build, child)
	if err != nil || next != build.PublicationPlan {
		return errors.Join(err, errors.New("native History differs from UPDATE"))
	}
	return nil
}

// Compare a supplied proof with retained finality before matching the Plan.
// Local replay of a stored proof does not provide an independent observation.
func (n *workingState) replaySuccessor(parent l1source.Anchor, src *l1source.History) (l1source.Anchor, error) {
	child, err := src.Successor(n.image.SourceAuthority(), parent)
	// Successor returns a nonzero endpoint only after authentication.
	if errors.Is(err, l1source.ErrNotSuccessor) && child.BeaconSlot < parent.BeaconSlot {
		return child, n.checkOlderSource(child)
	}
	// Only a complete path proves intermediate slots. With a partial
	// path the endpoint can still contradict an installed fact.
	if child.BeaconSlot > parent.BeaconSlot && !errors.Is(err, l1source.ErrFinalityConflict) {
		path := src
		// A Beacon-only advance verifies ancestry before ErrNotSuccessor.
		if err != nil && !errors.Is(err, l1source.ErrNotSuccessor) {
			path = nil
		}
		if check := n.checkSourceObservation(child, path, parent.BeaconSlot); check != nil {
			return child, check
		}
	}
	return child, err
}

// A settlement can substitute for native UPDATE evidence only on a cursor
// replaying that exact interval. Nothing enters the native observation cache.
type recoveredRange struct {
	id, target common.Hash
	start, end uint64
	anchor     protocol.StateAnchor
	daHistory  bool
	verified   map[common.Hash]publication.Settlement
}

func recoveredRangeKey(id common.Hash) []byte { return append([]byte("history-evidence/"), id[:]...) }
func recoveredHeightKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte("history-replay/"), h)
}

func (n *workingState) recoveryScope(ctx context.Context, evidence *publication.Evidence, id common.Hash, installed bool) (recoveredRange, error) {
	if evidence == nil || id == (common.Hash{}) {
		return recoveredRange{}, errors.New("missing finalized recovery evidence")
	}
	verified, err := evidence.Verify(ctx, n.image)
	if err != nil {
		return recoveredRange{}, err
	}
	return n.scopeForRange(verified, evidence.Index.AcceptedID, id, installed)
}

func (n *workingState) scopeForRange(verified map[common.Hash]publication.Settlement, target, id common.Hash, installed bool) (recoveredRange, error) {
	s, ok := verified[id]
	if !ok || s.AcceptedID != id || len(s.Batches) == 0 {
		return recoveredRange{}, errors.New("unverified history evidence")
	}
	recovery, err := s.Recovery()
	if err != nil {
		return recoveredRange{}, err
	}
	first := s.Batches[0].Manifest
	last := s.Batches[len(s.Batches)-1].Manifest
	if installed {
		cert := &finalizedRangeEvidence{Manifests: make(da.SettledManifests, len(s.Batches))}
		for i, b := range s.Batches {
			cert.Manifests[i] = b.Manifest
		}
		j := finalizedJournal(cert.Manifests, n.image.Schedule)
		if err := n.checkReplayBindings(j, cert); err != nil {
			return recoveredRange{}, err
		}
	}
	return recoveredRange{id: id, target: target, start: first.StartHeight, end: last.EndHeight, anchor: s.Accepted.StateAnchor, daHistory: recovery != nil}, nil
}

type recoveryAction uint8

const (
	bindOfflineReplay recoveryAction = iota
	releaseNativeHistory
)

// Store one replayable finality proof and height-to-record associations in
// the same commit. Native signature and source references remain independent.
func (n *Node) stageRecoveredRange(ctx context.Context, rows ethdb.KeyValueWriter, evidence *publication.Evidence, id common.Hash, action recoveryAction) error {
	scope, err := n.working().recoveryScope(ctx, evidence, id, true)
	if err != nil {
		return err
	}
	if action == releaseNativeHistory && !scope.daHistory {
		return errors.New("settlement requires native History")
	}
	if _, match, err := n.History().MatchAnchor(scope.anchor); err != nil || match != AnchorMatched {
		return errors.Join(err, errors.New("recovery evidence differs from installed Accepted anchor"))
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	// A later checkpoint may replace a prior proof for the same range.
	// Discard only this writer's cache. An aborted batch can reopen the old one.
	n.historyEvidence = recoveredRange{}
	if err = rows.Put(recoveredRangeKey(scope.target), raw); err != nil {
		return err
	}
	for h := scope.start; ; h++ {
		if err = ctx.Err(); err != nil {
			return err
		}
		_, digest, err := storage.LoadReplay(n.cl, h)
		if err != nil {
			return err
		}
		if err = rows.Put(recoveredHeightKey(h), append(append(id[:], digest[:]...), scope.target[:]...)); err != nil {
			return err
		}
		if h == scope.end {
			break
		}
	}
	return nil
}

// BindRecoveredRange is called only after the isolated replay has matched
// the entire Accepted endpoint, including its Outbox.
func (n *Node) BindRecoveredRange(ctx context.Context, evidence *publication.Evidence, id common.Hash) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	if err := n.stageRecoveredRange(ctx, rows, evidence, id, bindOfflineReplay); err != nil {
		return err
	}
	if err := rows.Write(); err != nil {
		return err
	}
	n.pendingRecovery = recoveredRange{}
	return n.cl.SyncKeyValue()
}

func (n *workingState) reopenPublication(ctx context.Context, target common.Hash) (map[common.Hash]publication.Settlement, error) {
	verified := n.historyEvidence.verified
	if verified == nil || n.historyEvidence.target != target {
		raw, err := n.cl.Get(recoveredRangeKey(target))
		if err != nil {
			return nil, err
		}
		var evidence publication.Evidence
		if err = json.Unmarshal(raw, &evidence); err != nil {
			return nil, err
		}
		if evidence.Index.AcceptedID != target {
			return nil, errors.New("wrong recovery finality reference")
		}
		verified, err = evidence.Verify(ctx, n.image)
		if err != nil {
			return nil, err
		}
	}

	return verified, nil
}

func (n *workingState) recoveredHeight(ctx context.Context, h uint64, digest common.Hash) (*recoveredRange, error) {
	key := recoveredHeightKey(h)
	has, err := n.cl.Has(key)
	// Every height of an opened interval participates, even an INHERIT
	// endpoint with no source row. Missing links cannot select a fallback.
	active := n.historyEvidence.start != 0 && h >= n.historyEvidence.start && h <= n.historyEvidence.end
	if !has || err != nil {
		if active {
			return nil, errors.Join(err, errors.New("incomplete History recovery interval"))
		}
		return nil, err
	}
	ref, err := n.cl.Get(key)
	if err != nil || len(ref) != 3*common.HashLength || !bytes.Equal(ref[common.HashLength:2*common.HashLength], digest[:]) {
		return nil, errors.Join(err, errors.New("history evidence differs from installed record"))
	}
	id := common.Hash(ref[:common.HashLength])
	target := common.Hash(ref[2*common.HashLength:])
	if active && (id != n.historyEvidence.id || target != n.historyEvidence.target) {
		return nil, errors.New("inconsistent History recovery interval")
	}
	if !active {
		verified, err := n.reopenPublication(ctx, target)
		if err != nil {
			return nil, err
		}
		scope, err := n.scopeForRange(verified, target, id, true)
		if err != nil {
			return nil, err
		}
		// A random read can open a range in the middle. Its first association
		// must still exist, even if a supplemental native proof allowed the
		// preceding transition to replay without opening this range.
		if h > scope.start {
			first, err := n.cl.Get(recoveredHeightKey(scope.start))
			if err != nil || len(first) != 3*common.HashLength || common.Hash(first[:common.HashLength]) != id || common.Hash(first[2*common.HashLength:]) != target {
				return nil, errors.Join(err, errors.New("incomplete History recovery interval"))
			}
		}
		// A target can cover preceding ranges. Drop the prefix as soon
		// as this cursor reaches the target's own settlement.
		if id != target {
			scope.verified = verified
		}
		n.historyEvidence = scope
	}
	if h < n.historyEvidence.start || h > n.historyEvidence.end {
		return nil, errors.New("height outside recovered interval")
	}
	return &n.historyEvidence, nil
}

// ApplyRecoveredReplay consumes one authenticated DA entry inside a disposable
// finalized workspace. The installed records must still match the complete
// Manifest list before this workspace can be made durable.
func (n *Node) ApplyRecoveredReplay(ctx context.Context, r *protocol.ReplayRecord, raw []byte, evidence *publication.Evidence, id common.Hash) error {
	if err := n.checkReplayWorkspace(r); err != nil {
		return err
	}
	if n.pendingRecovery.id != id || n.pendingRecovery.start == 0 {
		scope, err := n.working().recoveryScope(ctx, evidence, id, false)
		if err != nil {
			return err
		}
		if !scope.daHistory {
			return errors.New("settlement requires native History")
		}
		n.pendingRecovery = scope
	}
	if evidence == nil || r.Header.Height < n.pendingRecovery.start || r.Header.Height > n.pendingRecovery.end {
		return errors.New("UPDATE outside authenticated recovery interval")
	}
	next, err := n.working().verifyRecovered(ctx, r, nil, raw)
	if err != nil {
		return err
	}
	// The DA reader has already verified the complete registered Batch. A
	// conflicting native observation is an independent fact only after its
	// own proof has been reopened. Keep damage to local inputs retryable.
	if next.root != n.source.parentRoot {
		if err = n.working().checkSourceObservation(next.anchor, nil, 0); err != nil {
			if !errors.Is(err, l1source.ErrFinalityConflict) {
				return err
			}
			proof, encodeErr := json.Marshal(struct {
				AcceptedID common.Hash
				Record     *protocol.ReplayRecord
				Anchor     l1source.Anchor
				Evidence   *publication.Evidence
			}{id, r, next.anchor, evidence})
			if encodeErr != nil {
				return errors.Join(err, encodeErr)
			}
			return errors.Join(err, n.HaltSettlement(proof))
		}
	}
	if err = n.installExecution(next); err != nil {
		return err
	}
	return n.publish(next, r, nil)
}

func (n *workingState) verifyRecovered(ctx context.Context, r *protocol.ReplayRecord, signed *protocol.Record, raw []byte) (transition, error) {
	build := r.BuildContext()
	if err := n.image.Schedule.CheckProduction(build, r.Attempt()); err != nil {
		return transition{}, err
	}
	update, _ := r.Publication(n.source.parentRoot)
	anchor := n.source.parent
	if update {
		var err error
		anchor, err = n.image.PublishedAnchor(raw, build.PublicationPlan)
		if err != nil {
			return transition{}, err
		}
	} else if len(raw) != 0 {
		return transition{}, errors.New("unexpected INHERIT preimage")
	}
	round := n.verificationRound()
	round.Planned = func(plan common.Hash) (l1source.Anchor, error) {
		if plan != build.PublicationPlan {
			return l1source.Anchor{}, errors.New("wrong recovered publication plan")
		}
		return anchor, nil
	}
	var result consensus.Successor
	if signed != nil {
		verified, err := round.Verify(ctx, signed)
		if err != nil {
			return transition{}, err
		}
		result = verified.Successor
	} else {
		var err error
		result, err = round.ReplayConditional(ctx, r)
		if err != nil {
			return transition{}, err
		}
	}
	return transition{anchor: anchor, root: build.PublicationPlan, head: result.Head, native: result.Native, effect: result.Execution, recovered: true}, nil
}
