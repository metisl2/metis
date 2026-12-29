package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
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

// A new UPDATE can change the authentication version. ResolveOrigin cannot
// distinguish an unknown rule from an incorrect Plan by its root alone.
func (n *workingState) resolveReplayOrigin(child l1source.Anchor, build replayPlan) (l1source.Anchor, error) {
	if err := n.image.Schedule.CheckProduction(build.BuildContext, build.attempt); err != nil {
		return l1source.Anchor{}, err
	}
	return n.image.ResolveOrigin(child, build.PublicationPlan)
}

func (n *workingState) verifySourceHistory(h *l1source.History, build *replayPlan, halt sourceHalt) (verifiedSource, error) {
	if n.halted {
		return verifiedSource{}, consensus.ErrSafetyHalt
	}
	child, prior, err := n.tentative.successor(n.image.SourceAuthority(), n.source.parent, h)
	sameExecution := errors.Is(err, l1source.ErrNotSuccessor) && child.BeaconSlot > n.source.parent.BeaconSlot
	if sameExecution {
		// This observation can contradict a staged successor even though it cannot be published.
		err = nil
	} else if errors.Is(err, l1source.ErrNotSuccessor) && child.BeaconSlot < n.source.parent.BeaconSlot {
		err = n.checkOlderSource(child)
	} else if err != nil && !errors.Is(err, l1source.ErrFinalityConflict) && child.BeaconSlot > n.source.parent.BeaconSlot {
		if endpointErr := n.checkSourceObservation(child, nil, 0); endpointErr != nil {
			err = endpointErr
		}
	}
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return verifiedSource{}, halt(prior, h)
	}
	if err != nil {
		return verifiedSource{}, err
	}
	// Compare the authenticated observation even if its origin cannot open
	// the requested Plan. A different Plan alone is not a conflict.
	var originErr error
	if build != nil {
		var resolved l1source.Anchor
		resolved, originErr = n.resolveReplayOrigin(child, *build)
		if originErr == nil {
			child = resolved
		}
	}
	root, err := n.image.AnchorRoot(child)
	if err != nil {
		return verifiedSource{}, err
	}
	newest, err := n.preferredSource(root, child, h)
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return verifiedSource{}, halt(nil, h)
	}
	if originErr != nil {
		return verifiedSource{}, errors.Join(originErr, err)
	}
	return verifiedSource{child, root, newest, sameExecution}, err
}

// StageHistory independently verifies a pre-installation source observation.
func (n *Node) StageHistory(h *l1source.History) error {
	return n.stageHistory(h, nil)
}

// StageReplayHistory opens the exact source commitment of a recorded block.
// A precollected candidate may have used a different authentication version.
func (n *Node) StageReplayHistory(h *l1source.History, r *protocol.PublicReplay) error {
	if update, _ := r.Publication(n.source.parentRoot); !update {
		if h != nil {
			return errors.New("unexpected History for INHERIT")
		}
		return nil
	}
	if h == nil {
		return storage.ErrPublishedSourceMissing
	}
	build := provenPlan(r)
	return n.stageHistory(h, &build)
}

// RestoreHistoryCoverage installs only a verified historical source. It grants
// neither online record authentication nor a new candidate for the current Open.
func (n *Node) RestoreHistoryCoverage(height uint64, proof *l1source.History) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	if err := n.checkSourceArchiveActive(); err != nil {
		return err
	}
	if proof == nil {
		return storage.ErrPublishedSourceMissing
	}
	record, err := n.Records().InstalledPublicReplay(height)
	if err != nil {
		return err
	}
	if err = storage.CheckInstalledReplay(n.cl, record); err != nil {
		return err
	}
	if err = n.ObserveReplayHistory(&record, proof); err != nil {
		return err
	}
	build := record.Body().BuildContext()
	parent, err := n.PublicationRoot(build.Parent)
	if err != nil {
		return err
	}
	slot := proof.Evidence.Light.Data.Finalized.Beacon.Slot
	plan := build.PublicationPlan
	key := storage.ReplaySourceKey(parent, plan)
	ref := storage.ArchiveSourceKey(height)
	linked, err := n.cl.Has(ref)
	if err != nil {
		return err
	}
	if linked {
		stored, err := n.cl.Get(ref)
		if err != nil || !bytes.Equal(stored, key) {
			return errors.Join(err, errors.New("inconsistent installed source association"))
		}
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	if have, err := n.cl.Has(key); err != nil {
		return err
	} else if have {
		// A different native witness may already serve a sibling retry.
		if err := n.ValidateReplayHistory(&record, nil); err != nil || linked {
			return err
		}
	} else {
		if linked {
			return storage.ErrPublishedSourceMissing
		}
		raw, err := json.Marshal(proof)
		if err != nil || len(raw) > storage.ReplaySourceLimit {
			return errors.Join(err, errors.New("invalid native source length"))
		}
		if err = rows.Put(key, raw); err != nil {
			return err
		}
	}
	if err = storage.LinkReplaySource(rows, height, parent, plan); err != nil {
		return err
	}
	if protocol.CommitResult(record.Header().Kind) == protocol.Normal {
		if err = storage.IndexPublishedReplaySource(rows, parent, plan, slot); err != nil {
			return err
		}
	}
	if err = rows.Write(); err != nil {
		return err
	}
	return n.cl.SyncKeyValue()
}

func (n *Node) stageHistory(h *l1source.History, build *replayPlan) error {
	source, err := n.working().verifySourceHistory(h, build, n.HaltL1Source)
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

// A historical UPDATE can supply an endpoint ahead of today's Published.
// Check the current candidates too, even if its own ancestry is incomplete.
func (n *workingState) checkSourceObservation(child l1source.Anchor, path *l1source.History, parentSlot uint64) error {
	if _, err := n.replayCoverage(child, path, parentSlot); err != nil || child.BeaconSlot <= n.source.parent.BeaconSlot {
		return err
	}
	compare := func(known *l1source.History) error {
		// Only use incoming ancestry when it spans the candidate interval.
		if path != nil && parentSlot <= n.source.parent.BeaconSlot {
			_, err := path.CompareInterval(known)
			return err
		}
		_, err := known.CheckEndpoint(child)
		return err
	}
	// The rolling archive may predate this offline workspace. Reopen it
	// even when no online collector is attached to this replay cursor.
	rolling, err := l1source.LatestWitness(n.cl, n.image.SourceAuthority(), n.source.parent, n.source.parentRoot, common.Hash{})
	if err != nil {
		return err
	}
	if rolling != nil {
		if err := compare(rolling); err != nil {
			return err
		}
	}
	prior, exists, err := storage.LatestObservedSource(n.cl, n.source.parentRoot)
	if err != nil || !exists {
		return err
	}
	known, _, err := n.verifyObservation(prior)
	if err != nil {
		return err
	}
	return compare(&known)
}

func loadEndpointRecord(image *genesis.Image, db ethdb.KeyValueReader, height uint64) (*protocol.PublicReplay, error) {
	r, err := storage.LoadPublicReplay(db, height)
	if err != nil {
		return nil, err
	}
	if r.Header().NetworkInstanceID != image.NetworkInstanceID() {
		return nil, errors.New("invalid replay endpoint network")
	}
	if err := storage.CheckInstalledReplay(db, r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Retries share the first locator. Authenticate an earlier record against
// this fact, allowing a different historical authentication version.
func checkReplayEndpoint(image *genesis.Image, db storage.SourceReader, anchor l1source.Anchor, height uint64) error {
	first, err := storage.CheckReplayEndpoint(db, anchor.BeaconSlot, height)
	if err != nil || first == height {
		return err
	}
	r, err := loadEndpointRecord(image, db, first)
	if err != nil {
		return err
	}
	if _, err := image.ResolveOrigin(anchor, r.Body().BuildContext().PublicationPlan); err != nil {
		return fmt.Errorf("replay endpoint locator at H%d points to a different fact: %w", first, err)
	}
	return nil
}

func (n *workingState) sourceAnchor(root common.Hash) (l1source.Anchor, error) {
	return n.historyAnchor(nil, root)
}

// Always prefer the installed preimage. Read-only audits use the same
// checks as retention but cannot write any inputs before commit.
func (w *workingState) historyAnchor(rows ethdb.Batch, root common.Hash) (l1source.Anchor, error) {
	raw, err := w.image.ReadAnchorInput(w.cl, root)
	if err == nil {
		if candidate, ok := w.recoveredAnchors[root]; ok && !bytes.Equal(candidate, raw) {
			return l1source.Anchor{}, errors.New("installed anchor differs from recovered input")
		}
		return w.image.PublishedAnchor(raw, root)
	}
	if has, readErr := w.cl.Has(storage.SourceInputKey(root)); readErr != nil || has || len(w.recoveredAnchors[root]) == 0 {
		return l1source.Anchor{}, errors.Join(err, readErr)
	}
	candidate := w.recoveredAnchors[root]
	anchor, err := w.image.PublishedAnchor(candidate, root)
	if err != nil {
		return l1source.Anchor{}, err
	}
	if rows != nil {
		err = rows.Put(storage.SourceInputKey(root), candidate)
	}
	return anchor, err
}

// Locate retained endpoint facts by slot, then authenticate the Plan against
// the installed record. A damaged locator, record or preimage is a local error,
// never proof of conflicting L1 finality.
func (n *workingState) replayCoverage(child l1source.Anchor, proof *l1source.History, parentSlot uint64) (bool, error) {
	if proof == nil {
		parentSlot = child.BeaconSlot
	}
	// An imported snapshot has native Published intervals but no replay
	// records for its prefix. A later UPDATE can also span that boundary.
	if n.historyBase != nil {
		tip := n.historyBase.Source.parent
		order, err := child.CompareFinalized(tip)
		if err != nil || order == 0 {
			return err == nil, err
		}
		if order < 0 {
			return n.indexedCoverage(child)
		}
		if proof != nil && parentSlot < tip.BeaconSlot && !proof.Contains(tip) {
			return false, l1source.ErrFinalityConflict
		}
	}
	known := false
	err := storage.VisitReplayEndpoints(n.cl, parentSlot, child.BeaconSlot, n.head.H, func(slot, h, earliest uint64) error {
		r, err := loadEndpointRecord(n.image, n.cl, h)
		if err != nil {
			return err
		}
		plan := r.Body().BuildContext().PublicationPlan
		endpoint, err := n.sourceAnchor(plan)
		if err != nil || endpoint.BeaconSlot != slot {
			return errors.Join(err, errors.New("invalid replay endpoint preimage"))
		}
		order, err := child.CompareFinalized(endpoint)
		if err != nil {
			return err
		}
		switch {
		case order == 0:
			known = true
		case order < 0:
			known, err = n.retryCoverage(child, r, slot, earliest)
			return err
		case order > 0 && slot > parentSlot && proof != nil && !proof.Contains(endpoint):
			return l1source.ErrFinalityConflict
		}
		return nil
	})
	return known, err
}

// A retry can span the same observation under a different Plan or after
// Published advances. Only committed height references count: a replay-source
// object alone may belong to a pending installation or a later view.
func (n *workingState) retryCoverage(child l1source.Anchor, r *protocol.PublicReplay, slot, earliest uint64) (bool, error) {
	build := r.Body().BuildContext()
	parent, err := n.installedPublicationRoot(build.Parent)
	if err != nil {
		return false, err
	}
	ref, raw, err := storage.ReadReferencedSource(n.cl, r.Header().Height)
	if err != nil {
		return false, err
	}
	if ref != nil {
		if !bytes.Equal(ref, storage.ReplaySourceKey(parent, build.PublicationPlan)) {
			return false, errors.New("inconsistent installed source association")
		}
		return n.intervalCoverage(child, storage.SourceInterval{Parent: parent, Plan: build.PublicationPlan, Slot: slot, History: raw})
	}
	var base uint64
	if n.historyBase != nil {
		base = n.historyBase.Head.H
	}
	known := false
	err = storage.VisitReplaySourceRefs(n.cl, base, earliest, n.head.H, func(height uint64, from, plan common.Hash) (bool, error) {
		// Filter on the small anchor preimages. A matching locator still
		// needs the installed record, its real parent and a complete proof.
		if from != parent {
			start, err := n.sourceAnchor(from)
			if err != nil || start.BeaconSlot >= child.BeaconSlot {
				return true, err
			}
		}
		tip, err := n.sourceAnchor(plan)
		if err != nil || tip.BeaconSlot < child.BeaconSlot {
			return false, err
		}
		other, err := loadEndpointRecord(n.image, n.cl, height)
		if err != nil {
			return false, err
		}
		build := other.Body().BuildContext()
		root, err := n.installedPublicationRoot(build.Parent)
		if err != nil || from != root || plan != build.PublicationPlan || plan == from {
			return false, errors.Join(err, errors.New("inconsistent installed source association"))
		}
		raw, err := n.cl.Get(storage.ReplaySourceKey(from, plan))
		if err != nil {
			return false, err
		}
		known, err = n.intervalCoverage(child, storage.SourceInterval{Parent: from, Plan: plan, Slot: tip.BeaconSlot, History: raw})
		return known, err
	})
	return known, err
}

// A delayed observation outside a retained native interval is unconfirmed.
// Only a complete, reverified proof can contradict an intermediate endpoint.
func (n *workingState) publishedCoverage(child l1source.Anchor) (bool, error) {
	order, err := child.CompareFinalized(n.image.Anchor())
	if err != nil || order <= 0 {
		return order == 0 && err == nil, err
	}
	if known, err := n.replayCoverage(child, nil, 0); err != nil || known {
		return known, err
	}
	return n.indexedCoverage(child)
}

func (n *workingState) indexedCoverage(child l1source.Anchor) (bool, error) {
	stored, err := storage.PublishedSource(n.cl, child.BeaconSlot)
	if errors.Is(err, storage.ErrPublishedSourceMissing) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return n.intervalCoverage(child, stored)
}

func (n *workingState) intervalCoverage(child l1source.Anchor, stored storage.SourceInterval) (bool, error) {
	var proof l1source.History
	if err := json.Unmarshal(stored.History, &proof); err != nil {
		return false, err
	}
	parent, err := n.sourceAnchor(stored.Parent)
	if err != nil {
		return false, err
	}
	tip, err := proof.Successor(n.image.SourceAuthority(), parent)
	if err != nil {
		return false, fmt.Errorf("invalid stored L1 interval at slot %d: %s", stored.Slot, err.Error())
	}
	if tip.BeaconSlot != stored.Slot {
		return false, errors.New("stored L1 interval differs from its endpoint slot")
	}
	if _, err := n.image.ResolveOrigin(tip, stored.Plan); err != nil {
		return false, err
	}
	return proof.CheckCoveredEndpoint(parent, child)
}

func (n *workingState) checkOlderSource(child l1source.Anchor) error {
	covered, err := n.publishedCoverage(child)
	if err != nil {
		return err
	}
	if !covered && child.BeaconSlot > n.image.Anchor().BeaconSlot {
		return l1source.ErrCoverageMissing
	}
	return l1source.ErrNotSuccessor
}

// Compare finalized siblings proposed against the same published parent.
func (n *workingState) preferredSource(root common.Hash, child l1source.Anchor, h *l1source.History) (common.Hash, error) {
	if _, err := n.replayCoverage(child, h, n.source.parent.BeaconSlot); err != nil {
		return root, err
	}
	prior, exists, err := storage.LatestObservedSource(n.cl, n.source.parentRoot)
	if err != nil || !exists {
		return root, err
	}
	if prior == root {
		return root, nil
	}
	later, _, err := n.verifyObservation(prior)
	if err != nil {
		return root, err
	}
	order, err := h.CompareInterval(&later)
	if err != nil || order >= 0 {
		return root, err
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
	data, carried, err := storage.ReadSourceHistory(n.cl, n.source.parentRoot, root)
	if err != nil {
		return h, err
	}
	if err = json.Unmarshal(data, &h); err != nil {
		return h, err
	}
	if carried {
		h = h.TrimAncestry(n.source.parent)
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
	witness, a, err := n.verifyObservation(root)
	if err == nil && n.l1Archive != nil {
		// Selection may have read a rolling candidate collected before a
		// recovered endpoint was installed. Historical replay has no collector.
		_, err = n.replayCoverage(a, &witness, n.source.parent.BeaconSlot)
	}
	if err == nil {
		n.verified[root] = a
	}
	return a, err
}

// The endpoint cache is sufficient to reuse a plan but cannot authenticate a
// path loaded from disk. Check both before inferring a contradiction.
func (n *workingState) verifyObservation(root common.Hash) (l1source.History, l1source.Anchor, error) {
	witness, err := n.sourceHistory(root)
	if err != nil {
		return witness, l1source.Anchor{}, err
	}
	a, err := witness.Successor(n.image.SourceAuthority(), n.source.parent)
	retained := errors.Is(err, l1source.ErrNotSuccessor) && a.BeaconSlot > n.source.parent.BeaconSlot
	if err != nil && !retained {
		return witness, l1source.Anchor{}, errors.New("invalid stored L1 observation: " + err.Error())
	}
	a, err = n.image.ResolveOrigin(a, root)
	return witness, a, err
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
	if next.root == n.source.parentRoot {
		return nil
	}
	if err := storage.IndexReplayEndpoint(n.cl, batch, next.anchor.BeaconSlot, next.head.H); err != nil {
		return err
	}
	if next.head.E == n.head.E {
		return nil
	}
	if !next.recovered {
		if err := storage.IndexPublishedReplaySource(batch, n.source.parentRoot, next.root, next.anchor.BeaconSlot); err != nil {
			return err
		}
	}
	tip, exists, err := storage.LatestObservedSource(n.cl, n.source.parentRoot)
	if err != nil || !exists || tip == next.root {
		return err
	}
	// A frozen, already verified Open may commit even while the later
	// witness is temporarily unavailable. Carry only its locator. Its
	// ancestry must still verify against the new parent before use.
	input, err := n.image.ReadAnchorInput(n.cl, tip)
	if err != nil {
		return err
	}
	anchor, err := n.image.PublishedAnchor(input, tip)
	if err != nil || anchor.BeaconSlot <= next.anchor.BeaconSlot {
		return err
	}
	return storage.CarryObservedSource(n.cl, batch, n.source.parentRoot, next.root, tip)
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

// PublicationRoot opens the Published commitment from an installed parent
// without requiring the Anchor preimage or its historical native proof.
func (n *History) PublicationRoot(head protocol.Head) (common.Hash, error) {
	return n.readView().PublicationRoot(n.GetHeader(head.ExecutionHash, head.E))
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
	var h l1source.History
	if has {
		work := n.working()
		var observed l1source.Anchor
		h, observed, err = work.verifyObservation(proposed)
		if err != nil {
			return protocol.BuildContext{}, err
		}
		if _, err := work.replayCoverage(observed, &h, n.source.parent.BeaconSlot); err != nil {
			if errors.Is(err, l1source.ErrFinalityConflict) {
				err = n.HaltL1Source(nil, &h)
			}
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
	child := a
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

type sourceConflict struct {
	Prior, Incoming *l1source.History
}

// HaltL1Source retains the incoming proof and, when its counterpart has
// no installed source row, both proofs in the same synced conflict record.
func (n *Node) HaltL1Source(prior, incoming *l1source.History) error {
	var raw []byte
	var err error
	if prior == nil {
		raw, err = json.Marshal(incoming)
	} else {
		raw, err = json.Marshal(sourceConflict{prior, incoming})
	}
	if err != nil {
		n.markHalted()
		return errors.Join(consensus.ErrSafetyHalt, err)
	}
	return n.haltOnConflict(raw)
}

// SourceStatus distinguishes the CL-published anchor from the projection installed in EL.
type SourceStatus struct {
	Published, Applied                           common.Hash
	BeaconSlot, ExecutionNumber, L1ExecutionTime uint64
}

func (n *History) SourceStatus() SourceStatus { return n.publishedSource.status() }

func (n *Node) SourceStatus() SourceStatus { return n.source.status() }

func (s sourceState) status() SourceStatus {
	return SourceStatus{s.parentRoot, s.applied, s.parent.BeaconSlot, s.parent.Number, s.parent.Time}
}

// OpenL1Archive attaches the rolling source namespace to the existing CL handle.
func (n *Node) OpenL1Archive(maturity time.Duration) *l1source.Archive {
	n.l1AnchorMaturity = maturity
	n.l1Archive = n.L1CollectionArchive()
	return n.l1Archive
}

// L1CollectionArchive opens the source namespace without attaching signing duties.
func (n *Node) L1CollectionArchive() *l1source.Archive {
	a := l1source.NewArchive(n.cl, n.image.SourceAuthority())
	a.CheckInterval = func(parent, child l1source.Anchor, proof *l1source.History) error {
		view := n.History()
		_, err := view.working(&view.installedState, nil).replayCoverage(child, proof, parent.BeaconSlot)
		return err
	}
	return a
}

// Offline nodes have not attached the collector yet. Its independent halt
// record can already be durable even before the node's own safety stop.
func (n *Node) checkSourceArchiveActive() error {
	archive := n.l1Archive
	if archive == nil {
		archive = n.L1CollectionArchive()
	}
	return archive.CheckActive()
}

func (n *Node) PublishedL1Anchor() (l1source.Anchor, common.Hash) {
	return n.source.parent, n.source.parentRoot
}

// PublishedL1Coverage compares a delayed observation with an installed replay
// proof. A proof that starts above the observation supplies no coverage.
func (n *Node) PublishedL1Coverage(child l1source.Anchor) (bool, error) {
	view := n.History()
	return view.working(&view.installedState, nil).publishedCoverage(child)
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
	return n.pinSigningSource(open.Context(), open.Attempt, id)
}

// Attempt zero identifies a Result reservation. Its context root distinguishes
// the candidates at that height from Open and Bid auction IDs.
func (n *Node) pinValidatorSource(c protocol.BuildContext) error {
	if n.l1Archive == nil {
		return nil
	}
	root, err := protocol.HashTreeRoot(&c)
	if err != nil {
		return err
	}
	return n.pinSigningSource(c, 0, root)
}

// A journal obligation must survive independent replay-history retirement.
// Hand the verified interval to the rolling archive before reserving it.
// The signer only proceeds after the reservation is durable.
func (n *Node) pinSigningSource(c protocol.BuildContext, attempt uint64, scope common.Hash) error {
	parent, target := n.source.parentRoot, c.PublicationPlan
	if target != parent {
		has, err := n.l1Archive.HasWitness(parent, target)
		if err != nil {
			return err
		}
		if !has {
			proof, err := n.working().sourceHistory(target)
			if err != nil {
				return errors.Join(l1source.ErrCoverageMissing, err)
			}
			raw, err := json.Marshal(proof)
			if err != nil {
				return err
			}
			identify := func(child l1source.Anchor) (common.Hash, error) {
				return n.image.UpdateRoot(c, child)
			}
			if err := n.l1Archive.AcceptWitness(n.source.parent, parent, target, raw, identify, time.Now()); err != nil {
				return err
			}
		}
	}
	return n.l1Archive.Pin(c.Height, attempt, scope, parent, target)
}
