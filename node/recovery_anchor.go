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
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// ObserveReplayHistory handles a supplied observation at an installed height
// under the writer. It never stages a new publication candidate.
func (n *Node) ObserveReplayHistory(r *protocol.PublicReplay, src *l1source.History) error {
	err := n.ValidateReplayHistory(r, src)
	if src != nil && errors.Is(err, l1source.ErrFinalityConflict) {
		return n.HaltL1Source(nil, src)
	}
	return err
}

// ValidateReplayHistory checks an overlapping height against its original
// parent. A supplied proof is checked independently of any cached observation.
func (n *Node) ValidateReplayHistory(r *protocol.PublicReplay, src *l1source.History) error {
	build := r.Body().BuildContext()
	if err := n.image.Schedule.CheckProduction(build, r.Body().Attempt()); err != nil {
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
		child, _, err = n.replaySuccessor(parent, src, tentativeSources{})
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
func (n *workingState) replaySuccessor(parent l1source.Anchor, src *l1source.History, sources tentativeSources) (l1source.Anchor, *l1source.History, error) {
	child, prior, err := sources.successor(n.image.SourceAuthority(), parent, src)
	// Successor returns a nonzero endpoint only after authentication.
	if errors.Is(err, l1source.ErrNotSuccessor) && child.BeaconSlot < parent.BeaconSlot {
		return child, nil, n.checkOlderSource(child)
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
			return child, nil, check
		}
	}
	return child, prior, err
}

// A settlement can substitute for native UPDATE evidence only on a cursor
// replaying that exact interval. Nothing enters the native observation cache.
type recoveredRange struct {
	id, target common.Hash
	start, end uint64
	anchor     protocol.StateAnchor
	daHistory  bool
	penalties  publication.PenaltyRange
	verified   *publication.Evidence
}

func recoveredRangeKey(id common.Hash) []byte { return append([]byte("history-evidence/"), id[:]...) }
func recoveredHeightKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte("history-replay/"), h)
}

// A proof target can cover multiple Accepted intervals. Bind each replay
// to both its own interval and the publication that authenticated it.
type recoveredLink struct {
	id     common.Hash
	digest protocol.PublicRecordHash
	target common.Hash
}

func (l recoveredLink) encode() []byte {
	return bytes.Join([][]byte{l.id[:], l.digest[:], l.target[:]}, nil)
}

func readRecoveredLink(db ethdb.KeyValueReader, h uint64) (recoveredLink, error) {
	raw, err := db.Get(recoveredHeightKey(h))
	if err != nil || len(raw) != 3*common.HashLength {
		return recoveredLink{}, errors.Join(err, errors.New("invalid recovered height reference"))
	}
	return recoveredLink{
		id:     common.Hash(raw[:common.HashLength]),
		digest: protocol.PublicRecordHash(raw[common.HashLength : 2*common.HashLength]),
		target: common.Hash(raw[2*common.HashLength:]),
	}, nil
}

func (n *workingState) recoveryScope(evidence *publication.Evidence, id common.Hash, installed bool) (recoveredRange, error) {
	interval, err := evidence.Interval(n.image, id)
	if err != nil {
		return recoveredRange{}, err
	}
	m := interval.Manifests
	if installed {
		j := finalizedJournal(m, n.image.Schedule)
		if err := n.checkReplayBindings(j, &finalizedRangeEvidence{Manifests: m}); err != nil {
			return recoveredRange{}, err
		}
	}
	return recoveredRange{
		id: id, target: evidence.Target(), start: m.First().StartHeight, end: m.Last().EndHeight,
		anchor: interval.Accepted.StateAnchor, daHistory: interval.DAHistory, penalties: interval.Penalty, verified: evidence,
	}, nil
}

type recoveryAction uint8

const (
	bindOfflineReplay recoveryAction = iota
	releaseNativeHistory
)

// Store one replayable finality proof and height-to-record associations in
// the same commit. Native signature and source references remain independent.
func (n *Node) stageRecoveredRange(ctx context.Context, rows ethdb.KeyValueWriter, evidence *publication.Evidence, id common.Hash, descriptor []byte, action recoveryAction) error {
	scope, err := n.working().recoveryScope(evidence, id, true)
	if err != nil {
		return err
	}
	if action == releaseNativeHistory && !scope.daHistory {
		return errors.New("settlement requires native History")
	}
	if _, match, err := n.History().MatchAnchor(scope.anchor); err != nil || match != AnchorMatched {
		return errors.Join(err, errors.New("recovery evidence differs from installed Accepted anchor"))
	}
	if err := evidence.CheckPolicy(id); err != nil {
		return err
	}
	// A later checkpoint may replace a prior proof for the same range.
	// Discard only this writer's cache. An aborted batch can reopen the old one.
	n.historyEvidence = recoveredRange{}
	if descriptor != nil {
		if err = rows.Put(recoveredRangeKey(scope.target), descriptor); err != nil {
			return err
		}
	}
	for h := scope.start; ; h++ {
		if err = ctx.Err(); err != nil {
			return err
		}
		installed, err := storage.LoadReplay(n.cl, h)
		if err != nil {
			return err
		}
		p := installed.Public()
		if _, ok := installed.Native(); !ok && !scope.penalties.Covers(n.image, &p) {
			return protocol.ErrMissingCandidate
		}
		link := recoveredLink{id, p.RecordHash(), scope.target}
		if err = rows.Put(recoveredHeightKey(h), link.encode()); err != nil {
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
	var descriptor []byte
	if !evidence.SameProof(n.boundEvidence) {
		var err error
		descriptor, err = evidence.Stage(ctx, n.cl)
		if err != nil {
			return err
		}
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	if err := n.stageRecoveredRange(ctx, rows, evidence, id, descriptor, bindOfflineReplay); err != nil {
		return err
	}
	if err := rows.Write(); err != nil {
		return err
	}
	if err := n.cl.SyncKeyValue(); err != nil {
		return err
	}
	n.pendingRecovery = recoveredRange{}
	n.boundEvidence = nil
	if id != evidence.Target() {
		bound := *evidence
		n.boundEvidence = &bound
	}
	return nil
}

func (n *workingState) reopenPublication(ctx context.Context, target common.Hash) (*publication.Evidence, error) {
	if n.historyEvidence.verified != nil && n.historyEvidence.target == target {
		return n.historyEvidence.verified, nil
	}
	raw, err := n.cl.Get(recoveredRangeKey(target))
	if err != nil {
		return nil, err
	}
	if n.priorPublications != nil {
		prior, ok := n.priorPublications[target]
		if !ok || !bytes.Equal(raw, prior.descriptor) {
			return nil, errors.New("installed publication changed during history maintenance")
		}
		return prior.proof, nil
	}
	return publication.Reopen(ctx, n.image, n.cl, raw, target)
}

func (n *workingState) recoveredHeight(ctx context.Context, h uint64, digest protocol.PublicRecordHash) (*recoveredRange, error) {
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
	ref, err := readRecoveredLink(n.cl, h)
	if err != nil || ref.digest != digest {
		return nil, errors.Join(err, errors.New("history evidence differs from installed record"))
	}
	id, target := ref.id, ref.target
	if active && (id != n.historyEvidence.id || target != n.historyEvidence.target) {
		return nil, errors.New("inconsistent History recovery interval")
	}
	if !active {
		verified, err := n.reopenPublication(ctx, target)
		if err != nil {
			return nil, err
		}
		if n.priorPublications != nil {
			if err := verified.CheckPolicy(id); err != nil {
				return nil, err
			}
		}
		scope, err := n.recoveryScope(verified, id, true)
		if err != nil {
			return nil, err
		}
		// A random read can open a range in the middle. Its first association
		// must still exist, even if a supplemental native proof allowed the
		// preceding transition to replay without opening this range.
		if h > scope.start {
			first, err := readRecoveredLink(n.cl, scope.start)
			if err != nil || first.id != id || first.target != target {
				return nil, errors.Join(err, errors.New("incomplete History recovery interval"))
			}
		}
		// A target can cover preceding ranges. Drop the prefix as soon
		// as this cursor reaches the target's own settlement.
		if id == target {
			scope.verified = nil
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
func (n *Node) ApplyRecoveredReplay(ctx context.Context, r *protocol.PublicReplay, raw []byte, evidence *publication.Evidence, id common.Hash, read func(uint64) (storage.ReplayBundle, error)) error {
	if err := n.checkReplayWorkspace(r); err != nil {
		return err
	}
	if n.pendingRecovery.id != id || !evidence.SameProof(n.pendingRecovery.verified) {
		scope, err := n.working().recoveryScope(evidence, id, false)
		if err != nil {
			return err
		}
		if !scope.daHistory {
			return errors.New("settlement requires native History")
		}
		n.pendingRecovery = scope
	}
	if r.Header().Height < n.pendingRecovery.start || r.Header().Height > n.pendingRecovery.end {
		return errors.New("UPDATE outside authenticated recovery interval")
	}
	full, err := n.openPublished(ctx, r, n.pendingRecovery.penalties, read, raw, true)
	if err != nil {
		return err
	}
	next, err := n.working().verifyRecovered(ctx, r, full, nil, raw, n.pendingRecovery.penalties)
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
			proof, encodeErr := settlementConflict(id, *r, full, next.anchor, evidence)
			if encodeErr != nil {
				return errors.Join(err, encodeErr)
			}
			return errors.Join(err, n.HaltSettlement(proof))
		}
	}
	if full == nil {
		return n.installPublicPenalty(next, *r)
	}
	if err = n.installExecution(next); err != nil {
		return err
	}
	return n.publishNative(next, *full, nil)
}

func settlementConflict(id common.Hash, p protocol.PublicReplay, f *protocol.NativeReplay, anchor l1source.Anchor, evidence *publication.Evidence) ([]byte, error) {
	type carrier struct {
		OriginalInput []byte
		Header        protocol.ResultHeader
	}
	record := carrier{Header: p.Header()}
	if f != nil {
		record.OriginalInput = f.AppendOriginal([]byte{})
	}
	return json.Marshal(struct {
		AcceptedID common.Hash
		Record     carrier
		Anchor     l1source.Anchor
		Evidence   *publication.Evidence
	}{id, record, anchor, evidence})
}

func (n *workingState) verifyRecovered(ctx context.Context, r *protocol.PublicReplay, full *protocol.NativeReplay, signed *protocol.Record, raw []byte, scope publication.PenaltyRange) (transition, error) {
	build := r.Body().BuildContext()
	if err := n.image.Schedule.CheckProduction(build, r.Body().Attempt()); err != nil {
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
		if full == nil {
			return transition{}, protocol.ErrMissingCandidate
		}
		verified, err := round.VerifyStored(ctx, signed, *full)
		if err != nil {
			return transition{}, err
		}
		result = verified.Successor
	} else {
		var err error
		if full != nil {
			result, err = round.ReplayConditional(ctx, full)
		} else if scope.Covers(n.image, r) {
			result, err = round.ReplayProvenPenalty(ctx, r)
		} else {
			return transition{}, protocol.ErrMissingCandidate
		}
		if err != nil {
			return transition{}, err
		}
	}
	return transition{anchor: anchor, root: build.PublicationPlan, head: result.Head, native: result.Native, effect: result.Execution, recovered: true}, nil
}
