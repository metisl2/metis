package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

// One descriptor covers all complete intervals through the last published
// checkpoint. The proof may authenticate a later target than that checkpoint.
const recoveredPrefixKey = "recovered-publication"

type recoveryReference struct {
	Proof           json.RawMessage
	Target, Through common.Hash
}

type recoveryRange struct {
	start, end        uint64
	id                common.Hash
	unsigned, signing bool
	anchor            protocol.StateAnchor
	manifests         da.SettledManifests
}

type recoveredPrefix struct {
	route     checkpoint.AcceptedRoute
	policy    publication.ReplayPolicy
	intervals []recoveryRange
}

func (r recoveredPrefix) at(h uint64) recoveryRange {
	i := sort.Search(len(r.intervals), func(i int) bool { return r.intervals[i].end >= h })
	if i == len(r.intervals) || r.intervals[i].start > h {
		return recoveryRange{}
	}
	return r.intervals[i]
}

// Recovered reports complete local recovery, not the presence of a descriptor.
func (n *Node) Recovered(end uint64, id common.Hash) bool {
	return n.CheckRecovered(context.Background(), end, id) == nil
}

// CheckRecovered authenticates the exact interval a resume cursor proposes
// to skip. Even a matching publication does not authorize a missing sidecar:
// each height needs its own current authority and consistent references.
func (n *Node) CheckRecovered(ctx context.Context, end uint64, id common.Hash) error {
	r := n.recovery.at(end)
	if r.end != end || r.id != id || end == 0 {
		return errors.New("unknown recovered interval")
	}
	base, _ := n.SnapshotHead()
	if end <= base.H {
		if end == base.H && n.historyBase.Trust.AcceptedID == id {
			return nil
		}
		return errors.New("recovered interval predates imported history")
	}
	if err := n.authenticateRecovery(ctx, r); err != nil {
		return err
	}
	view := n.WithContext(ctx)
	for h := r.start; ; h++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := view.authenticatedReplay(h, observeHistory); err != nil {
			return fmt.Errorf("recovered H%d: %w", h, err)
		}
		if h == end {
			return nil
		}
	}
}

// BindRecovery runs on the private generation. Only the final rename by
// the workspace owner exposes the proof and the matching CL/EL generation.
func (n *Node) BindRecovery(ctx context.Context, e *publication.Evidence, through common.Hash) error {
	prefix, err := n.checkRecoveredPrefix(ctx, e, through, 0)
	if err != nil {
		return err
	}
	raw, err := e.Stage(ctx, n.cl)
	if err != nil {
		return err
	}
	if err = e.CheckPolicy(through); err != nil {
		return err
	}
	data, err := json.Marshal(recoveryReference{raw, e.Target(), through})
	if err != nil {
		return err
	}
	if err = n.cl.Put([]byte(recoveredPrefixKey), data); err != nil {
		return err
	}
	n.recovery = prefix
	return nil
}

func (n *Node) reopenRecovery(ctx context.Context, head protocol.Head) error {
	key := []byte(recoveredPrefixKey)
	if ok, err := n.cl.Has(key); err != nil || !ok {
		return err
	}
	data, err := n.cl.Get(key)
	if err != nil {
		return err
	}
	var ref recoveryReference
	if err = json.Unmarshal(data, &ref); err != nil {
		return err
	}
	proof, err := publication.Reopen(ctx, n.image, n.cl, ref.Proof, ref.Target)
	if err != nil {
		return fmt.Errorf("reopen finalized publication: %w", err)
	}
	view := n.installedView
	view.head = head
	var deferThrough uint64
	if view.deferHistory() {
		deferThrough = view.StateAnchor().H
	}
	n.recovery, err = view.checkRecoveredPrefix(ctx, proof, ref.Through, deferThrough)
	return err
}

// The publication verifier already established each L1 identity. Retain
// compact claims, not proof pages. Only a restart can defer local intervals;
// a private workspace must match the complete publication before promotion.
func (n *History) checkRecoveredPrefix(ctx context.Context, e *publication.Evidence, through common.Hash, deferThrough uint64) (recoveredPrefix, error) {
	prefix := recoveredPrefix{route: e.Route().AcceptedRoute, policy: e.Policy()}
	for _, base := range []*installedBase{n.historyBase, n.base} {
		if base != nil && base.Trust.Route != prefix.route {
			return recoveredPrefix{}, errors.New("recovered publication differs from checkpoint deployment")
		}
	}
	base, _ := n.SnapshotHead()
	for _, id := range e.IDs() {
		if err := ctx.Err(); err != nil {
			return recoveredPrefix{}, err
		}
		v, err := e.Interval(n.image, id)
		if err != nil {
			return recoveredPrefix{}, err
		}
		end := v.Accepted.H
		r := recoveryRange{
			start: v.Manifests.First().StartHeight, end: end, id: id,
			unsigned: v.Unsigned, signing: v.Signing, anchor: v.Accepted.StateAnchor,
		}
		if end > n.head.H {
			return recoveredPrefix{}, fmt.Errorf("recovery endpoint beyond installed H%d", n.head.H)
		}
		if err := n.checkRecoveryCheckpoint(r); err != nil {
			return recoveredPrefix{}, err
		}
		if end > base.H {
			r.manifests = v.Manifests
			if end > deferThrough {
				if err := n.authenticateRecovery(ctx, r); err != nil {
					return recoveredPrefix{}, err
				}
			}
		}
		// Keep authenticated endpoint identities even below a snapshot.
		prefix.intervals = append(prefix.intervals, r)
		if id == through && end >= base.H {
			return prefix, nil
		}
	}
	return recoveredPrefix{}, errors.New("missing complete recovered interval")
}

func (n *History) checkRecoveryCheckpoint(r recoveryRange) error {
	for _, checkpoint := range []*installedBase{n.historyBase, n.base} {
		if checkpoint == nil || r.end != checkpoint.Head.H {
			continue
		}
		if checkpoint.Trust.AcceptedID != r.id {
			return fmt.Errorf("recovery differs from checkpoint at H%d", r.end)
		}
		if err := n.matchOpening(r.anchor); err != nil {
			return err
		}
	}
	return nil
}

// The L1 opening and ordered Manifest commitments authenticate these
// candidate rows. Calling the public replay reader here would ask this same
// interval to authorize itself.
func (n *History) checkRecoveryRange(ctx context.Context, r recoveryRange) error {
	if err := n.matchOpening(r.anchor); err != nil {
		return fmt.Errorf("recovery endpoint differs at H%d: %w", r.end, err)
	}
	records := n.rawRecords()
	for _, m := range r.manifests {
		ok, err := m.MatchPublication(ctx, n.image.Schedule, records.InstalledReplay)
		if err != nil || !ok {
			return errors.Join(err, fmt.Errorf("recovery commitments differ at H%d", m.StartHeight))
		}
	}
	return nil
}

// CheckRecoveryEndpoints authenticates the full prefix and compares every
// already installed endpoint before any Blob or cursor lookup. A later
// matching endpoint cannot cancel an earlier conflict.
// Only the failing interval needs a serialized recheck.
func (n *Node) CheckRecoveryEndpoints(groups []publication.Settlement) (*publication.Evidence, error) {
	proof, err := publication.Prefix(n.image, groups)
	if err != nil {
		return nil, err
	}
	view := n.History()
	route := proof.Route()
	if err := view.checkSettlementInstance(route.Instance); err != nil {
		return nil, err
	}
	if view.recovery.route.Instance != (common.Hash{}) && view.recovery.route != route.AcceptedRoute {
		return nil, errors.New("archive differs from recovered deployment")
	}
	if trust, ok := view.StateCheckpointTrust(); ok && trust.Route != route.AcceptedRoute {
		return nil, errors.New("archive differs from checkpoint deployment")
	}
	// Compare all independently authenticated identities before a local
	// history read can fail and hide a conflict at a later endpoint.
	for _, s := range groups {
		original, err := view.conflictingEndpoint(route.Instance, s.Accepted.H, s.AcceptedID)
		if err != nil {
			return nil, err
		}
		if original != nil {
			return nil, n.confirmEndpoint(view, s, proof, original)
		}
	}
	for _, s := range groups {
		if !view.hasConsensusHeight(s.Accepted.H) {
			continue
		}
		if _, match, err := view.matchEndpoint(s.Accepted.BlockAnchor, &s.Accepted.Outbox); err != nil || match == AnchorUnavailable {
			return nil, errors.Join(err, fmt.Errorf("archive height H%d unavailable locally", s.Accepted.H))
		} else if match == AnchorMismatch {
			return nil, n.confirmEndpoint(view, s, proof, nil)
		}
	}
	return proof, nil
}

func (n *Node) confirmEndpoint(view *History, s publication.Settlement, proof *publication.Evidence, original *endpointIdentity) error {
	// Installed history is immutable. Encode the potentially large L1 proof
	// against the pinned view before blocking live installation.
	anchor := s.Accepted.StateAnchor
	var head protocol.Head
	var box protocol.OutboxCheckpoint
	// Two independent L1 identities establish the conflict even when
	// ordinary local history is damaged or lacks unsigned replay approval.
	if original == nil {
		var err error
		var match AnchorMatch
		head, match, err = view.matchEndpoint(anchor.BlockAnchor, &anchor.Outbox)
		if err != nil || match != AnchorMismatch {
			return errors.Join(err, errors.New("archive mismatch no longer present"))
		}
		if err := view.authenticateMismatch(head, anchor.BlockID); err != nil {
			return err
		}
		box, err = view.InstalledOutbox(head)
		if err != nil {
			return err
		}
	}
	raw, err := json.Marshal(struct {
		Proof           *publication.Evidence
		Publication     publication.Settlement
		Prior           *endpointIdentity
		InstalledHead   protocol.Head
		InstalledOutbox protocol.OutboxCheckpoint
	}{proof, s, original, head, box})
	if err != nil {
		return err
	}
	n.runtime.coordinator.Lock()
	defer n.runtime.coordinator.Unlock()
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	instance := proof.Route().Instance
	if err := n.checkSettlementInstance(instance); err != nil {
		return err
	}
	if original != nil {
		current, err := n.conflictingEndpoint(instance, anchor.H, s.AcceptedID)
		if err != nil || current == nil || current.ID != original.ID {
			return errors.Join(err, errors.New("archive checkpoint conflict not confirmed"))
		}
	} else {
		// The conflicting installed head was authenticated outside the
		// coordinator. Recheck that the exact same openings remain installed.
		current, match, err := n.matchEndpoint(head.BlockAnchor(), &box)
		if err != nil || match != AnchorMatched || current != head {
			return errors.Join(err, errors.New("archive conflict not confirmed"))
		}
	}
	return errors.Join(fmt.Errorf("finalized publication conflicts with local H%d", anchor.H), n.haltOnConflict(raw))
}
