package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// ApplyAcceptedReplay runs one height in a disposable recovery workspace.
// The caller must authenticate the specific Accepted publication and its
// complete carrier, then compare the full replayed range to the Accepted
// post-anchor. Only finalized recovery can install the workspace durably.
func (n *Node) ApplyAcceptedReplay(ctx context.Context, f *protocol.NativeReplay) error {
	p := f.Public()
	if err := n.checkReplayWorkspace(&p); err != nil {
		return err
	}
	return n.installNativeReplay(ctx, f)
}

// ApplyPublishedReplay authenticates the next entry using native History.
func (n *Node) ApplyPublishedReplay(ctx context.Context, p *protocol.PublicReplay, scope publication.PenaltyRange, read func(uint64) (storage.ReplayBundle, error)) error {
	if err := n.checkReplayWorkspace(p); err != nil {
		return err
	}
	full, err := n.openPublished(ctx, p, scope, read, nil, false)
	if err != nil {
		return err
	}
	if full != nil {
		return n.installNativeReplay(ctx, full)
	}
	next, err := n.working().verifyPublicPenalty(ctx, p, scope)
	if err != nil {
		return err
	}
	return n.installPublicPenalty(next, *p)
}

func (n *Node) installNativeReplay(ctx context.Context, f *protocol.NativeReplay) error {
	next, err := n.working().verifyNativeReplay(ctx, f)
	if err != nil {
		return err
	}
	if err = n.installExecution(next); err != nil {
		return err
	}
	return n.publishNative(next, *f, nil)
}

// Only the exact State approval can eliminate a supplement read. The
// returned native value, when present, always takes priority over approval.
func (n *Node) openPublished(ctx context.Context, p *protocol.PublicReplay, scope publication.PenaltyRange, read func(uint64) (storage.ReplayBundle, error), opening []byte, viaDA bool) (*protocol.NativeReplay, error) {
	if p.Kind() != protocol.InvalidPayload {
		f, err := p.OpenNative(nil)
		return &f, err
	}
	if scope.Covers(n.image, p) {
		return nil, nil
	}
	if read == nil {
		return nil, protocol.ErrMissingCandidate
	}
	b, err := read(p.Header().Height)
	if err != nil {
		return nil, err
	}
	f, err := n.CheckNativePenalty(ctx, p, b.Record, b.Witness, opening, viaDA)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

func (n *Node) checkReplayWorkspace(replay *protocol.PublicReplay) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	build := replay.Body().BuildContext()
	if build.Parent != n.head || build.NetworkInstanceID != n.image.NetworkInstanceID() {
		return errors.New("accepted replay parent or network mismatch")
	}
	if err := n.image.Schedule.CheckProduction(build, replay.Body().Attempt()); err != nil {
		return err
	}
	auction, err := storage.ReadObservedAuction(n.cl, n.image.Schedule)
	if err != nil {
		return err
	}
	if n.observed != nil || auction != nil || replay.Header().Height != n.head.H+1 {
		return errors.New("accepted replay requires the next height in an offline workspace")
	}
	pending, err := storage.PendingRecord(n.cl)
	if err != nil {
		return err
	}
	if pending != nil {
		return errors.New("pending native commit in accepted replay workspace")
	}
	return nil
}

func (n *workingState) verifyNativeReplay(ctx context.Context, f *protocol.NativeReplay) (transition, error) {
	result, err := n.verificationRound().ReplayConditional(ctx, f)
	if err != nil {
		return transition{}, err
	}
	return n.transitionFrom(f.Public().Body().BuildContext().PublicationPlan, result)
}

func (n *workingState) verifyPublicPenalty(ctx context.Context, p *protocol.PublicReplay, scope publication.PenaltyRange) (transition, error) {
	if !scope.Covers(n.image, p) {
		return transition{}, protocol.ErrMissingCandidate
	}
	result, err := n.verificationRound().ReplayProvenPenalty(ctx, p)
	if err != nil {
		return transition{}, err
	}
	return n.transitionFrom(p.Body().BuildContext().PublicationPlan, result)
}

// installedReplay identifies the active dependencies of a committed height.
// The discovery indexes can also advertise supplementary proofs. They do not
// grant signing authority or make a native installation proof-dependent.
type installedReplay struct {
	row       storage.ReplayRow
	signed    *protocol.SignedRecord
	offline   bool
	online    bool
	recovered bool
	penalties publication.PenaltyRange
}

func (n *workingState) loadReplay(ctx context.Context, height uint64) (installedReplay, error) {
	row, err := storage.LoadReplay(n.cl, height)
	if err != nil {
		return installedReplay{}, err
	}
	r := row.Public()
	digest := r.RecordHash()
	if r.Header().NetworkInstanceID != n.image.NetworkInstanceID() {
		return installedReplay{}, errors.New("installed replay network mismatch")
	}
	out := installedReplay{row: row}
	offline := storage.AuthenticatedReplayKey(height)
	if out.offline, err = n.cl.Has(offline); err != nil {
		return installedReplay{}, err
	}
	if out.offline {
		ref, err := n.cl.Get(offline)
		if err != nil || !bytes.Equal(ref, digest[:]) {
			return installedReplay{}, errors.Join(err, errors.New("invalid Accepted replay identity"))
		}
	}
	out.online, err = n.checkReplayReferences(height, digest)
	if err != nil {
		return installedReplay{}, err
	}
	// A digest identifies the replay record. Only a verified interval can
	// discharge an offline signature obligation. Its History policy may
	// still require the full native UPDATE.
	scope, err := n.recoveredHeight(ctx, height, digest)
	if err != nil {
		return installedReplay{}, err
	}
	if scope != nil {
		out.recovered = scope.daHistory
		out.penalties = scope.penalties
	} else if out.offline && !out.online {
		return installedReplay{}, errors.New("unsigned replay missing finalized publication")
	}
	if _, ok := row.Native(); !ok && !out.penalties.Covers(n.image, &r) {
		return installedReplay{}, protocol.ErrMissingCandidate
	}
	if !out.offline && !out.online {
		m, err := storage.LoadSignedMaterials(n.cl, row)
		out.signed = &m
		if err != nil {
			return installedReplay{}, err
		}
		out.online = true
	}
	return out, nil
}

// Every attached range must open the same record, even if another range
// would already suffice for signature verification.
func (n *workingState) checkReplayReferences(height uint64, digest protocol.PublicRecordHash) (bool, error) {
	covered := false
	for _, final := range []bool{false, true} {
		key := storage.SignatureReplayKey(height)
		if final {
			key = storage.FinalizedReplayKey(height)
		}
		has, err := n.cl.Has(key)
		if err != nil {
			return false, err
		}
		if !has {
			continue
		}
		ref, err := n.cl.Get(key)
		if err != nil {
			return false, err
		}
		if len(ref) != 2*common.HashLength || !bytes.Equal(ref[common.HashLength:], digest[:]) {
			return false, errors.New("range reference differs from installed replay identity")
		}
		if err := n.checkRetainedRange(height, common.Hash(ref[:common.HashLength]), final); err != nil {
			return false, err
		}
		covered = true
	}
	return covered, nil
}

// A shared native proof or cached observation cannot stand in for a missing
// link at a different height. Reclaimed updates have an authenticated range.
func (s installedReplay) checkHistoryLink(db ethdb.KeyValueReader, parent common.Hash) error {
	if update, _ := s.row.Public().Publication(parent); !update {
		return nil
	}
	key := storage.ArchiveSourceKey(s.row.Public().Header().Height)
	if s.recovered {
		if present, err := db.Has(key); err != nil || !present {
			return err
		}
	}
	ref, err := db.Get(key)
	if err != nil || !bytes.Equal(ref, storage.ReplaySourceKey(parent, s.row.Public().Body().BuildContext().PublicationPlan)) {
		return errors.Join(err, errors.New("missing or mismatched installed UPDATE reference"))
	}
	if present, err := db.Has(ref); err != nil || !present {
		return errors.Join(err, errors.New("missing installed UPDATE History"))
	}
	return nil
}

func (n *workingState) verifyStoredTransition(ctx context.Context, height uint64) (transition, *protocol.PublicReplay, error) {
	stored, err := n.loadReplay(ctx, height)
	if err != nil {
		return transition{}, nil, err
	}
	p := stored.row.Public()
	r := &p
	full, hasNative := stored.row.Native()
	if r.Body().BuildContext().Parent != n.head {
		return transition{}, nil, errors.New("stored replay parent mismatch")
	}
	if err := stored.checkHistoryLink(n.cl, n.source.parentRoot); err != nil {
		return transition{}, nil, err
	}
	var next transition
	switch {
	case stored.recovered:
		var raw []byte
		if update, _ := r.Publication(n.source.parentRoot); update {
			raw, err = n.image.ReadAnchorInput(n.cl, r.Body().BuildContext().PublicationPlan)
			if err != nil {
				return transition{}, nil, err
			}
		}
		var f *protocol.NativeReplay
		if hasNative {
			f = &full
		}
		next, err = n.verifyRecovered(ctx, r, f, stored.signed, raw, stored.penalties)
	case stored.signed == nil && hasNative:
		next, err = n.verifyNativeReplay(ctx, &full)
	case stored.signed == nil:
		next, err = n.verifyPublicPenalty(ctx, r, stored.penalties)
	default:
		if err := n.image.Schedule.CheckProduction(r.Body().BuildContext(), r.Body().Attempt()); err != nil {
			return transition{}, nil, err
		}
		result, _, verifyErr := n.verificationRound().VerifyMaterial(ctx, *stored.signed)
		if verifyErr != nil {
			return transition{}, nil, verifyErr
		}
		next, err = n.transitionFrom(r.Body().BuildContext().PublicationPlan, result)
	}
	if err != nil {
		return transition{}, nil, err
	}
	// An overlap can establish a conflict only against an authenticated
	// installed block. A damaged historical index must stop replay first.
	id, err := n.cl.Get(storage.CommitKey(height))
	if err != nil || !bytes.Equal(id, next.head.BlockID[:]) {
		return transition{}, nil, errors.Join(err, errors.New("installed commit differs from replay"))
	}
	if next.root != n.source.parentRoot {
		if err := checkReplayEndpoint(n.image, n.cl, next.anchor, height); err != nil {
			return transition{}, nil, err
		}
	}
	return next, r, nil
}

type retainedRange struct {
	id         common.Hash
	start, end uint64
	finalized  bool
}

func (n *workingState) checkRetainedRange(height uint64, id common.Hash, finalized bool) error {
	r := n.replayEvidence
	if r.id != id || r.finalized != finalized || r.start == 0 {
		if finalized {
			if _, err := n.reopenFinalized(id); err != nil {
				return err
			}
		} else if err := n.reopenSignature(id); err != nil {
			return err
		}
		r = n.replayEvidence
	}
	if height < r.start || height > r.end {
		return errors.New("height outside retained evidence")
	}
	return nil
}

// A fresh cursor checks the retained certificate and all its ordered inputs
// once before it can authorize a replay or replace an existing signature.
func (n *workingState) reopenFinalized(id common.Hash) (*finalizedRangeEvidence, error) {
	raw, err := n.cl.Get(finalityEvidenceKey(id))
	if err != nil {
		return nil, err
	}
	var f finalizedRangeEvidence
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	_, last, err := f.span()
	if err != nil || f.Record.ID != id || f.Record.RegisteredID == (common.Hash{}) || f.Route == (common.Hash{}) {
		return nil, errors.Join(err, errors.New("retained finalized evidence mismatch"))
	}
	if f.Record.Head.H != last.EndHeight || f.Record.Head.BlockID != last.LastBlockID || f.Record.Outbox == nil {
		return nil, errors.New("retained finalized endpoint mismatch")
	}
	j := finalizedJournal(f.Manifests, n.image.Schedule)
	if err := n.checkReplayBindings(j, &f); err != nil {
		return nil, err
	}
	n.replayEvidence = retainedRange{id: id, start: j.StartHeight, end: j.EndHeight, finalized: true}
	return &f, nil
}

func (n *workingState) reopenSignature(id common.Hash) error {
	raw, err := n.cl.Get(signatureArtifactKey(id))
	if err != nil {
		return err
	}
	var a protocol.ProofArtifact
	if err := protocol.UnmarshalSSZ(&a, raw); err != nil {
		return err
	}
	actual, err := a.ID()
	if err != nil || actual != id || a.Kind != protocol.SignatureRangeProof {
		return errors.New("retained signature proof mismatch")
	}
	j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil {
		return err
	}
	if err := n.checkReplayBindings(j, nil); err != nil {
		return err
	}
	n.replayEvidence = retainedRange{id: id, start: j.StartHeight, end: j.EndHeight}
	return nil
}

// Reopen the ordered bindings once per retained range on this replay cursor.
// An interrupted installation may still have the tail only in its selected
// staging rows, whereas a committed range must have every replay input.
func (n *workingState) checkReplayBindings(j protocol.SignaturePublicValues, cert *finalizedRangeEvidence) error {
	if j.NetworkInstanceID != n.image.NetworkInstanceID() || j.StartHeight == 0 || j.EndHeight < j.StartHeight {
		return errors.New("retained evidence outside installed network or history")
	}
	pending, err := n.cl.Has([]byte(rangeIntentKey))
	if err != nil {
		return err
	}
	var intent rangeInstallIntent
	if pending {
		raw, err := n.cl.Get([]byte(rangeIntentKey))
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &intent); err != nil {
			return err
		}
	}
	load := func(h uint64) (protocol.PublicReplay, error) {
		if pending && h > intent.Parent.H && h <= intent.StagedThrough {
			step, err := readEvidenceStep(n.cl, h)
			if err != nil {
				return protocol.PublicReplay{}, err
			}
			f, err := protocol.DecodeNativeReplay(step.Record)
			return f.Public(), err
		}
		return storage.LoadPublicReplay(n.cl, h)
	}
	if base := n.historyBase; base != nil && j.StartHeight <= base.Head.H {
		// A Genesis-starting overlap was independently replayed through the
		// imported snapshot before installation. Only the suffix is retained.
		if j.StartHeight != 1 || j.EndHeight <= base.Head.H || j.ParentBlockID != n.image.Commitments.GenesisBlockID {
			return errors.New("retained evidence lacks authenticated prefix")
		}
		suffix, err := da.SummarizeReplayRange(base.Head.H+1, j.EndHeight, load, n.image.Schedule)
		if err != nil || suffix.ParentBlockID != base.Head.BlockID || suffix.LastBlockID != j.LastBlockID || suffix.NetworkInstanceID != j.NetworkInstanceID || n.image.Schedule.VersionAt(suffix.StartExecutionTime) != j.ProtocolVersion {
			return errors.Join(err, errors.New("retained evidence differs from snapshot suffix"))
		}
		return nil
	}
	summaries, err := summarizeSpans(j, evidenceSpans(j, cert), load, n.image.Schedule)
	if err != nil {
		return err
	}
	return checkEvidenceSummaries(j, cert, summaries)
}

// CheckNativePenalty authenticates the supplement in an isolated witness.
// The caller still re-executes the full input on the installation state.
func (n *Node) CheckNativePenalty(ctx context.Context, public *protocol.PublicReplay, record, witness, opening []byte, viaDA bool) (protocol.NativeReplay, error) {
	var empty protocol.NativeReplay
	r, err := protocol.DecodeSignedRecord(record)
	if err != nil {
		return empty, err
	}
	r, err = r.Open()
	full := r.Native()
	if err != nil || public.Kind() != protocol.InvalidPayload || !public.Equal(full.Public()) {
		return empty, errors.Join(err, errors.New("native penalty does not match carrier"))
	}
	plan := full.Public().Body().BuildContext().PublicationPlan
	anchor := n.source.parent
	if viaDA {
		if plan != n.source.parentRoot {
			anchor, err = n.image.PublishedAnchor(opening, plan)
		}
	} else {
		anchor, err = n.working().planned(plan)
	}
	if err != nil {
		return empty, err
	}
	if _, err := n.replayWitness(ctx, &r, witness, n.head, n.source, n.frozen, anchor); err != nil {
		return empty, err
	}
	return full, nil
}
