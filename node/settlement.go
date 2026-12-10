package node

import (
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/protocol"
)

type settlementBackend struct {
	current    *atomic.Pointer[protocol.SettlementView]
	onConflict func([]byte) error
}

// PublishSettlement installs an immutable view from the local L1 verifier.
func (n *Node) PublishSettlement(view protocol.SettlementView) error {
	n.Coordinator().Lock()
	defer n.Coordinator().Unlock()
	history := n.History()
	backend := *history.installedBackend
	backend.settlement.onConflict = n.haltOnConflict
	history.installedBackend = &backend
	if _, err := history.projectSettlement(view); err != nil {
		return err
	}
	history.settlement.current.Store(&view)
	return nil
}

// HaltSettlement persists two conflicting authenticated settlement facts.
func (n *Node) HaltSettlement(evidence []byte) error {
	return n.persistSettlementConflict(evidence)
}

func (n *History) SettlementView() (protocol.SettlementView, error) {
	if n.settlement.current != nil {
		if view := n.settlement.current.Load(); view != nil {
			return n.projectSettlement(*view)
		}
	}
	return n.snapshotView(), nil
}

func (n *History) projectSettlement(view protocol.SettlementView) (protocol.SettlementView, error) {
	var empty protocol.SettlementView
	if view.Network != n.profile.Instance || view.Genesis != n.image.Commitments.GenesisBlockID || view.Instance == (common.Hash{}) {
		return empty, errors.New("wrong settlement view identity")
	}
	if (view.Finalized != nil) != (view.FinalizedID != (common.Hash{})) || (view.Accepted != nil) != (view.AcceptedID != (common.Hash{})) || (view.Safe != nil) != (view.SafeID != (common.Hash{})) {
		return empty, errors.New("missing accepted identity")
	}
	if err := n.checkSnapshotFinalized(view); err != nil {
		return empty, err
	}
	if err := n.checkFinalizedRecords(view); err != nil {
		return empty, err
	}
	view.FinalizedRecords = slices.Clone(view.FinalizedRecords)
	selectInstalled(&view, n.head.H)
	n.includeSnapshotFinality(&view)
	if view.Safe != nil && n.outbox.OutboxDomainAt(view.Safe.E) != (common.Hash{}) && view.SafeOutbox == nil {
		return empty, errors.New("missing Safe Outbox checkpoint")
	}
	safe, err := n.projectAccepted(view.Safe, view.SafeOutbox)
	if err != nil {
		return empty, err
	}
	finalized, err := n.projectSettlementHead(view.Finalized)
	if err != nil {
		return empty, err
	}
	if view.Finalized != nil && finalized == nil {
		return empty, n.haltOnSettlementConflict(view)
	}
	if safe == nil || !n.hasConsensusHeight(safe.H) {
		safe = nil
		view.SafeID = common.Hash{}
	}
	view.Safe, view.Finalized = safe, finalized
	candidate, err := n.projectAccepted(view.Accepted, view.AcceptedOutbox)
	if err != nil {
		return empty, err
	}
	if candidate == nil {
		view.AcceptedID = common.Hash{}
	}
	view.Accepted = candidate
	return view, nil
}

func (n *History) projectSettlementHead(candidate *protocol.Head) (*protocol.Head, error) {
	if candidate == nil || !n.hasConsensusHeight(candidate.H) {
		return candidate, nil
	}
	installed, err := n.Records().InstalledHeadAt(candidate.H)
	if err != nil {
		return nil, err
	}
	if !sameSettlementHead(installed, *candidate) {
		return nil, nil
	}
	return &installed, nil
}

func (n *History) projectAccepted(candidate *protocol.Head, expected *protocol.OutboxCheckpoint) (*protocol.Head, error) {
	h, err := n.projectSettlementHead(candidate)
	if err != nil || h == nil || expected == nil || !n.hasConsensusHeight(h.H) {
		return h, err
	}
	outbox, err := n.InstalledOutbox(*h)
	if err != nil {
		return nil, err
	}
	if outbox != *expected {
		return nil, nil
	}
	return h, nil
}

func (n *History) checkFinalizedRecords(view protocol.SettlementView) error {
	var foundTip bool
	for _, record := range view.FinalizedRecords {
		if !n.hasConsensusHeight(record.Head.H) {
			continue
		}
		if err := n.matchSettlementHead(&record.Head, view); err != nil {
			return err
		}
		if err := n.matchFinalizedOutbox(record, view); err != nil {
			return err
		}
		if view.Finalized != nil && record.Head.H == view.Finalized.H && record.ID == view.FinalizedID {
			foundTip = true
		}
	}
	if n.outbox.OutboxDomain != (common.Hash{}) && view.Finalized != nil && n.hasConsensusHeight(view.Finalized.H) && !foundTip {
		return errors.New("missing finalized Outbox record")
	}
	return nil
}

func (n *History) matchFinalizedOutbox(record protocol.FinalizedRange, view protocol.SettlementView) error {
	if record.Outbox == nil {
		if n.outbox.OutboxDomain != (common.Hash{}) {
			return errors.New("missing finalized Outbox checkpoint")
		}
	} else {
		local, err := n.InstalledOutbox(record.Head)
		if err != nil {
			return err
		}
		if local != *record.Outbox {
			return n.haltOnSettlementConflict(view)
		}
	}
	return nil
}

// Check concrete finalized identities before selecting the locally installed prefix.
func (n *History) checkSnapshotFinalized(view protocol.SettlementView) error {
	if n.base != nil && view.Instance != n.base.Trust.Route.Instance {
		return errors.New("wrong settlement instance for snapshot")
	}
	check := func(h uint64, id common.Hash) error {
		if (n.base != nil && h == n.base.Head.H && id != n.base.Trust.AcceptedID) ||
			(n.historyBase != nil && h == n.historyBase.Head.H && id != n.historyBase.Trust.AcceptedID) {
			return n.haltOnSettlementConflict(view)
		}
		key := stateAcceptedIDKey(h)
		exists, err := n.cl.Has(key)
		if err != nil || !exists {
			return err
		}
		original, err := n.cl.Get(key)
		if err != nil {
			return err
		}
		if common.BytesToHash(original) != id {
			return n.haltOnSettlementConflict(view)
		}
		return nil
	}
	if view.Finalized != nil {
		if err := check(view.Finalized.H, view.FinalizedID); err != nil {
			return err
		}
	}
	for _, r := range view.FinalizedRecords {
		if err := check(r.Head.H, r.ID); err != nil {
			return err
		}
	}
	return nil
}

func (n *History) matchSettlementHead(h *protocol.Head, view protocol.SettlementView) error {
	installed, err := n.Records().InstalledHeadAt(h.H)
	if err != nil {
		return err
	}
	if !sameSettlementHead(installed, *h) {
		return n.haltOnSettlementConflict(view)
	}
	return nil
}

func sameSettlementHead(installed, candidate protocol.Head) bool {
	candidate.Time = installed.Time
	return installed == candidate
}

func (n *History) haltOnSettlementConflict(view protocol.SettlementView) error {
	raw, err := json.Marshal(view)
	if err != nil {
		return err
	}
	return n.settlement.onConflict(raw)
}

// A conflict at a published height remains a conflict as the installed history
// extends. Serialize the halt with live installation and signing.
func (n *Node) persistSettlementConflict(raw []byte) error {
	n.Coordinator().Lock()
	defer n.Coordinator().Unlock()
	return n.haltOnConflict(raw)
}

func (n *History) hasConsensusHeight(h uint64) bool {
	return h <= n.head.H && (n.historyBase == nil || h >= n.historyBase.Head.H)
}
func (n *History) snapshotView() protocol.SettlementView {
	if n.base != nil {
		h := n.base.Head
		t := n.base.Trust
		return protocol.SettlementView{Network: t.Route.Network, Instance: t.Route.Instance, Genesis: n.image.Commitments.GenesisBlockID, Accepted: &h, Finalized: &h, AcceptedID: t.AcceptedID, FinalizedID: t.AcceptedID}
	}
	return protocol.SettlementView{}
}
func (n *History) includeSnapshotFinality(view *protocol.SettlementView) {
	b := n.base
	if b == nil {
		return
	}
	if view.Finalized == nil || view.Finalized.H < b.Head.H {
		h := b.Head
		view.Finalized = &h
		view.FinalizedID = b.Trust.AcceptedID
	}
	if view.Accepted == nil || view.Accepted.H < b.Head.H {
		h := b.Head
		view.Accepted = &h
		view.AcceptedID = b.Trust.AcceptedID
		view.AcceptedOutbox = nil
	}
}
func selectInstalled(view *protocol.SettlementView, height uint64) {
	// Retain the L1 observation above the local head, and select only an
	// authenticated ancestor that can be matched against an installed commit.
	if view.Finalized != nil && view.Finalized.H > height {
		view.Finalized = nil
		view.FinalizedID = common.Hash{}
		for i := range view.FinalizedRecords {
			r := &view.FinalizedRecords[i]
			if r.ID != (common.Hash{}) && r.Head.H <= height && (view.Finalized == nil || r.Head.H > view.Finalized.H) {
				h := r.Head
				view.Finalized = &h
				view.FinalizedID = r.ID
			}
		}
	}
	view.FinalizedRecords = slices.DeleteFunc(view.FinalizedRecords, func(r protocol.FinalizedRange) bool { return r.Head.H > height })
}

// InstalledOutbox authenticates the checkpoint request against its installed execution header.
func (n *History) InstalledOutbox(h protocol.Head) (protocol.OutboxCheckpoint, error) {
	var c protocol.OutboxCheckpoint
	domain := n.outbox.OutboxDomainAt(h.E)
	if domain == (common.Hash{}) || h.E == n.image.Execution.Number {
		return c, nil
	}
	requests, err := n.readView().ExecutionRequests(h.ExecutionHash)
	if err != nil {
		return c, err
	}
	header := n.GetHeader(h.ExecutionHash, h.E)
	if header == nil || header.RequestsHash == nil || types.CalcRequestsHash(requests) != *header.RequestsHash {
		return c, errors.New("execution request opening mismatch")
	}
	return protocol.OutboxFromRequests(requests, domain)
}
