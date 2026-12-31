package node

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

type sourceState struct {
	parent              l1source.Anchor
	parentRoot, applied common.Hash
}

type verifiedSource struct {
	anchor       l1source.Anchor
	root, newest common.Hash
	beaconOnly   bool
}

func (n *workingState) verifySourceHistory(h *l1source.History, target common.Hash, halt func(*l1source.History) error) (verifiedSource, error) {
	if n.halted {
		return verifiedSource{}, consensus.ErrSafetyHalt
	}
	child, err := h.Successor(n.image.SourceAuthority(), n.source.parent)
	if n.tentative.published != nil || n.tentative.candidate != nil {
		if checked := n.tentative.compare(n.source.parent, child, h, err); errors.Is(checked, l1source.ErrFinalityConflict) {
			return verifiedSource{}, checked
		}
	}
	sameExecution := errors.Is(err, l1source.ErrNotSuccessor) && child.BeaconSlot > n.source.parent.BeaconSlot
	if sameExecution {
		// This observation can contradict a staged successor even though it cannot be published.
		err = nil
	} else if errors.Is(err, l1source.ErrNotSuccessor) && child.BeaconSlot < n.source.parent.BeaconSlot {
		err = n.checkOlderSource(child)
	} else if err != nil && !errors.Is(err, l1source.ErrFinalityConflict) && child.BeaconSlot > n.source.parent.BeaconSlot {
		if endpointErr := n.checkStagedEndpoint(child); endpointErr != nil {
			err = endpointErr
		}
	}
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return verifiedSource{}, halt(h)
	}
	if err != nil {
		return verifiedSource{}, err
	}
	if target != (common.Hash{}) {
		child, err = n.image.ResolveOrigin(child, target)
		if err != nil {
			return verifiedSource{}, err
		}
	}
	root, err := n.image.AnchorRoot(child)
	if err != nil {
		return verifiedSource{}, err
	}
	newest, err := n.preferredSource(root, child, h)
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return verifiedSource{}, halt(h)
	}
	return verifiedSource{child, root, newest, sameExecution}, err
}

// StageHistory independently verifies a pre-installation source observation.
func (n *Node) StageHistory(h *l1source.History) error {
	return n.stageHistory(h, common.Hash{})
}

// StageReplayHistory opens the exact source commitment of a recorded block.
// A precollected candidate may have used a different authentication version.
func (n *Node) StageReplayHistory(h *l1source.History, r *protocol.ReplayRecord) error {
	if err := n.image.Schedule.CheckProduction(r.BuildContext(), r.Attempt()); err != nil {
		return err
	}
	if r.BuildContext().PublicationPlan == n.source.parentRoot {
		return errors.New("unexpected History for inherited publication plan")
	}
	if err := n.stageHistory(h, r.BuildContext().PublicationPlan); err != nil {
		// The isolated replay may lack an observation retained by its owner.
		return &rejectedReplayHistory{r.Header.Height, h, err}
	}
	return nil
}

// CheckReplayHistory authenticates a supplied opening at an installed
// height. The current tip is not the parent of an overlapping UPDATE.
func (n *Node) CheckReplayHistory(ctx context.Context, h *l1source.History, r *protocol.ReplayRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return n.checkReplayHistory(h, r)
}

func (n *Node) checkReplayHistory(h *l1source.History, r *protocol.ReplayRecord) error {
	// Source succession only needs the authenticated Beacon and execution
	// endpoints. CL-only heights inherit the installed execution publication
	// even after the corresponding ledger state has been rotated away.
	p, err := n.History().InstalledPublication(r.Header.Height - 1)
	if err != nil {
		return err
	}
	if p == nil {
		return errors.New("missing installed parent publication")
	}
	plan := r.BuildContext().PublicationPlan
	if p.AnchorRoot == plan {
		return errors.New("unexpected History for inherited publication plan")
	}
	parent := l1source.Anchor{Finality: p.BeaconRoot, BeaconSlot: p.BeaconSlot, Execution: p.ExecutionHash, Number: p.ExecutionNumber}
	w := n.working()
	w.replayCursor = &replayCursor{source: sourceState{parent: parent, parentRoot: p.AnchorRoot}, verified: make(map[common.Hash]l1source.Anchor)}
	opened, err := w.verifySourceHistory(h, plan, n.haltSource)
	if err != nil {
		if n.halted {
			return err
		}
		// An independently finalized sibling can fail to open the
		// installed plan. Recheck the original UPDATE, including a
		// CL-only candidate that never became the published source.
		known, readErr := readSourceHistory(n.cl, parent, p.AnchorRoot, plan)
		if readErr != nil {
			return errors.Join(err, readErr)
		}
		prior := &observedInterval{parent: parent, history: &known}
		return errors.Join(err, n.confirmHistoryPair(prior, parent, h))
	}
	if opened.root != plan || opened.beaconOnly {
		return errors.New("History differs from installed publication plan")
	}
	return nil
}

func (n *Node) stageHistory(h *l1source.History, target common.Hash) error {
	source, err := n.working().verifySourceHistory(h, target, n.haltSource)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(h)
	if err != nil {
		return err
	}
	input, err := n.image.AnchorBytes(source.anchor)
	if err != nil {
		return err
	}
	if err := storage.StoreSource(n.cl, n.source.parentRoot, source.root, source.newest, input, raw); err != nil {
		return err
	}
	if source.beaconOnly {
		return l1source.ErrNotSuccessor
	}
	return nil
}

// A rejected forward observation may still contradict an authenticated staged endpoint.
func (n *workingState) checkStagedEndpoint(child l1source.Anchor) error {
	prior, exists, err := storage.LatestObservedSource(n.cl, n.source.parentRoot)
	if err != nil || !exists {
		return err
	}
	known, err := n.sourceHistory(prior)
	if err != nil {
		return err
	}
	_, err = known.CheckEndpoint(child)
	return err
}

// An old observation is not an UPDATE, but it can contradict a published
// interval. The first published endpoint at or after its slot covers that slot.
func (n *workingState) checkOlderSource(child l1source.Anchor) error {
	order, err := child.CompareFinalized(n.image.Anchor())
	if err != nil {
		return err
	}
	if order <= 0 {
		return l1source.ErrNotSuccessor
	}
	data, err := storage.PublishedSource(n.cl, child.BeaconSlot)
	if err != nil {
		return err
	}
	var published l1source.History
	if err := json.Unmarshal(data, &published); err != nil {
		return err
	}
	if !published.Contains(child) {
		return l1source.ErrFinalityConflict
	}
	return l1source.ErrNotSuccessor
}

// Compare finalized siblings proposed against the same published parent.
func (n *workingState) preferredSource(root common.Hash, child l1source.Anchor, h *l1source.History) (common.Hash, error) {
	prior, exists, err := storage.LatestObservedSource(n.cl, n.source.parentRoot)
	if err != nil || !exists {
		return root, err
	}
	if prior == root {
		return root, nil
	}
	old, err := n.observation(prior)
	if err != nil {
		return root, err
	}
	if child.BeaconSlot >= old.BeaconSlot {
		if !h.Contains(old) {
			return root, l1source.ErrFinalityConflict
		}
		return root, nil
	}
	later, err := n.sourceHistory(prior)
	if err != nil {
		return root, err
	}
	if !later.Contains(child) {
		return root, l1source.ErrFinalityConflict
	}
	return prior, nil
}

// Resolve the interval for this plan. A carried reference points to an
// authenticated interval starting before the current parent. Drop that prefix
// and let Successor verify the remaining links against the actual parent.
func (n *workingState) sourceHistory(root common.Hash) (l1source.History, error) {
	if source := n.replaySource; source != nil && source.root == root {
		return source.history, nil
	}
	var h l1source.History
	if n.l1Archive != nil {
		data, ok, err := n.l1Archive.Witness(n.source.parentRoot, root)
		if err != nil {
			return h, err
		}
		if ok {
			err = json.Unmarshal(data, &h)
			return h, err
		}
	}
	return readSourceHistory(n.cl, n.source.parent, n.source.parentRoot, root)
}

func readSourceHistory(cl ethdb.KeyValueReader, parent l1source.Anchor, root, child common.Hash) (l1source.History, error) {
	var h l1source.History
	data, carried, err := storage.ReadSourceHistory(cl, root, child)
	if err != nil {
		return h, err
	}
	if err = json.Unmarshal(data, &h); err != nil {
		return h, err
	}
	if carried {
		h = h.TrimAncestry(parent)
	}
	return h, nil
}

func (n *workingState) observation(root common.Hash) (l1source.Anchor, error) {
	if root == n.source.parentRoot {
		return n.source.parent, nil
	}
	if source := n.replaySource; source != nil && source.root == root {
		return source.anchor, nil
	}
	if a, ok := n.verified[root]; ok {
		return a, nil
	}
	witness, err := n.sourceHistory(root)
	if err != nil {
		return l1source.Anchor{}, err
	}
	a, err := witness.Successor(n.image.SourceAuthority(), n.source.parent)
	retained := errors.Is(err, l1source.ErrNotSuccessor) && a.BeaconSlot > n.source.parent.BeaconSlot
	if err != nil && !retained {
		return l1source.Anchor{}, err
	}
	a, err = n.image.ResolveOrigin(a, root)
	if err != nil {
		return l1source.Anchor{}, err
	}
	n.verified[root] = a
	return a, nil
}

func (n *workingState) planned(root common.Hash) (l1source.Anchor, error) {
	a, err := n.observation(root)
	if err == nil && root != n.source.parentRoot && a.Number == n.source.parent.Number {
		return l1source.Anchor{}, l1source.ErrNotSuccessor
	}
	return a, err
}

// A frozen Open may publish an earlier point on the already authenticated
// interval. Keep its remaining suffix as the reference for sibling checks
// and new attempts, atomically with publication of the new common head.
func (n *installer) carrySource(next transition, batch ethdb.Batch) error {
	if next.head.E == n.head.E || next.root == n.source.parentRoot {
		return nil
	}
	if n.l1Archive != nil {
		return storage.IndexPublishedReplaySource(batch, n.source.parentRoot, next.root, next.anchor.BeaconSlot)
	}
	return storage.IndexPublishedSource(n.cl, batch, n.source.parentRoot, next.root, next.anchor.BeaconSlot)
}

func (n *workingState) advance(t transition) {
	if c := t.effect.Block(); c != nil {
		n.source.applied = n.source.parentRoot
		n.frozen.OriginStorageRoot = c.OriginStorageRoot
		if n.source.parentRoot != t.root {
			clear(n.verified)
		}
		n.source.parent = t.anchor
		n.source.parentRoot = t.root
	}
	native := t.native
	n.parentHead, n.parentLedger = n.head, n.native
	n.head, n.native = t.head, &native
}

// SourceInput reads a node's source preimage, including a staged auction proposal.
func (n *Node) SourceInput(root common.Hash) ([]byte, error) {
	if n.l1Archive != nil && root != n.source.parentRoot {
		has, err := n.cl.Has(storage.SourceInputKey(root))
		if err != nil {
			return nil, err
		}
		if !has {
			a, err := n.working().planned(root)
			if err != nil {
				return nil, err
			}
			return n.image.AnchorBytes(a)
		}
	}
	return n.image.ReadAnchorInput(n.cl, root)
}

// PublicPlan returns both fixed-size SSZ inputs frozen in the signer's own durable intent. The
// signed parent BlockID identifies the first and PublicationPlan the second.
func (n *Node) PublicPlan(root common.Hash) ([]byte, error) {
	parent, err := n.SourceInput(n.source.parentRoot)
	if err != nil {
		return nil, err
	}
	candidate, err := n.SourceInput(root)
	if err != nil {
		return nil, err
	}
	return append(parent, candidate...), nil
}

// New attempts may select a newly authenticated successor. Recovery uses the stored Open.
func (n *Node) prepareBuild(ctx context.Context, clock consensus.Clock, s *rolesigner.Signer, beforeOpen func() error) (protocol.BuildContext, error) {
	root := n.source.parentRoot
	var proposed common.Hash
	var has bool
	var err error
	if n.l1Archive != nil {
		proposed, has, err = n.l1Archive.Select(root, time.Unix(int64(clock.Now()), 0), n.l1AnchorMaturity) // #nosec G115 -- local signing clock
	} else {
		proposed, has, err = storage.LatestObservedSource(n.cl, root)
	}
	if err != nil {
		return protocol.BuildContext{}, err
	}
	a := n.source.parent
	if has {
		observed, err := n.working().observation(proposed)
		if err != nil {
			return protocol.BuildContext{}, err
		}
		if observed.Number > a.Number {
			root, a = proposed, observed
		}
	}
	if err = s.Confirm(ctx, a); err != nil {
		return protocol.BuildContext{}, err
	}
	if n.l1Archive != nil && root != n.source.parentRoot {
		if seen, err := n.l1Archive.CandidateSeen(n.source.parentRoot, root); err == nil {
			now := time.Unix(int64(clock.Now()), 0) // #nosec G115 -- local signing clock
			telemetry.Log(ctx, slog.LevelInfo, "L1 UPDATE selected", "beacon_slot", a.BeaconSlot, "execution_number", a.Number,
				"candidate_age_seconds", now.Sub(seen).Seconds(), "candidate_maturity_seconds", n.l1AnchorMaturity.Seconds())
		}
	}
	if beforeOpen != nil {
		if err := beforeOpen(); err != nil {
			return protocol.BuildContext{}, err
		}
	}
	o, err := consensus.NewBuildContext(n.head, n.native.ValidatorKey, n.image, n.CurrentHeader(), n.source.parentRoot, clock.Now(), n.native.Execution.MaxCandidateBytes)
	if err != nil || root == n.source.parentRoot {
		return o, err
	}
	// Recheck the selected history under the rules of this Attempt before
	// signing. Keep the old root available to already signed attempts.
	h, err := n.working().sourceHistory(root)
	if err != nil {
		return protocol.BuildContext{}, err
	}
	child, err := h.Successor(n.image.SourceAuthority(), n.source.parent)
	if err != nil {
		return protocol.BuildContext{}, err
	}
	o.PublicationPlan, err = n.image.UpdateRoot(o, child)
	if err != nil || o.PublicationPlan == root {
		return o, err
	}
	raw, err := json.Marshal(&h)
	if err != nil {
		return protocol.BuildContext{}, err
	}
	if n.l1Archive != nil {
		seen, err := n.l1Archive.CandidateSeen(n.source.parentRoot, root)
		if err != nil {
			return protocol.BuildContext{}, err
		}
		return o, n.l1Archive.AcceptWitness(n.source.parent, n.source.parentRoot, o.PublicationPlan, raw, func(a l1source.Anchor) (common.Hash, error) { return n.image.UpdateRoot(o, a) }, seen)
	}
	child.AuthenticationVersion = common.Hash(n.image.Schedule.Rules(o.ProtocolVersion).AuthenticationVersion)
	input, err := n.image.AnchorBytes(child)
	if err != nil {
		return protocol.BuildContext{}, err
	}
	return o, storage.StoreSource(n.cl, n.source.parentRoot, o.PublicationPlan, o.PublicationPlan, input, raw)
}

func (n *Node) haltSource(h *l1source.History) error {
	raw, err := json.Marshal(h)
	if err != nil {
		n.markHalted()
		return errors.Join(consensus.ErrSafetyHalt, err)
	}
	return errors.Join(&sourceContradiction{incoming: h}, n.haltOnConflict(raw))
}

// SourceStatus distinguishes the CL-published anchor from the projection installed in EL.
type SourceStatus struct {
	Published, Applied                           common.Hash
	BeaconSlot, ExecutionNumber, L1ExecutionTime uint64
}

func (s sourceState) status() SourceStatus {
	return SourceStatus{s.parentRoot, s.applied, s.parent.BeaconSlot, s.parent.Number, s.parent.Time}
}

func (n *History) SourceStatus() SourceStatus { return n.publishedSource.status() }
func (n *Node) SourceStatus() SourceStatus    { return n.source.status() }

// OpenL1Archive attaches the rolling source namespace to the existing CL handle.
func (n *Node) OpenL1Archive(maturity time.Duration) *l1source.Archive {
	n.l1AnchorMaturity = maturity
	n.l1Archive = n.collection
	return n.l1Archive
}

// L1CollectionArchive opens the source namespace without attaching signing duties.
func (n *Node) L1CollectionArchive() *l1source.Archive {
	return n.collection
}

func (n *Node) PublishedL1Anchor() (l1source.Anchor, common.Hash) {
	return n.source.parent, n.source.parentRoot
}

func (n *Node) HaltL1Source(h *l1source.History) error {
	return n.haltSource(h)
}

// PublishedL1Coverage compares a delayed observation with an installed replay
// proof. A proof that starts above the observation supplies no coverage.
func (n *Node) PublishedL1Coverage(child l1source.Anchor) (bool, error) {
	raw, err := storage.PublishedSource(n.cl, child.BeaconSlot)
	if errors.Is(err, storage.ErrPublishedSourceMissing) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var h l1source.History
	if err = json.Unmarshal(raw, &h); err != nil {
		return false, err
	}
	return h.CheckCoveredEndpoint(child)
}

// HasL1Witness checks local rolling and durable Replay evidence for this interval.
func (n *Node) HasL1Witness(parent, target common.Hash) (bool, error) {
	if n.l1Archive != nil {
		has, err := n.l1Archive.HasWitness(parent, target)
		if err != nil || has {
			return has, err
		}
	}
	return storage.HasArchivedSourceHistory(n.cl, parent, target)
}

// OfferedL1Witness serves exact bytes without reading working consensus state.
func (n *Node) OfferedL1Witness(parent, target common.Hash) ([]byte, bool, error) {
	raw, ok, err := n.l1Archive.Witness(parent, target)
	if err != nil || ok {
		return raw, ok, err
	}
	key := storage.ReplaySourceKey(parent, target)
	has, err := n.cl.Has(key)
	if err != nil || !has {
		return nil, false, err
	}
	raw, err = n.cl.Get(key)
	return raw, err == nil, err
}

func (n *Node) pinL1Source(open protocol.Open) error {
	if n.l1Archive == nil {
		return nil
	}
	parent, target := n.source.parentRoot, open.PublicationPlan
	if parent == target {
		return n.l1Archive.Pin(open.Height, open.Attempt, common.Hash{}, parent, target)
	}
	id, err := open.AuctionID()
	if err != nil {
		return err
	}
	archived, err := storage.HasArchivedSourceHistory(n.cl, parent, target)
	if err != nil {
		return err
	}
	if archived {
		// Replay already owns the bytes through collection expiry.
		target = parent
	}
	return n.l1Archive.Pin(open.Height, open.Attempt, id, parent, target)
}

// The zero scope identifies a height-wide Result pin. It is never used
// for Open or Bid intents.
func (n *Node) pinValidatorSource(c protocol.BuildContext) error {
	if n.l1Archive == nil {
		return nil
	}
	root, err := protocol.HashTreeRoot(&c)
	if err != nil {
		return err
	}
	return n.l1Archive.Pin(c.Height, 0, root, n.source.parentRoot, c.PublicationPlan)
}
