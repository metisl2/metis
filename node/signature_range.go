// Package node installs authenticated consensus and execution history.
package node

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

const rangeIntentKey = "metis/pending-evidence-range"
const rangeProgressKey = "metis/pending-evidence-height"

// Steps are private staging rows. Only a synced rangeIntentKey selects a
// complete verified suffix for installation. A single JSON row for all 64
// Batches could exceed Pebble's value limit and the node's memory budget.
const rangeStepPrefix = "metis/pending-evidence-step/"

func rangeStepKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(rangeStepPrefix), h)
}

func clearRangeSteps(db ethdb.KeyValueRangeDeleter) error {
	return db.DeleteRange([]byte(rangeStepPrefix), []byte("metis/pending-evidence-step0"))
}

// EvidenceHeight supplies one missing height. Witness is consumed in isolation
// before recording the installation intent and is regenerated during commit.
type EvidenceHeight struct {
	Record          protocol.NativeReplay
	Source, Witness []byte
	Keys            map[protocol.Hash]protocol.SigningKey
}

type rangeStep struct {
	Record []byte
	Source []byte
	Head   protocol.Head
	Outbox protocol.OutboxCheckpoint
}

type rangeInstallIntent struct {
	Finalized     *finalizedRangeEvidence `json:",omitempty"`
	Parent        protocol.Head
	Artifact      common.Hash
	StagedThrough uint64
}

func signatureArtifactKey(id common.Hash) []byte {
	return append([]byte("signature-artifact/"), id[:]...)
}
func signatureCoverageKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte("signature-coverage/"), h)
}

// SignatureEvidence returns retained verified coverage of a published height.
func (n *History) SignatureEvidence(h uint64) (*protocol.ProofArtifact, error) {
	if h == 0 || h > n.head.H {
		return nil, errors.New("height outside installed history")
	}
	ref, err := n.evidenceRange(signatureCoverageKey(h))
	if err != nil || ref.ID == (common.Hash{}) {
		return nil, err
	}
	raw, err := n.cl.Get(signatureArtifactKey(ref.ID))
	if err != nil {
		return nil, err
	}
	var a protocol.ProofArtifact
	if err := protocol.UnmarshalSSZ(&a, raw); err != nil {
		return nil, err
	}
	id, err := a.ID()
	if err != nil || ref.ID != id {
		return nil, errors.New("retained proof identity mismatch")
	}
	return &a, nil
}

// Only an installation may load a missing suffix or publish coverage. A nil
// installation verifies the archive against the existing records in place.
type rangeInstallation struct {
	load    func(uint64) (EvidenceHeight, error)
	matched *History
}

// VerifyArchiveRange checks one remote certificate under the coordinator.
// A failed archive check must leave all installed replay references intact.
func (n *Node) VerifyArchiveRange(ctx context.Context, v protocol.SignatureProofVerifier, a *protocol.ProofArtifact, s da.SettledManifests) error {
	if s != nil {
		return n.finalizedRange(ctx, s, nil)
	}
	return n.signatureRange(ctx, v, a, nil)
}

// InstallSignatureRange requires the coordinator and a caller that has checked
// live signer obligations. load supplies missing suffixes and any snapshot prefix
// that must be reconstructed from Genesis.
func (n *Node) InstallSignatureRange(ctx context.Context, v protocol.SignatureProofVerifier, a *protocol.ProofArtifact, load func(uint64) (EvidenceHeight, error)) error {
	return n.signatureRange(ctx, v, a, &rangeInstallation{load: load})
}

func (n *Node) signatureRange(ctx context.Context, v protocol.SignatureProofVerifier, a *protocol.ProofArtifact, install *rangeInstallation) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	if a == nil || v == nil || a.Kind != protocol.SignatureRangeProof {
		return errors.New("missing signature proof or verifier")
	}
	j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil {
		return err
	}
	id, err := a.ID()
	if err != nil {
		return err
	}
	return n.processEvidenceRange(ctx, j, id, a, v, nil, install)
}

// finalizedRangeEvidence certifies the heights of one finalized settlement by
// its Accepted record and the manifests of the Batches it accepted.
type finalizedRangeEvidence struct {
	Route     common.Hash
	Record    protocol.FinalizedRange
	Manifests da.SettledManifests
}

// span checks the retained manifests against the record's commitment and
// returns the first and last of them.
func (f *finalizedRangeEvidence) span() (first, last da.BatchManifest, err error) {
	if err := f.Manifests.Check(); err != nil {
		return first, last, err
	}
	id, err := f.Manifests.ID()
	if err != nil || id != f.Record.BatchCommitment {
		return first, last, errors.Join(err, errors.New("manifests differ from the Accepted record"))
	}
	return f.Manifests.First(), f.Manifests.Last(), nil
}

// A finalized journal spans a nonempty, verified settlement. Only a single
// Batch has an AuthListCommitment for the whole range; otherwise each
// manifest authenticates its own list in checkEvidenceSummaries.
func finalizedJournal(s da.SettledManifests, schedule protocol.Schedule) protocol.SignaturePublicValues {
	m := s.Span()
	j := protocol.SignaturePublicValues{
		NetworkInstanceID: m.NetworkInstanceID,
		ProtocolVersion:   schedule.VersionAt(m.StartExecutionTime),
		StartHeight:       m.StartHeight,
		EndHeight:         m.EndHeight,
		ParentBlockID:     m.ParentBlockID,
		LastBlockID:       m.LastBlockID,
	}
	if len(s) == 1 {
		j.AuthListCommitment = s.First().AuthListCommitment
	}
	return j
}

func finalityEvidenceKey(id common.Hash) []byte {
	return append([]byte("installed-finality/"), id[:]...)
}
func finalizedManifestKey(id common.Hash) []byte {
	return append([]byte("finalized-manifest/"), id[:]...)
}

// FinalizedCandidates returns facts authenticated by this node's own L1 verifier,
// including endpoints ahead of its local execution head.
func (n *History) FinalizedCandidates(after uint64) []protocol.FinalizedRange {
	view := n.settlement.facts()
	if view == nil {
		return nil
	}
	var out []protocol.FinalizedRange
	for _, r := range view.FinalizedRecords {
		if r.Head.H > after && r.BatchCommitment != (common.Hash{}) {
			out = append(out, r)
		}
	}
	return out
}

func (n *History) FinalizedManifest(id common.Hash) ([]byte, error) {
	return n.cl.Get(finalizedManifestKey(id))
}

// InstallFinalizedRange authenticates the forwarded manifests of one settlement
// using the locally verified Accepted identity, which commits to all of them.
// Its parent and successor include the Outbox.
func (n *Node) InstallFinalizedRange(ctx context.Context, s da.SettledManifests, load func(uint64) (EvidenceHeight, error)) error {
	return n.finalizedRange(ctx, s, &rangeInstallation{load: load})
}

// PrepareFinalizedHistory checks immutable installed inputs without holding the
// production coordinator. Invoke its returned commit under the coordinator.
func (n *Node) PrepareFinalizedHistory(ctx context.Context, s da.SettledManifests) (func() error, error) {
	view := n.History()
	if err := s.Check(); err != nil {
		return nil, err
	}
	first, last := s.First(), s.Last()
	if last.EndHeight > view.head.H {
		return nil, errors.New("finalized history is not installed")
	}
	id, err := s.ID()
	if err != nil {
		return nil, err
	}
	ref, err := view.evidenceRange(finalizedCoverageKey(last.EndHeight))
	if err != nil {
		return nil, err
	}
	if ref == (protocol.HistoryEvidenceRange{Start: first.StartHeight, End: last.EndHeight, ID: id}) {
		return func() error { return n.InstallFinalizedRange(ctx, s, nil) }, nil
	}
	records := view.Records()
	for _, m := range s {
		derived, err := da.SummarizeReplayRange(m.StartHeight, m.EndHeight, func(h uint64) (protocol.PublicReplay, error) {
			if err := ctx.Err(); err != nil {
				return protocol.PublicReplay{}, err
			}
			r, err := records.InstalledPublicReplay(h)
			if err == nil {
				err = view.checkRangeKeys(r, nil, nil)
			}
			return r, err
		}, view.image.Schedule)
		if err != nil {
			return nil, err
		}
		if err := m.CheckReplayCommitments(derived); err != nil {
			return nil, err
		}
	}
	return func() error { return n.finalizedRange(ctx, s, &rangeInstallation{matched: view}) }, nil
}

func (n *Node) finalizedRange(ctx context.Context, s da.SettledManifests, install *rangeInstallation) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.Check(); err != nil {
		return err
	}
	id, err := s.ID()
	if err != nil {
		return err
	}
	view := n.settlement.facts()
	if view == nil {
		return errors.New("local finalized evidence unavailable")
	}
	end, err := n.finalizedEndpoints(view, s, id)
	if err != nil {
		return err
	}
	if retained, err := n.hasFinalizedCertificate(ctx, s, id, end, view.Instance); err != nil || retained {
		return err
	}
	first, last := s.First(), s.Last()
	j := finalizedJournal(s, n.image.Schedule)
	if j.ProtocolVersion != n.image.Schedule.VersionAt(last.EndExecutionTime) {
		return errors.New("settlement crosses an upgrade")
	}
	if install != nil && install.matched != nil {
		if install.matched.cl != n.cl || last.EndHeight > n.head.H || first.NetworkInstanceID != n.image.NetworkInstanceID() || last.LastBlockID != end.Head.BlockID {
			return errors.New("matched finalized history changed")
		}
		// The current endpoint and parent above authenticate the immutable prefix
		// whose replay and role commitments were checked during preparation.
		parent, err := n.Records().BlockIDAt(first.StartHeight - 1)
		if err != nil || parent != first.ParentBlockID {
			return errors.Join(err, errors.New("finalized parent changed"))
		}
		if err := n.checkPendingRange(); err != nil {
			return err
		}
		if err := n.checkOverlapPenalties(ctx, j.StartHeight, j.EndHeight); err != nil {
			return err
		}
		return n.commitEvidenceRange(ctx, j, nil, rangeInstallIntent{Parent: n.head, Artifact: end.ID, Finalized: &finalizedRangeEvidence{view.Instance, *end, s}}, nil)
	}
	return n.processEvidenceRange(ctx, j, end.ID, nil, nil, &finalizedRangeEvidence{view.Instance, *end, s}, install)
}

// finalizedEndpoints finds the Accepted record that commits to the manifests
// and ends where they end, and requires their parent to be an authenticated
// endpoint too. The endpoints between the manifests have no record.
func (n *Node) finalizedEndpoints(view *protocol.SettlementFacts, s da.SettledManifests, id common.Hash) (*protocol.FinalizedRange, error) {
	var end *protocol.FinalizedRange
	m := s.Span()
	parentOK := m.StartHeight == 1
	for i := range view.FinalizedRecords {
		r := &view.FinalizedRecords[i]
		if r.Head.H == m.StartHeight-1 && r.Head.BlockID == m.ParentBlockID && r.Outbox != nil {
			installed, err := n.Records().InstalledHeadAt(r.Head.H)
			if err != nil {
				return nil, err
			}
			outbox, err := n.InstalledOutbox(installed)
			if err != nil {
				return nil, err
			}
			parentOK = installed.BlockAnchor() == r.Head && outbox == *r.Outbox
		}
		if r.Head.H == m.EndHeight && r.BatchCommitment == id && r.Outbox != nil && r.RegisteredID != (common.Hash{}) {
			end = r
		}
	}
	if !parentOK || end == nil {
		return nil, errors.New("finalized settlement range lacks authenticated endpoints")
	}
	return end, nil
}

func (n *Node) hasFinalizedCertificate(ctx context.Context, s da.SettledManifests, id common.Hash, end *protocol.FinalizedRange, route common.Hash) (bool, error) {
	m := s.Span()
	if m.EndHeight > n.head.H {
		return false, nil
	}

	installed, err := n.Records().InstalledHeadAt(m.EndHeight)
	if err != nil {
		return false, err
	}
	outbox, err := n.InstalledOutbox(installed)
	if err != nil || installed.BlockAnchor() != end.Head || outbox != *end.Outbox {
		return false, errors.Join(err, errors.New("installed endpoint differs from finalized settlement range"))
	}
	// The completed coverage index and its certificate commit atomically. A
	// repeated audit can reuse them after rechecking the current L1 endpoints.
	ref, err := n.evidenceRange(finalizedCoverageKey(m.EndHeight))
	if err != nil {
		return false, err
	}
	if ref == (protocol.HistoryEvidenceRange{Start: m.StartHeight, End: m.EndHeight, ID: id}) {
		raw, err := n.cl.Get(finalityEvidenceKey(end.ID))
		if err != nil {
			return false, err
		}
		var prior finalizedRangeEvidence
		if err := json.Unmarshal(raw, &prior); err != nil {
			return false, err
		}
		if prior.Route != route ||
			!prior.Manifests.Equal(s) ||
			prior.Record.ID != end.ID ||
			prior.Record.BatchCommitment != id ||
			prior.Record.Outbox == nil ||
			*prior.Record.Outbox != outbox ||
			installed.BlockAnchor() != prior.Record.Head {
			return false, errors.New("retained certificate differs from finalized view")
		}
		return true, n.checkOverlapPenalties(ctx, m.StartHeight, m.EndHeight)
	}
	return false, nil
}

func (n *Node) processEvidenceRange(ctx context.Context, j protocol.SignaturePublicValues, id common.Hash, a *protocol.ProofArtifact, v protocol.SignatureProofVerifier, final *finalizedRangeEvidence, install *rangeInstallation) error {
	var load func(uint64) (EvidenceHeight, error)
	if install != nil {
		load = install.load
	}
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	if j.StartHeight-1 > n.head.H || j.NetworkInstanceID != n.image.NetworkInstanceID() {
		return errors.New("range outside installed network or history")
	}
	if j.EndHeight > n.head.H && (n.observed != nil || load == nil) {
		return errors.New("signature install requires a clear observed head and complete suffix")
	}
	if err := n.checkPendingRange(); err != nil {
		return err
	}
	parent, err := n.Records().BlockIDAt(j.StartHeight - 1)
	if err != nil || parent != j.ParentBlockID {
		return errors.Join(err, errors.New("signature range parent mismatch"))
	}
	if j.EndHeight <= n.head.H {
		last, err := n.Records().BlockIDAt(j.EndHeight)
		if err != nil || last != j.LastBlockID {
			return errors.Join(err, errors.New("proof endpoint differs from installed history"))
		}
	}

	intent := rangeInstallIntent{Parent: n.head, Artifact: id, Finalized: final}
	// A failed preflight may leave only unselected staging rows. Never
	// discard steps after committing the durable recovery marker.
	committing := false
	defer func() {
		if !committing && !n.halted && intent.StagedThrough != 0 {
			_ = clearRangeSteps(n.cl)
		}
	}()
	keys := make(map[protocol.Hash]protocol.SigningKey)
	summaries, err := n.prepareEvidenceRange(ctx, j, evidenceSpans(j, final), &intent, keys, load)
	if err != nil {
		return err
	}
	if err := checkEvidenceSummaries(j, final, summaries); err != nil {
		return err
	}
	if final == nil {
		if err := v.Verify(ctx, j, a); err != nil {
			return err
		}
	}
	if err := n.checkOverlapPenalties(ctx, j.StartHeight, min(j.EndHeight, n.head.H)); err != nil {
		return err
	}
	if err := n.checkRangeFinality(intent, a); err != nil {
		return err
	}
	if j.EndHeight > n.head.H {
		if err := n.checkRangeAuthorization(intent, a); err != nil {
			return err
		}
	}
	if install == nil {
		return nil
	}
	committing = true
	return n.commitEvidenceRange(ctx, j, a, intent, keys)
}

// Compare only after the entire suffix and its proof or settlement have
// authenticated the replay inputs. An unverified peer cannot cause a halt.
func (n *Node) checkRangeAuthorization(intent rangeInstallIntent, proof *protocol.ProofArtifact) error {
	observed, err := storage.ReadObservedAuction(n.cl, n.image.Schedule)
	if err != nil {
		return err
	}
	latest, err := storage.LatestAuthorization(n.cl, n.head.H+1, n.image.Schedule)
	if err != nil {
		return err
	}
	if observed == nil && latest == nil {
		return nil
	}
	step, err := readEvidenceStep(n.cl, n.head.H+1)
	if err != nil {
		return err
	}
	r, err := protocol.DecodeNativeReplay(step.Record)
	if err != nil {
		return err
	}
	if installed, auction := r.Public().Body().Auction(); auction && (observed == nil || !consensus.ConflictsWithResult(observed, installed.Open, installed.Selection, installed.Decision.DecisionWindowStart)) &&
		(latest == nil || latest.Open.Open == installed.Open && latest.Selected.Selection == installed.Selection && protocol.CompatibleDecisionWindow(installed.Open, latest.Recovery.WindowStart(installed.Selection), installed.Decision.DecisionWindowStart)) {
		return nil
	}
	raw, err := json.Marshal(struct {
		Observed      *protocol.PublicAuction
		Authorization *protocol.DeliveryAuthorization
		Record        []byte
		Range         rangeInstallIntent
		Proof         *protocol.ProofArtifact
	}{observed, latest, step.Record, intent, proof})
	if err != nil {
		return err
	}
	return n.haltOnConflict(raw)
}

// evidenceSpans are the heights each commitment of the evidence covers: every
// manifest of a finalized settlement, or the whole journal of a proof.
func evidenceSpans(j protocol.SignaturePublicValues, final *finalizedRangeEvidence) [][2]uint64 {
	if final == nil {
		return [][2]uint64{{j.StartHeight, j.EndHeight}}
	}
	spans := make([][2]uint64, 0, len(final.Manifests))
	for _, m := range final.Manifests {
		spans = append(spans, [2]uint64{m.StartHeight, m.EndHeight})
	}
	return spans
}

func checkEvidenceSummaries(j protocol.SignaturePublicValues, final *finalizedRangeEvidence, summaries []da.BatchManifest) error {
	if final != nil {
		// Each manifest commits to its own heights, endpoints and role list.
		for i, m := range final.Manifests {
			if err := m.CheckReplayCommitments(summaries[i]); err != nil {
				return err
			}
		}
		return nil
	}
	if derived := summaries[0]; derived.StartHeight != j.StartHeight ||
		derived.EndHeight != j.EndHeight ||
		derived.NetworkInstanceID != j.NetworkInstanceID ||
		derived.ParentBlockID != j.ParentBlockID ||
		derived.LastBlockID != j.LastBlockID ||
		derived.AuthListCommitment != j.AuthListCommitment {
		return errors.New("signature journal differs from complete history")
	}
	return nil
}

// summarizeSpans summarizes each of spans, which partition the heights of j in
// order, from one pass of replay.
func summarizeSpans(j protocol.SignaturePublicValues, spans [][2]uint64, replay func(uint64) (protocol.PublicReplay, error), schedule protocol.Schedule) ([]da.BatchManifest, error) {
	summaries := make([]da.BatchManifest, 0, len(spans))
	next := j.StartHeight
	for _, span := range spans {
		if span[0] != next || span[1] < span[0] || span[1] > j.EndHeight {
			return nil, errors.New("evidence spans do not partition the range")
		}
		m, err := da.SummarizeReplayRange(span[0], span[1], replay, schedule)
		if err != nil {
			return nil, err
		}
		if schedule.VersionAt(m.StartExecutionTime) != j.ProtocolVersion {
			return nil, errors.New("evidence differs from authenticated protocol version")
		}
		summaries = append(summaries, m)
		next = span[1] + 1
	}
	if next != j.EndHeight+1 {
		return nil, errors.New("evidence spans do not partition the range")
	}
	return summaries, nil
}

func (n *Node) checkPendingRange() error {
	for _, k := range []string{storage.PendingRecordKey, rangeIntentKey} {
		pending, err := n.cl.Has([]byte(k))
		if err != nil || pending {
			return errors.Join(err, errors.New("pending installation"))
		}
	}
	return nil
}

// prepareEvidenceRange replays the heights of j once and summarizes each of
// spans, which partition them in order.
func (n *Node) prepareEvidenceRange(ctx context.Context, j protocol.SignaturePublicValues, spans [][2]uint64, intent *rangeInstallIntent, keys map[protocol.Hash]protocol.SigningKey, load func(uint64) (EvidenceHeight, error)) ([]da.BatchManifest, error) {
	work := n.fork()
	base := n.Records().HistoryBaseHeight()
	var prefix ArchiveCursor
	if j.StartHeight <= base {
		if load == nil || j.StartHeight != 1 || j.EndHeight < base {
			return nil, errors.New("snapshot overlap needs a complete prefix from an authenticated parent")
		}
		prefix = n.GenesisArchiveCursor()
	}
	outbox, err := n.InstalledOutbox(n.head)
	if err != nil {
		return nil, err
	}
	replay := func(h uint64) (protocol.PublicReplay, error) {
		var input EvidenceHeight
		if err := ctx.Err(); err != nil {
			return input.Record.Public(), err
		}
		if h > base && h <= n.head.H {
			p, err := n.Records().InstalledPublicReplay(h)
			if err != nil {
				return p, err
			}
			return p, n.checkRangeKeys(p, nil, keys)
		}
		input, err = load(h)
		if err != nil {
			return input.Record.Public(), err
		}
		// Check source finality before key availability, even in the prefix.
		if h <= base {
			prefix, _, err = n.AdvanceProvenArchiveCursor(ctx, prefix, &input.Record, storage.ReplayBundle{Source: input.Source, Witness: input.Witness}, nil)
			if err == nil && h == base {
				var resumed ArchiveCursor
				resumed, err = n.ResumeAfterSnapshot(prefix, work.archiveCursor())
				work.tentative = resumed.sources
			}
			if err != nil {
				return input.Record.Public(), err
			}
			return input.Record.Public(), n.checkRangeKeys(input.Record.Public(), input.Keys, keys)
		}
		parent := work.source.parent
		step, err := work.preflightReplay(ctx, &input, &outbox, n.HaltL1Source)
		if err != nil {
			return input.Record.Public(), err
		}
		if err := n.checkRangeKeys(input.Record.Public(), input.Keys, keys); err != nil {
			return input.Record.Public(), err
		}
		return input.Record.Public(), n.stageEvidenceStep(intent, step, work, parent)
	}
	return summarizeSpans(j, spans, replay, n.image.Schedule)
}

func (n *Node) stageEvidenceStep(intent *rangeInstallIntent, step rangeStep, work *workingState, parent l1source.Anchor) error {
	encoded, err := json.Marshal(step)
	if err != nil {
		return err
	}
	if err := n.cl.Put(rangeStepKey(step.Head.H), encoded); err != nil {
		return err
	}
	height := step.Head.H
	intent.StagedThrough = height
	if work.source.parent.BeaconSlot > parent.BeaconSlot {
		work.tentative.index(parent, func() ([]byte, error) {
			row, err := readEvidenceStep(n.cl, height)
			return row.Source, err
		})
	}
	return nil
}

func readEvidenceStep(db ethdb.KeyValueReader, height uint64) (rangeStep, error) {
	var step rangeStep
	raw, err := db.Get(rangeStepKey(height))
	if err != nil {
		return step, err
	}
	if err := json.Unmarshal(raw, &step); err != nil || step.Head.H != height {
		return step, errors.Join(err, errors.New("incomplete staged evidence range"))
	}
	return step, nil
}

func (n *History) checkRangeKeys(r protocol.PublicReplay, supplied, keys map[protocol.Hash]protocol.SigningKey) error {
	if r.Kind() == protocol.Normal {
		if err := n.image.Schedule.CheckProduction(r.Body().BuildContext(), r.Body().Attempt()); err != nil {
			return err
		}
		obs, err := r.KeyRevealAuthStatements()
		if err != nil {
			return err
		}
		// A cached preimage proves availability only. All NORMAL reveals,
		// including business rejections, require eligibility at inclusion.
		enrollment := n.image.Schedule.Rules(r.Body().BuildContext().ProtocolVersion).Enrollment
		for _, o := range obs {
			if !enrollment.Allows(o.Algorithm) {
				return protocol.ErrUnsupportedSignatureAlgorithm
			}
			ref := protocol.KeyRecord{Algorithm: o.Algorithm, KeyID: o.Context.KeyID}
			if k, ok := keys[ref.KeyID]; ok && k.Algorithm == ref.Algorithm {
				continue
			}
			if _, err := n.PublicKey(ref); err == nil {
				continue
			} else if !errors.Is(err, protocol.ErrPublicKeyUnavailable) {
				return err
			}
			k, available := supplied[ref.KeyID]
			if !available || k.Algorithm != ref.Algorithm {
				return errors.New("missing NORMAL public key")
			}
			if err := protocol.ValidatePublicKeyPreimage(protocol.NetworkInstanceID(n.image.NetworkInstanceID()), k.Algorithm, ref.KeyID, k.PublicKey); err != nil {
				return err
			}
			keys[ref.KeyID] = k
		}
	}
	return nil
}

func (work *workingState) preflightReplay(ctx context.Context, input *EvidenceHeight, outbox *protocol.OutboxCheckpoint, halt sourceHalt) (rangeStep, error) {
	r := &input.Record
	work.replaySource = nil
	if err := work.prepareReplaySource(input.Source, provenPlan(new(r.Public())), halt); err != nil {
		return rangeStep{}, err
	}
	anchor, err := work.planned(r.Public().Body().BuildContext().PublicationPlan)
	if err != nil {
		return rangeStep{}, err
	}
	next, err := work.round().ReplayProofWitness(ctx, r, input.Witness, func(disk ethdb.Database) core.ChainContext {
		return executionHeaders{work.head, work.config, disk, work.image.Execution.Number}
	})
	if err != nil {
		return rangeStep{}, fmt.Errorf("signature witness H%d: %w", r.Public().Header().Height, err)
	}
	raw, err := r.MarshalSSZ()
	if err != nil {
		return rangeStep{}, err
	}

	if work.replaySource != nil {
		work.tentative.advance(&work.replaySource.history, next.Head.E != work.head.E)
	}
	if next.Head.E != work.head.E {
		*outbox = next.Outbox
		work.source.applied = work.source.parentRoot
		work.source.parent, work.source.parentRoot = anchor, r.Public().Body().BuildContext().PublicationPlan
		work.frozen.OriginStorageRoot = next.OriginStorageRoot
		clear(work.verified)
	}
	work.head = next.Head
	return rangeStep{raw, input.Source, next.Head, *outbox}, nil
}

// Reopen just the finalized endpoints in the newly staged suffix. A settlement
// of 64 Batches can span many thousands of heights between those endpoints.
func (n *Node) checkRangeFinality(intent rangeInstallIntent, proof *protocol.ProofArtifact) error {
	if view := n.settlement.facts(); view != nil {
		check := func(h protocol.BlockAnchor, box *protocol.OutboxCheckpoint) error {
			if h.H <= intent.Parent.H || h.H > intent.StagedThrough {
				return nil
			}
			end, err := readEvidenceStep(n.cl, h.H)
			if err != nil {
				return err
			}
			if end.Head.BlockAnchor() != h || box != nil && end.Outbox != *box {
				raw, err := json.Marshal(struct {
					Settlement *protocol.SettlementFacts
					Range      rangeInstallIntent
					Proof      *protocol.ProofArtifact
				}{view, intent, proof})
				if err != nil {
					return err
				}
				return n.haltOnConflict(raw)
			}
			return nil
		}
		for _, f := range view.FinalizedRecords {
			if err := check(f.Head, f.Outbox); err != nil {
				return err
			}
		}
		if view.Finalized != nil {
			if err := check(*view.Finalized, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// The ordered manifests are public transport material. Publishing them alone
// neither authenticates a peer's range nor grants a local signing identity.
func stageFinalizedManifests(rows ethdb.KeyValueWriter, commitment common.Hash, manifests da.SettledManifests) error {
	raw, err := manifests.ABIEncode()
	if err != nil {
		return err
	}
	return rows.Put(finalizedManifestKey(commitment), raw)
}

// A signature authenticates the signed decision. Reusing a public-only penalty
// also depends on the original Accepted interval and its currently approved
// State relation. Reopen those dependencies on a fresh cursor for this check.
func (n *Node) checkOverlapPenalties(ctx context.Context, from, through uint64) error {
	if from > through {
		return nil
	}
	var work *workingState
	return storage.CheckPublicPenalties(n.cl, from, through, func(h uint64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if work == nil {
			work = n.fork()
		}
		stored, err := work.loadReplay(ctx, h)
		if err != nil {
			return fmt.Errorf("installed penalty H%d: %w", h, err)
		}
		if _, ok := stored.row.Native(); ok {
			return errors.New("candidate gap differs from installed penalty")
		}
		return nil
	})
}

func (n *Node) commitEvidenceRange(ctx context.Context, j protocol.SignaturePublicValues, a *protocol.ProofArtifact, intent rangeInstallIntent, keys map[protocol.Hash]protocol.SigningKey) error {
	final, id := intent.Finalized, intent.Artifact
	for ref, k := range keys {
		if err := n.RetainPublicKey(protocol.KeyRecord{Algorithm: k.Algorithm, KeyID: ref}, k.PublicKey); err != nil {
			return err
		}
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	if final != nil {
		if err := stageFinalizedManifests(rows, final.Record.BatchCommitment, final.Manifests); err != nil {
			return err
		}
		encoded, err := json.Marshal(final)
		if err != nil {
			return err
		}
		if err := rows.Put(finalityEvidenceKey(id), encoded); err != nil {
			return err
		}
	} else {
		encoded, err := protocol.MarshalSSZ(a)
		if err != nil {
			return err
		}
		if err := rows.Put(signatureArtifactKey(id), encoded); err != nil {
			return err
		}
	}
	if intent.StagedThrough == 0 {
		if err := n.indexRangeCoverage(ctx, rows, j, &intent); err != nil {
			return err
		}
	} else {
		raw, err := json.Marshal(intent)
		if err != nil {
			return err
		}
		if err := rows.Put([]byte(rangeIntentKey), raw); err != nil {
			return err
		}
	}
	if err := rows.Write(); err != nil {
		return err
	}
	if err := n.cl.SyncKeyValue(); err != nil {
		n.markHalted()
		return err
	}
	if intent.StagedThrough == 0 {
		return nil
	}
	if n.afterSync != nil {
		n.afterSync("signature-intent")
	}
	if err := n.finishEvidenceRange(context.WithoutCancel(ctx), intent, j); err != nil {
		n.markHalted()
		return err
	}
	return nil
}

func finalizedCoverageKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte("finalized-coverage/"), h)
}

func (n *Node) indexRangeCoverage(ctx context.Context, batch ethdb.Batch, j protocol.SignaturePublicValues, intent *rangeInstallIntent) error {
	key := signatureCoverageKey
	id := intent.Artifact
	if intent.Finalized != nil {
		id = intent.Finalized.Record.BatchCommitment
		key = finalizedCoverageKey
	}
	ref := protocol.HistoryEvidenceRange{Start: j.StartHeight, End: j.EndHeight, ID: id}
	raw, err := protocol.MarshalSSZ(&ref)
	if err != nil {
		return err
	}
	for h := j.StartHeight; ; h++ {
		if h <= intent.Parent.H {
			if err := n.replaceProofReference(ctx, batch, h, intent); err != nil {
				return err
			}
		}
		if err := batch.Put(key(h), raw); err != nil {
			return err
		}
		if h == j.EndHeight {
			return nil
		}
	}
}

// Rebind only rows that depended on a prior standalone proof. Native
// signatures and finalized authority keep their existing retention rules.
func (n *Node) replaceProofReference(ctx context.Context, batch ethdb.Batch, h uint64, intent *rangeInstallIntent) error {
	key := storage.SignatureReplayKey(h)
	has, err := n.cl.Has(key)
	if err != nil || !has {
		return err
	}
	ref, err := n.cl.Get(key)
	if err != nil {
		return err
	}
	stored, err := n.working().loadReplay(ctx, h)
	if err != nil {
		return err
	}
	if !stored.online || len(ref) != 2*common.HashLength {
		return errors.New("invalid installed proof reference")
	}
	if err := n.checkInstalledSource(stored); err != nil {
		return err
	}
	if intent.Finalized != nil {
		if err := batch.Delete(key); err != nil {
			return err
		}
		key = storage.FinalizedReplayKey(h)
	}
	copy(ref, intent.Artifact[:])
	return batch.Put(key, ref)
}

func (n *History) evidenceRange(key []byte) (protocol.HistoryEvidenceRange, error) {
	var ref protocol.HistoryEvidenceRange
	has, err := n.cl.Has(key)
	if err != nil || !has {
		return ref, err
	}
	raw, err := n.cl.Get(key)
	if err != nil {
		return ref, err
	}
	err = protocol.UnmarshalSSZ(&ref, raw)
	return ref, err
}

func (n *History) EvidenceCoverage(h uint64) (signature, finalized protocol.HistoryEvidenceRange, err error) {
	if h == 0 || h > n.head.H {
		return
	}
	signature, err = n.evidenceRange(signatureCoverageKey(h))
	if err != nil {
		return
	}
	if signature.ID != (common.Hash{}) {
		var retained bool
		retained, err = n.cl.Has(signatureArtifactKey(signature.ID))
		if err != nil {
			return
		}
		if !retained {
			signature = protocol.HistoryEvidenceRange{}
		}
	}
	finalized, err = n.evidenceRange(finalizedCoverageKey(h))
	return
}

// Only the final CL batch selects the successor CommonHead. Progress names the
// last synced execution/archive pair. Replay verifies any durable successor.
func (n *Node) finishEvidenceRange(ctx context.Context, intent rangeInstallIntent, j protocol.SignaturePublicValues) error {
	if intent.Parent != n.head || intent.StagedThrough != j.EndHeight || intent.StagedThrough <= intent.Parent.H {
		return errors.New("signature intent parent mismatch")
	}
	work := installer{
		installedState: n.installedState, installedBackend: n.installedBackend,
		replayCursor: n.branchCursor(), l1Archive: n.l1Archive, afterSync: n.afterSync,
	}
	// The recovered prefix and newly committed suffix are published together.
	// Keep only their accounting values until the final batch succeeds.
	var samples []productionSample
	metrics := telemetry.From(ctx)
	var collect func(*protocol.PublicReplay, transition)
	if metrics != nil {
		collect = func(r *protocol.PublicReplay, next transition) {
			samples = append(samples, sampleProduction(r, work.native, next, work.frozen.Escrow, work.source.parentRoot))
		}
	}
	if err := work.restoreRangeProgress(ctx, j.EndHeight, collect); err != nil {
		return err
	}
	for work.head.H < intent.StagedThrough {
		step, err := readEvidenceStep(work.cl, work.head.H+1)
		if err != nil {
			return err
		}
		if err := work.commitReplayStep(ctx, step, &intent, collect, n.HaltL1Source); err != nil {
			return err
		}
		if n.afterSync != nil {
			n.afterSync("signature-height")
		}
	}
	if work.head.H != j.EndHeight || work.head.BlockID != j.LastBlockID {
		return errors.New("incomplete signature installation")
	}
	if err := work.checkInstalled(work.head); err != nil {
		return err
	}
	// Publication may resume a durable intent in a different process.
	if err := n.checkOverlapPenalties(ctx, j.StartHeight, intent.Parent.H); err != nil {
		return err
	}
	batch := n.cl.NewBatch()
	defer batch.Close()
	if err := n.indexRangeCoverage(ctx, batch, j, &intent); err != nil {
		return err
	}
	if err := clearRangeSteps(batch); err != nil {
		return err
	}
	for _, k := range []string{rangeIntentKey, rangeProgressKey} {
		if err := batch.Delete([]byte(k)); err != nil {
			return err
		}
	}
	if err := storage.PublishHead(n.cl, batch, work.head); err != nil {
		return err
	}
	n.installedState, n.source, n.frozen, n.verified = work.installedState, work.source, work.frozen, work.verified
	if err := n.publishAdvance(); err != nil {
		return err
	}
	for _, sample := range samples {
		sample.publish(ctx, metrics)
	}
	return nil
}

func (work *installer) restoreRangeProgress(ctx context.Context, end uint64, collect func(*protocol.PublicReplay, transition)) error {
	has, err := work.cl.Has([]byte(rangeProgressKey))
	if err != nil {
		return err
	}
	if has {
		raw, err := work.cl.Get([]byte(rangeProgressKey))
		if err != nil {
			return err
		}
		if len(raw) != 8 {
			return errors.New("invalid signature progress")
		}
		h := binary.BigEndian.Uint64(raw)
		if h <= work.head.H || h > end {
			return errors.New("invalid signature progress height")
		}
		if err := work.working().replayTo(ctx, h, collect); err != nil {
			return err
		}
	}
	return nil
}

func (work *installer) commitReplayStep(ctx context.Context, step rangeStep, intent *rangeInstallIntent, collect func(*protocol.PublicReplay, transition), halt sourceHalt) error {
	if root := work.durablePathRoot(); root != work.head.ExecutionRoot {
		if root != step.Head.ExecutionRoot {
			return errors.New("unexpected pending signature path root")
		}
		if err := storage.WaitPathHistory(ctx, work.trie); err != nil {
			return err
		}
	}
	r, err := protocol.DecodeNativeReplay(step.Record)
	if err != nil {
		return err
	}
	view := work.working()
	view.replaySource = nil
	if err := view.prepareReplaySource(step.Source, provenPlan(new(r.Public())), halt); err != nil {
		return err
	}
	next, err := view.verifyNativeReplay(ctx, &r)
	if err != nil {
		return err
	}
	if next.head != step.Head {
		return errors.New("stateful signature replay differs from witness")
	}
	if err := work.installExecution(next); err != nil {
		return err
	}
	if err := work.archiveTransition(next, r.Public(), func(rows ethdb.Batch) error {
		key := storage.SignatureReplayKey(next.head.H)
		if intent.Finalized != nil {
			key = storage.FinalizedReplayKey(next.head.H)
		}
		return storage.StoreRangeReplay(rows, r, key, intent.Artifact)
	}); err != nil {
		return err
	}
	rows := work.cl.NewBatch()
	err = work.stageRangeProgress(rows, next)
	rows.Close()
	if err != nil {
		return err
	}
	next.native.Tree.EndTrace()
	if collect != nil {
		collect(new(r.Public()), next)
	}
	view.advance(next)
	return nil
}

func (n *installer) stageRangeProgress(rows ethdb.Batch, next transition) error {
	h := next.head.H
	if err := n.carrySource(next, rows); err != nil {
		return err
	}
	if err := rows.Put(storage.CommitKey(h), next.head.BlockID[:]); err != nil {
		return err
	}
	if err := rows.Put([]byte(rangeProgressKey), binary.BigEndian.AppendUint64(nil, h)); err != nil {
		return err
	}
	if err := rows.Write(); err != nil {
		return err
	}
	return n.cl.SyncKeyValue()
}

func (n *Node) restoreEvidenceRange(ctx context.Context) error {
	has, err := n.cl.Has([]byte(rangeIntentKey))
	if err != nil {
		return err
	}
	if !has {
		// A restart may interrupt preflight before any intent was approved.
		// A halted node retains the rows referenced by its conflict evidence.
		if n.halted {
			return nil
		}
		it := n.cl.NewIterator([]byte(rangeStepPrefix), nil)
		staged := it.Next()
		err := it.Error()
		it.Release()
		if err != nil || !staged {
			return err
		}
		return clearRangeSteps(n.cl)
	}
	raw, err := n.cl.Get([]byte(rangeIntentKey))
	if err != nil {
		return err
	}
	var intent rangeInstallIntent
	if err := json.Unmarshal(raw, &intent); err != nil {
		return err
	}
	if err := n.working().checkRetainedRange(intent.StagedThrough, intent.Artifact, intent.Finalized != nil); err != nil {
		return err
	}
	if f := intent.Finalized; f != nil {
		first, last, err := f.span()
		if err != nil || intent.Artifact != f.Record.ID {
			return errors.Join(err, errors.New("invalid pending finalized range"))
		}
		return n.finishEvidenceRange(ctx, intent, protocol.SignaturePublicValues{StartHeight: first.StartHeight, EndHeight: last.EndHeight, LastBlockID: last.LastBlockID})
	}
	raw, err = n.cl.Get(signatureArtifactKey(intent.Artifact))
	if err != nil {
		return err
	}
	var a protocol.ProofArtifact
	if err := protocol.UnmarshalSSZ(&a, raw); err != nil {
		return err
	}
	id, err := a.ID()
	if err != nil || id != intent.Artifact {
		return errors.New("pending proof identity mismatch")
	}
	j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil {
		return err
	}
	return n.finishEvidenceRange(ctx, intent, j)
}

// CheckSignatureConflict authenticates the complete offered statement before
// comparing its Result obligations to roles in jointly installed history.
func (n *Node) CheckSignatureConflict(ctx context.Context, v protocol.SignatureProofVerifier, a *protocol.ProofArtifact, records []protocol.NativeReplay) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	if a == nil || v == nil || a.Kind != protocol.SignatureRangeProof || len(records) == 0 {
		return errors.New("missing signature evidence")
	}
	j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil {
		return err
	}
	source := n.image.Schedule.VersionAt(records[0].Public().Body().BuildContext().ExecutionTime)
	if j.NetworkInstanceID != n.image.NetworkInstanceID() || j.ProtocolVersion != source || j.StartHeight == 0 || j.EndHeight < j.StartHeight || j.EndHeight-j.StartHeight != uint64(len(records))-1 {
		return errors.New("different network, version or interval")
	}
	derived, err := da.SummarizeReplayRange(j.StartHeight, j.EndHeight, func(h uint64) (protocol.PublicReplay, error) { return records[h-j.StartHeight].Public(), ctx.Err() }, n.image.Schedule)
	if err != nil || derived.NetworkInstanceID != j.NetworkInstanceID || derived.ParentBlockID != j.ParentBlockID || derived.LastBlockID != j.LastBlockID || derived.AuthListCommitment != j.AuthListCommitment {
		return errors.Join(err, errors.New("conflict evidence differs from statement"))
	}
	if err := v.Verify(ctx, j, a); err != nil {
		return err
	}
	for i := range records {
		r := &records[i]
		h := r.Public().Header().Height
		if h < n.Records().FirstRecord() || h > n.head.H {
			continue
		}
		prior, err := n.authenticatedReplay(h)
		if err != nil {
			return err
		}
		if prior.Header() == r.Public().Header() || prior.Body().BuildContext().ValidatorKeyID != r.Public().Body().BuildContext().ValidatorKeyID {
			continue
		}
		// The installed role is authenticated by the native transition or the
		// complete installed range, including the historical parent role check.
		encoded := make([][]byte, len(records))
		for k := range records {
			encoded[k], err = records[k].MarshalSSZ()
			if err != nil {
				return err
			}
		}
		raw, err := json.Marshal(struct {
			Height   uint64
			Artifact *protocol.ProofArtifact
			Records  [][]byte
		}{h, a, encoded})
		if err != nil {
			return err
		}
		// Halting also pins the installed side, including its original signatures
		// or immutable proof, finalized binding and canonical replay records.
		return n.haltOnConflict(raw)
	}
	return nil
}
