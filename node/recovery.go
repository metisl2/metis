package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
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

// Recovered reports a range reauthenticated on open, never a cursor value.
func (n *Node) Recovered(end uint64, id common.Hash) bool {
	r := n.recovery.at(end)
	return r.end == end && r.id == id && end != 0
}

// BindRecovery runs on the private generation. Only the final rename by
// the workspace owner exposes the proof and the matching CL/EL generation.
func (n *Node) BindRecovery(ctx context.Context, e *publication.Evidence, through common.Hash) error {
	prefix, err := n.checkRecoveredPrefix(ctx, e, through)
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
	n.recovery, err = view.checkRecoveredPrefix(ctx, proof, ref.Through)
	return err
}

func (n *History) checkRecoveredPrefix(ctx context.Context, e *publication.Evidence, through common.Hash) (recoveredPrefix, error) {
	prefix := recoveredPrefix{route: e.Route().AcceptedRoute, policy: e.Policy()}
	base, _ := n.SnapshotHead()
	for _, id := range e.IDs() {
		v, err := e.Interval(n.image, id)
		if err != nil {
			return recoveredPrefix{}, err
		}
		end := v.Accepted.H
		if end >= base.H {
			if _, match, err := n.MatchAnchor(v.Accepted.StateAnchor); err != nil || match != AnchorMatched {
				return recoveredPrefix{}, errors.Join(err, fmt.Errorf("recovery endpoint differs at H%d", end))
			}
		}
		if end > base.H {
			for _, m := range v.Manifests {
				ok, err := m.MatchPublication(ctx, n.image.Schedule, n.Records().InstalledReplay)
				if err != nil || !ok {
					return recoveredPrefix{}, errors.Join(err, fmt.Errorf("recovery commitments differ at H%d", m.StartHeight))
				}
			}
		} else if end == base.H {
			trust, ok := n.ImportedSnapshotTrust()
			if !ok || trust.AcceptedID != id {
				return recoveredPrefix{}, errors.New("recovery differs from imported snapshot")
			}
		}
		// Keep authenticated endpoint identities even below a snapshot.
		prefix.intervals = append(prefix.intervals, recoveryRange{v.Manifests.First().StartHeight, end, id, v.Unsigned, v.Signing})
		if id == through && end >= base.H {
			return prefix, nil
		}
	}
	return recoveredPrefix{}, errors.New("missing complete recovered interval")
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
	for _, s := range groups {
		original, err := view.conflictingEndpoint(route.Instance, s.Accepted.H, s.AcceptedID)
		if err != nil {
			return nil, err
		}
		if original != nil {
			return nil, n.confirmEndpoint(view, s, proof, original)
		}
		if !view.hasConsensusHeight(s.Accepted.H) {
			continue
		}
		if _, match, err := view.MatchAnchor(s.Accepted.StateAnchor); err != nil || match == AnchorUnavailable {
			return nil, errors.Join(err, fmt.Errorf("archive height H%d unavailable locally", s.Accepted.H))
		} else if match == AnchorMismatch {
			return nil, n.confirmEndpoint(view, s, proof, original)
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
	if view.hasConsensusHeight(anchor.H) {
		var err error
		head, err = view.Records().InstalledHeadAt(anchor.H)
		if err != nil {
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
	} else if _, match, err := n.MatchAnchor(anchor); err != nil || match != AnchorMismatch {
		return errors.Join(err, errors.New("archive conflict not confirmed"))
	}
	return errors.Join(fmt.Errorf("finalized publication conflicts with local H%d", anchor.H), n.haltOnConflict(raw))
}
