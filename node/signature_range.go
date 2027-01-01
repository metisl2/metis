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
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/publication"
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
	Record          protocol.ReplayRecord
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
	// Recomputed from the local release when an intent is reopened.
	canSign bool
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
	if err != nil || ref.ID != id || a.Kind != protocol.SignatureRangeProof {
		return nil, errors.New("retained proof identity mismatch")
	}
	j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil || j.NetworkInstanceID != n.image.NetworkInstanceID() || j.StartHeight != ref.Start || j.EndHeight != ref.End || h < ref.Start || h > ref.End || ref.End > n.head.H {
		return nil, errors.New("signature proof outside advertised interval")
	}
	return &a, nil
}

// InstallSignatureRange requires the coordinator and a caller that has checked
// live signer obligations. load supplies missing suffixes and any snapshot prefix
// that must be reconstructed from Genesis.
func (n *Node) InstallSignatureRange(ctx context.Context, v protocol.SignatureProofVerifier, a *protocol.ProofArtifact, load func(uint64) (EvidenceHeight, error)) error {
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
	return n.installEvidenceRange(ctx, j, id, a, v, nil, load, false)
}

type finalitySource func(protocol.FinalizedRange) (*publication.NativeOpening, error)

// SetFinalitySource connects the local settlement index at startup. The
// opening is checked independently and copied into the CL installation.
func (n *Node) SetFinalitySource(source finalitySource) { n.opening = source }

// FinalityVerifier authenticates a single record and the approval for its
// first height. The return value states whether signers can also rely on it.
type FinalityVerifier func(*publication.NativeOpening, *genesis.Image, common.Hash, protocol.FinalizedRange, da.BatchManifest) (bool, error)

func (c *Coordinator) verifyFinality(image *genesis.Image, f *finalizedRangeEvidence) (bool, error) {
	verify := c.VerifyFinality
	if verify == nil {
		verify = (*publication.NativeOpening).VerifyReplay
	}
	return verify(f.Opening, image, f.Route, f.Record, f.Manifests.First())
}

// finalizedRangeEvidence certifies the heights of one finalized settlement by
// its Accepted record and the manifests of the Batches it accepted.
type finalizedRangeEvidence struct {
	Opening   *publication.NativeOpening
	Route     common.Hash
	Record    protocol.FinalizedRange
	Manifests da.SettledManifests
}

// readFinalizedCertificate checks the stored identity, ordered commitments
// and endpoint. Each use still authenticates the L1 opening and the authority
// it requires for observation, replay or release.
func readFinalizedCertificate(db ethdb.KeyValueReader, network, id common.Hash) (finalizedRangeEvidence, error) {
	var f finalizedRangeEvidence
	raw, err := storage.ReadRequired(db, finalityEvidenceKey(id))
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return f, err
	}
	return f, f.checkIdentity(network, id)
}

func (f *finalizedRangeEvidence) checkIdentity(network, id common.Hash) error {
	if err := f.Manifests.Check(); err != nil {
		return err
	}
	commitment, err := f.Manifests.ID()
	if err != nil || commitment != f.Record.BatchCommitment {
		return errors.Join(err, errors.New("manifests differ from the Accepted record"))
	}
	last := f.Manifests.Last()
	if id == (common.Hash{}) || f.Record.ID != id || f.Record.RegisteredID == (common.Hash{}) ||
		f.Route == (common.Hash{}) || f.Record.Outbox == nil || last.NetworkInstanceID != network ||
		f.Record.Head.H != last.EndHeight || f.Record.Head.BlockID != last.LastBlockID {
		return errors.New("retained finalized evidence mismatch")
	}
	return nil
}

func (f *finalizedRangeEvidence) journal(schedule protocol.Schedule) (protocol.SignaturePublicValues, error) {
	s := f.Manifests
	first, last := s.First(), s.Last()
	if f.Record.Head.H != last.EndHeight || f.Record.Head.BlockID != last.LastBlockID {
		return protocol.SignaturePublicValues{}, errors.New("finalized journal endpoint mismatch")
	}
	source := schedule.VersionAt(first.StartExecutionTime)
	if source != schedule.VersionAt(last.EndExecutionTime) {
		return protocol.SignaturePublicValues{}, errors.New("settlement crosses an upgrade")
	}
	// The journal spans the settlement. Only one manifest has a list commitment
	// for all of it; several are each compared with their own heights instead.
	j := protocol.SignaturePublicValues{
		StartHeight:       first.StartHeight,
		EndHeight:         last.EndHeight,
		ParentBlockID:     first.ParentBlockID,
		LastBlockID:       last.LastBlockID,
		NetworkInstanceID: first.NetworkInstanceID,
		ProtocolVersion:   source,
	}
	if len(s) == 1 {
		j.AuthListCommitment = first.AuthListCommitment
	}

	return j, nil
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

// FinalizedArchiveCandidate checks local availability before downloading a
// Manifest. Installation independently binds both endpoints to local history.
func (n *History) FinalizedArchiveCandidate(r protocol.HistoryEvidenceRange) *protocol.FinalizedRange {
	_, end := availableEndpoints(n.settlement.facts(), r)
	return end
}

func availableEndpoints(view *protocol.SettlementFacts, span protocol.HistoryEvidenceRange) (parent, end *protocol.FinalizedRange) {
	if view == nil || span.Start == 0 {
		return nil, nil
	}
	for i := range view.FinalizedRecords {
		r := &view.FinalizedRecords[i]
		if r.Outbox == nil {
			continue
		}
		if r.Head.H == span.Start-1 {
			parent = r
		}
		if r.Head.H == span.End && r.BatchCommitment == span.ID && r.RegisteredID != (common.Hash{}) {
			end = r
		}
	}
	if span.Start > 1 && parent == nil {
		return nil, nil
	}
	return parent, end
}

func (n *History) FinalizedManifest(id common.Hash) ([]byte, error) {
	raw, err := n.cl.Get(finalizedManifestKey(id))
	if err != nil {
		return nil, err
	}
	manifests, err := da.DecodeSettledManifests(raw)
	if err != nil {
		return nil, err
	}
	got, err := manifests.ID()
	if err != nil || got != id || manifests.First().NetworkInstanceID != n.image.NetworkInstanceID() {
		return nil, errors.Join(err, errors.New("finalized manifest differs from request"))
	}
	return raw, nil
}

// CheckFinalizedDownload rejects ranges the local release cannot use before
// fetching any Witness. Installation reopens the current local facts and
// authenticates the full range independently under the coordinator.
func (n *Node) CheckFinalizedDownload(f protocol.FinalizedRange, first da.BatchManifest, signing bool) error {
	if n.coordinator.VerifyFinality != nil {
		// An external verifier owns its own release policy.
		return nil
	}
	if n.opening == nil {
		return publication.ErrSignatureAuthPending
	}
	o, err := n.opening(f)
	if err != nil {
		return err
	}
	canSign, err := o.CheckReplayPolicy(n.image, f, first)
	return requireReplayApproval(signing, canSign, err)
}

var errObserverOnly = errors.New("historical program lacks signer approval")

func requireReplayApproval(signing, canSign bool, err error) error {
	if err == nil && signing && !canSign {
		return fmt.Errorf("%w: %w", publication.ErrSignatureAuthPending, errObserverOnly)
	}
	return err
}

// InstallFinalizedRange authenticates the forwarded manifests of one settlement
// using the locally verified Accepted identity, which commits to all of them.
// Its parent and successor include the Outbox.
// Signing nodes require the historical signer permission before advancing.
func (n *Node) InstallFinalizedRange(ctx context.Context, s da.SettledManifests, load func(uint64) (EvidenceHeight, error), signing bool) error {
	return n.installFinalizedRange(ctx, s, load, nil, signing)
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
	if !view.deferHistory() && ref == (protocol.HistoryEvidenceRange{Start: first.StartHeight, End: last.EndHeight, ID: id}) {
		return func() error { return n.InstallFinalizedRange(ctx, s, nil, false) }, nil
	}
	records := view.WithContext(ctx).Records()
	for _, m := range s {
		derived, err := da.SummarizeReplayRange(m.StartHeight, m.EndHeight, func(h uint64) (protocol.ReplayRecord, error) {
			if err := ctx.Err(); err != nil {
				return protocol.ReplayRecord{}, err
			}
			r, err := records.InstalledReplay(h)
			if err == nil {
				err = view.checkRangeKeys(&EvidenceHeight{Record: r}, nil)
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
	return func() error { return n.installFinalizedRange(ctx, s, nil, view, false) }, nil
}
func (n *Node) installFinalizedRange(ctx context.Context, s da.SettledManifests, load func(uint64) (EvidenceHeight, error), matched *History, signing bool) error {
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
	if retained, err := n.hasFinalizedCertificate(s, id, end, view.Instance); err != nil || retained {
		return err
	}
	final := &finalizedRangeEvidence{Route: view.Instance, Record: *end, Manifests: s}
	if n.opening != nil {
		final.Opening, err = n.opening(*end)
		if err != nil {
			return err
		}
	}
	j, err := final.journal(n.image.Schedule)
	if err != nil {
		return err
	}
	first, last := s.First(), s.Last()
	if matched != nil {
		canSign, err := n.coordinator.verifyFinality(n.image, final)
		if err != nil {
			return err
		}
		if matched.cl != n.cl || last.EndHeight > n.head.H || first.NetworkInstanceID != n.image.NetworkInstanceID() || last.LastBlockID != end.Head.BlockID {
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
		return n.commitEvidenceRange(ctx, j, nil, rangeInstallIntent{Parent: n.head, Artifact: end.ID, Finalized: final, canSign: canSign}, nil)
	}
	return n.installEvidenceRange(ctx, j, end.ID, nil, nil, final, load, signing)
}

// finalizedEndpoints finds the Accepted record that commits to the manifests
// and ends where they end, and requires their parent to be an authenticated
// endpoint too. The endpoints between the manifests have no record.
func (n *Node) finalizedEndpoints(view *protocol.SettlementFacts, s da.SettledManifests, id common.Hash) (*protocol.FinalizedRange, error) {
	m := s.Span()
	parent, end := availableEndpoints(view, protocol.HistoryEvidenceRange{Start: m.StartHeight, End: m.EndHeight, ID: id})
	if end == nil {
		return nil, errors.New("finalized settlement range lacks authenticated endpoints")
	}
	if m.StartHeight > 1 {
		installed, err := n.Records().InstalledHeadAt(parent.Head.H)
		if err != nil {
			return nil, err
		}
		outbox, err := n.InstalledOutbox(installed)
		if err != nil {
			return nil, err
		}
		if parent.Head.BlockID != m.ParentBlockID || installed.BlockAnchor() != parent.Head || outbox != *parent.Outbox {
			return nil, errors.New("finalized settlement parent differs from installed history")
		}
	}
	return end, nil
}

func (n *Node) hasFinalizedCertificate(s da.SettledManifests, id common.Hash, end *protocol.FinalizedRange, route common.Hash) (bool, error) {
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
		prior, err := readFinalizedCertificate(n.cl, n.image.NetworkInstanceID(), end.ID)
		if err != nil {
			return false, err
		}
		if prior.Route != route ||
			!prior.Manifests.Equal(s) ||
			*prior.Record.Outbox != outbox ||
			installed.BlockAnchor() != prior.Record.Head {
			return false, errors.New("retained certificate differs from finalized view")
		}
		_, err = n.coordinator.verifyFinality(n.image, &prior)
		return err == nil, err
	}
	return false, nil
}

func (n *Node) installEvidenceRange(ctx context.Context, j protocol.SignaturePublicValues, id common.Hash, a *protocol.ProofArtifact, v protocol.SignatureProofVerifier, final *finalizedRangeEvidence, load func(uint64) (EvidenceHeight, error), signing bool) error {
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
		return n.confirmRecoveryFailure(err)
	}
	if err := checkEvidenceSummaries(j, final, summaries); err != nil {
		return err
	}
	// Consult the release only after the last peer-controlled row has
	// been bound and before using this range for a conflict or a commit.
	if final != nil {
		intent.canSign, err = n.coordinator.verifyFinality(n.image, final)
		if err := requireReplayApproval(signing, intent.canSign, err); err != nil {
			return err
		}
	} else if err := v.Verify(ctx, j, a); err != nil {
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
	step, err := n.evidenceStep(n.head.H + 1)
	if err != nil {
		return err
	}
	var r protocol.ReplayRecord
	if err = protocol.UnmarshalSSZ(&r, step.Record); err != nil {
		return err
	}
	if installed, auction := r.Auction(); auction && (observed == nil || !consensus.ConflictsWithResult(observed, installed.Open, installed.Selection, installed.Decision.DecisionWindowStart)) &&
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
func summarizeSpans(j protocol.SignaturePublicValues, spans [][2]uint64, replay func(uint64) (protocol.ReplayRecord, error), schedule protocol.Schedule) ([]da.BatchManifest, error) {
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
	replay := func(h uint64) (protocol.ReplayRecord, error) {
		var input EvidenceHeight
		if err := ctx.Err(); err != nil {
			return input.Record, err
		}
		if h > base && h <= n.head.H {
			input.Record, err = n.Records().InstalledReplay(h)
			if err != nil {
				return input.Record, err
			}
			return input.Record, n.checkRangeKeys(&input, keys)
		}
		input, err = load(h)
		if err != nil {
			return input.Record, err
		}
		if err := n.checkRangeKeys(&input, keys); err != nil {
			return input.Record, err
		}
		if h <= base {
			prefix, _, err = n.AdvanceProvenArchiveCursor(ctx, prefix, &input.Record, storage.ReplayBundle{Source: input.Source, Witness: input.Witness})
			if err == nil && h == base {
				prefix, err = n.ResumeAfterSnapshot(prefix, n.CurrentArchiveCursor())
				work.tentative = prefix.sources
			}
			return input.Record, err
		}
		parent := work.source.parent.BeaconSlot
		step, err := work.preflightReplay(ctx, &input, &outbox, n.haltSource)
		if err != nil {
			return input.Record, err
		}
		if err := n.stageEvidenceStep(intent, step); err != nil {
			return input.Record, err
		}
		if work.replaySource != nil && work.source.parent.BeaconSlot > parent {
			work.tentative.indexPublished(func() ([]byte, error) {
				row, err := readEvidenceStep(n.cl, h)
				return row.Source, err
			})
		}
		return input.Record, nil
	}
	return summarizeSpans(j, spans, replay, n.image.Schedule)
}

func (n *Node) stageEvidenceStep(intent *rangeInstallIntent, step rangeStep) error {
	encoded, err := json.Marshal(step)
	if err != nil {
		return err
	}
	if err := n.cl.Put(rangeStepKey(step.Head.H), encoded); err != nil {
		return err
	}
	intent.StagedThrough = step.Head.H
	return nil
}

func (n *installer) evidenceStep(height uint64) (rangeStep, error) {
	return readEvidenceStep(n.cl, height)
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

func (n *History) checkRangeKeys(input *EvidenceHeight, keys map[protocol.Hash]protocol.SigningKey) error {
	r := &input.Record
	if protocol.CommitResult(r.Header.Kind) == protocol.Normal {
		if err := n.image.Schedule.CheckProduction(r.BuildContext(), r.Attempt()); err != nil {
			return err
		}
		obs, err := r.KeyRevealAuthStatements()
		if err != nil {
			return err
		}
		// A cached preimage proves availability only. All NORMAL reveals,
		// including business rejections, require eligibility at inclusion.
		enrollment := n.image.Schedule.Rules(r.BuildContext().ProtocolVersion).Enrollment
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
			k, available := input.Keys[ref.KeyID]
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

func (work *workingState) preflightReplay(ctx context.Context, input *EvidenceHeight, outbox *protocol.OutboxCheckpoint, halt func(*l1source.History) error) (rangeStep, error) {
	r := &input.Record
	work.replaySource = nil
	if err := work.prepareReplaySource(input.Source, r.BuildContext().PublicationPlan, halt); err != nil {
		return rangeStep{}, err
	}
	anchor, err := work.planned(r.BuildContext().PublicationPlan)
	if err != nil {
		return rangeStep{}, err
	}
	next, err := work.round().ReplayProofWitness(ctx, r, input.Witness, func(disk ethdb.Database) core.ChainContext {
		return executionHeaders{work.head, work.config, disk, work.image.Execution.Number}
	})
	if err != nil {
		return rangeStep{}, fmt.Errorf("signature witness H%d: %w", r.Header.Height, err)
	}
	raw, err := protocol.MarshalSSZ(r)
	if err != nil {
		return rangeStep{}, err
	}

	if src := work.replaySource; src != nil {
		work.tentative.advance(work.source.parent, anchor, &src.history, next.Head.E != work.head.E)
	}
	if next.Head.E != work.head.E {
		*outbox = next.Outbox
		work.source.applied = work.source.parentRoot
		work.source.parent, work.source.parentRoot = anchor, r.BuildContext().PublicationPlan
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
			end, err := n.evidenceStep(h.H)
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
		encoded, err := final.Manifests.ABIEncode()
		if err != nil {
			return err
		}
		if err := rows.Put(finalizedManifestKey(final.Record.BatchCommitment), encoded); err != nil {
			return err
		}
		encoded, err = json.Marshal(final)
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
		if err := n.indexRangeCoverage(rows, j, &intent); err != nil {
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
	n.authentication.invalidate()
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

const finalizedEndpointPrefix = "finalized-endpoint/"

// A locator for complete endpoints, including certificates attached to
// originally signed records. It does not authenticate an ID.
func finalizedEndpointKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(finalizedEndpointPrefix), h)
}

func finalizedCoverageKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte("finalized-coverage/"), h)
}

func (n *Node) indexRangeCoverage(batch ethdb.Batch, j protocol.SignaturePublicValues, intent *rangeInstallIntent) error {
	key := signatureCoverageKey
	id := intent.Artifact
	if intent.Finalized != nil {
		id = intent.Finalized.Record.BatchCommitment
		key = finalizedCoverageKey
		if err := batch.Put(finalizedEndpointKey(j.EndHeight), intent.Artifact[:]); err != nil {
			return err
		}
	}
	ref := protocol.HistoryEvidenceRange{Start: j.StartHeight, End: j.EndHeight, ID: id}
	raw, err := protocol.MarshalSSZ(&ref)
	if err != nil {
		return err
	}
	for h := j.StartHeight; ; h++ {
		if h <= intent.Parent.H {
			if err := n.bindReplayReference(batch, h, intent); err != nil {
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

// Bind each kind of evidence to the same installed unsigned input. Approval
// can change after installation, so neither kind supersedes the other.
// A native signature retains its own custody until explicit release.
func (n *Node) bindReplayReference(batch ethdb.Batch, h uint64, intent *rangeInstallIntent) error {
	key := storage.SignatureReplayKey(h)
	if intent.Finalized != nil {
		key = storage.FinalizedReplayKey(h)
	}
	for _, source := range [][]byte{storage.SignatureReplayKey(h), storage.FinalizedReplayKey(h)} {
		has, err := n.cl.Has(source)
		if err != nil {
			return err
		}
		if !has {
			continue
		}
		_, digest, err := storage.ReadRangeReference(n.cl, source)
		if err != nil {
			return errors.Join(err, errors.New("invalid installed proof reference"))
		}
		return batch.Put(key, append(intent.Artifact.Bytes(), digest[:]...))
	}
	accepted := storage.AuthenticatedReplayKey(h)
	if has, err := n.cl.Has(accepted); err != nil || !has {
		return err
	}
	digest, err := n.cl.Get(accepted)
	if err != nil || len(digest) != common.HashLength {
		return errors.Join(err, errors.New("invalid Accepted replay identity"))
	}
	return batch.Put(key, append(intent.Artifact.Bytes(), digest...))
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
	var collect func(*protocol.ReplayRecord, transition)
	if metrics != nil {
		collect = func(r *protocol.ReplayRecord, next transition) {
			samples = append(samples, sampleProduction(r, work.native, next, work.frozen.Escrow, work.source.parentRoot))
		}
	}
	// All committed and pending rows were just bound to this artifact.
	*work.rangeCache(intent.Finalized != nil) = retainedRange{id: intent.Artifact, start: j.StartHeight, end: j.EndHeight, signing: intent.canSign}
	if err := work.restoreRangeProgress(ctx, j.EndHeight, collect); err != nil {
		return err
	}
	for work.head.H < intent.StagedThrough {
		step, err := work.evidenceStep(work.head.H + 1)
		if err != nil {
			return err
		}
		if err := work.commitReplayStep(ctx, step, &intent, collect, n.haltSource); err != nil {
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
	batch := n.cl.NewBatch()
	defer batch.Close()
	if err := n.indexRangeCoverage(batch, j, &intent); err != nil {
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
	n.authentication.invalidate()
	n.installedState, n.source, n.frozen, n.verified = work.installedState, work.source, work.frozen, work.verified
	if err := n.publishAdvance(); err != nil {
		return err
	}
	for _, sample := range samples {
		sample.publish(ctx, metrics)
	}
	return nil
}

func (work *installer) restoreRangeProgress(ctx context.Context, end uint64, collect func(*protocol.ReplayRecord, transition)) error {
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

func (work *installer) commitReplayStep(ctx context.Context, step rangeStep, intent *rangeInstallIntent, collect func(*protocol.ReplayRecord, transition), halt func(*l1source.History) error) error {
	if root := work.durablePathRoot(); root != work.head.ExecutionRoot {
		if root != step.Head.ExecutionRoot {
			return errors.New("unexpected pending signature path root")
		}
		if err := storage.WaitPathHistory(ctx, work.trie); err != nil {
			return err
		}
	}
	var r protocol.ReplayRecord
	if err := protocol.UnmarshalSSZ(&r, step.Record); err != nil {
		return err
	}
	view := work.working()
	view.replaySource = nil
	if err := view.prepareReplaySource(step.Source, r.BuildContext().PublicationPlan, halt); err != nil {
		return err
	}
	next, err := view.verifyAcceptedReplay(ctx, &r)
	if err != nil {
		return err
	}
	if next.head != step.Head {
		return errors.New("stateful signature replay differs from witness")
	}
	if err := work.installExecution(next); err != nil {
		return err
	}
	if err := work.archiveTransition(next, r.BuildContext().PublicationPlan, &r, nil, intent); err != nil {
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
		collect(&r, next)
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
	if f := intent.Finalized; f != nil {
		if err := f.checkIdentity(n.image.NetworkInstanceID(), intent.Artifact); err != nil {
			return errors.Join(err, errors.New("invalid pending finalized range"))
		}
		if intent.canSign, err = n.coordinator.verifyFinality(n.image, f); err != nil {
			return err
		}
		end, err := n.evidenceStep(intent.StagedThrough)
		if err != nil || f.Record.Outbox == nil || end.Head.BlockAnchor() != f.Record.Head || end.Outbox != *f.Record.Outbox {
			return errors.Join(err, errors.New("pending range differs from authenticated post-anchor"))
		}
		j, err := f.journal(n.image.Schedule)
		if err != nil {
			return err
		}
		if err := n.working().checkReplayBindings(j, f, &intent); err != nil {
			return err
		}
		return n.finishEvidenceRange(ctx, intent, j)
	}
	j, err := n.working().proofJournal(intent.Artifact)
	if err != nil {
		return err
	}
	if err := n.working().checkReplayBindings(j, nil, &intent); err != nil {
		return err
	}
	return n.finishEvidenceRange(ctx, intent, j)
}

// PrepareSignatureConflict authenticates the complete offered statement before
// comparing its Result obligations to roles in jointly installed history.
// Invoke the returned confirmation under the coordinator before publishing
// a halt and revoking any live route. A changed generation or extended
// overlap requests a retry outside the lock.
func (n *Node) PrepareSignatureConflict(ctx context.Context, v protocol.SignatureProofVerifier, a *protocol.ProofArtifact, records []protocol.ReplayRecord) (func() (retry bool, err error), error) {
	view := n.History()
	if view.Halted() {
		return nil, consensus.ErrSafetyHalt
	}
	if err := view.verifyConflictOffer(ctx, v, a, records); err != nil {
		return nil, err
	}
	// A height may have been installed while the peer proof was verified.
	view = n.History().WithContext(ctx)
	generation := view.authentication.generation()
	prior, err := view.conflictingResult(ctx, records)
	if err != nil {
		return nil, err
	}
	var raw []byte
	if prior.Height != 0 {
		raw, err = encodeSignatureConflict(prior.Height, a, records)
		if err != nil {
			return nil, err
		}
	}
	end := records[len(records)-1].Header.Height
	return func() (bool, error) {
		if n.halted {
			return false, consensus.ErrSafetyHalt
		}
		if n.installedBackend != view.installedBackend || n.authentication.generation() != generation {
			return true, nil
		}
		if prior.Height == 0 {
			return min(end, n.head.H) > view.head.H, nil
		}
		// The authenticated Validator obligation belongs to this exact
		// header. Recheck its installed identity without opening a range.
		if _, err := n.rawRecords().HeadAt(prior); err != nil {
			return false, err
		}
		return false, n.haltOnConflict(raw)
	}, nil
}

func (view *History) verifyConflictOffer(ctx context.Context, v protocol.SignatureProofVerifier, a *protocol.ProofArtifact, records []protocol.ReplayRecord) error {
	if a == nil || v == nil || a.Kind != protocol.SignatureRangeProof || len(records) == 0 {
		return errors.New("missing signature evidence")
	}
	j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil {
		return err
	}
	source := view.image.Schedule.VersionAt(records[0].BuildContext().ExecutionTime)
	if j.NetworkInstanceID != view.image.NetworkInstanceID() || j.ProtocolVersion != source || j.StartHeight == 0 || j.EndHeight < j.StartHeight || j.EndHeight-j.StartHeight != uint64(len(records))-1 {
		return errors.New("different network, version or interval")
	}
	derived, err := da.SummarizeReplayRange(j.StartHeight, j.EndHeight, func(h uint64) (protocol.ReplayRecord, error) { return records[h-j.StartHeight], ctx.Err() }, view.image.Schedule)
	if err != nil || derived.NetworkInstanceID != j.NetworkInstanceID || derived.ParentBlockID != j.ParentBlockID || derived.LastBlockID != j.LastBlockID || derived.AuthListCommitment != j.AuthListCommitment {
		return errors.Join(err, errors.New("conflict evidence differs from statement"))
	}
	return v.Verify(ctx, j, a)
}

func (view *History) conflictingResult(ctx context.Context, records []protocol.ReplayRecord) (protocol.ResultHeader, error) {
	first := view.Records().FirstRecord()
	var unavailable error
	for i := range records {
		if err := ctx.Err(); err != nil {
			return protocol.ResultHeader{}, err
		}
		r := &records[i]
		h := r.Header.Height
		if first == 0 || h < first || h > view.head.H {
			continue
		}
		prior, validator, err := view.validatorResult(h)
		if err != nil {
			// A missing approval for this height does not dismiss a conflict
			// at a different, independently authenticated height.
			if unavailable == nil {
				unavailable = err
			}
			continue
		}
		if prior == r.Header || validator != r.BuildContext().ValidatorKeyID {
			continue
		}
		return prior, nil
	}
	return protocol.ResultHeader{}, unavailable
}

func encodeSignatureConflict(h uint64, a *protocol.ProofArtifact, records []protocol.ReplayRecord) ([]byte, error) {
	encoded := make([][]byte, len(records))
	for k := range records {
		var err error
		encoded[k], err = protocol.MarshalSSZ(&records[k])
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(struct {
		Height   uint64
		Artifact *protocol.ProofArtifact
		Records  [][]byte
	}{h, a, encoded})
}
