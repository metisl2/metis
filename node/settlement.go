package node

import (
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
)

type settlementBackend struct {
	current    *atomic.Pointer[protocol.SettlementView]
	onConflict func([]byte) error
}

// SettlementSample records the installed tags at the last verifier publication.
// A later installation can advance the RPC projection before the next sample.
type SettlementSample struct {
	AtH             uint64
	Observed        time.Time
	Safe, Finalized *protocol.Head
}

// PublishedSettlement returns the last projection without touching history storage.
func (h *History) PublishedSettlement() *SettlementSample { return h.settlementSample }

// PublishSettlement installs an immutable view from the local L1 verifier.
func (n *Node) PublishSettlement(view protocol.SettlementView) error {
	n.Coordinator().Lock()
	defer n.Coordinator().Unlock()
	history := *n.runtime.published.Load()
	projected, err := n.projectUnderCoordinator(history, view)
	if err != nil {
		return err
	}
	// Installed history is append-only for this process. Validate a new DA
	// endpoint once, without adding a fallible history read to RPC or to
	// publication of subsequent Safe and Accepted observations.
	if h := projected.DAFinalized; h != nil && h != projected.Finalized && h != history.da.head {
		if h.H == 0 || !history.hasConsensusHeight(h.H) {
			return errors.New("DA endpoint outside installed history")
		}
		got, err := history.Records().InstalledHeadAt(h.H)
		if err != nil || got != *h {
			return errors.Join(err, errors.New("DA endpoint differs from installed history"))
		}
	}
	view.DAFinalized = projected.DAFinalized
	history.cacheDA(view, projected)
	history.settlementSample = &SettlementSample{AtH: history.head.H, Observed: time.Now(), Safe: projected.Safe, Finalized: projected.Finalized}
	history.settlement.current.Store(&view)
	n.runtime.published.Store(&history)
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
	if view.Network != n.image.NetworkInstanceID() || view.Genesis != n.image.Commitments.GenesisBlockID || view.Instance == (common.Hash{}) {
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
	if view.Safe != nil && n.outboxDomain != (common.Hash{}) && view.SafeOutbox == nil {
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
	if !view.DATracking {
		view.DAFinalized = nil
	} else {
		view.DAFinalized = n.daHead(view)
	}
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
	if n.outboxDomain != (common.Hash{}) && view.Finalized != nil && n.hasConsensusHeight(view.Finalized.H) && !foundTip {
		return errors.New("missing finalized Outbox record")
	}
	return nil
}

func (n *History) matchFinalizedOutbox(record protocol.FinalizedRange, view protocol.SettlementView) error {
	if record.Outbox == nil {
		if n.outboxDomain != (common.Hash{}) {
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
	domain := n.outboxDomain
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

// daHead projects an enabled observation into this pinned installation.
func (n *History) daHead(view protocol.SettlementView) *protocol.Head {
	best := view.Finalized
	for _, h := range []*protocol.Head{view.DAFinalized, n.da.head} {
		if h != nil && n.hasConsensusHeight(h.H) && (best == nil || h.H > best.H) {
			best = h
		}
	}
	return best
}

// The caller already serializes installation and conflict handling.
func (n *Node) projectUnderCoordinator(h History, v protocol.SettlementView) (protocol.SettlementView, error) {
	backend := *h.installedBackend
	backend.settlement.onConflict = n.haltOnConflict
	h.installedBackend = &backend
	return h.projectSettlement(v)
}

// Keep the authenticated floor separate from the possibly higher DA head.
// Only the next not-yet-installed Finalized record can change this projection
// between verifier publications.
type daProjection struct {
	head, floor *protocol.Head
	id          common.Hash
	next        uint64
}

func (d daProjection) due(height uint64) bool { return d.next != 0 && height >= d.next }

// Recheck an authenticated endpoint when Local reaches it. A transient
// read failure retains the previous projection and leaves the retry due.
func (n *Node) refreshDA(view *History, previous daProjection) error {
	view.da = previous
	if !previous.due(view.head.H) {
		return nil
	}
	raw := view.settlement.current.Load()
	// Earlier records already matched this append-only lineage. Check every
	// newly installed record, including intermediate endpoints in a range.
	update := protocol.SettlementView{
		Network: raw.Network, Genesis: raw.Genesis, Instance: raw.Instance,
		Finalized: raw.Finalized, FinalizedID: raw.FinalizedID, DATracking: true,
	}
	for _, r := range raw.FinalizedRecords {
		if r.Head.H >= previous.next && r.Head.H <= view.head.H {
			update.FinalizedRecords = append(update.FinalizedRecords, r)
		}
	}
	projected, err := n.projectUnderCoordinator(*view, update)
	if errors.Is(err, consensus.ErrSafetyHalt) {
		// The new Head is durable. Publish it as halted and return the
		// conflict, including any failure to persist the evidence.
		view.halted = true
		return err
	}
	if err == nil {
		view.cacheDA(*raw, projected)
	}
	return nil
}

func (h *History) cacheDA(raw, projected protocol.SettlementView) {
	h.da = daProjection{}
	if !raw.DATracking {
		return
	}
	h.da = daProjection{head: projected.DAFinalized, floor: projected.Finalized, id: projected.FinalizedID}
	if raw.Finalized == nil || raw.Finalized.H <= h.head.H {
		return
	}
	h.da.next = raw.Finalized.H
	for _, r := range raw.FinalizedRecords {
		if r.Head.H > h.head.H && r.Head.H < h.da.next {
			h.da.next = r.Head.H
		}
	}
}

// PublishedDAHead is the effective DA projection for this installation.
func (h *History) PublishedDAHead() *protocol.Head { return h.da.head }

// DAFloor reopens history only if a newly installed endpoint could not be
// projected at installation time. A subsequent publication caches the result.
func (h *History) DAFloor() (*protocol.Head, common.Hash, error) {
	if h.da.due(h.head.H) {
		view, err := h.SettlementView()
		return view.Finalized, view.FinalizedID, err
	}
	return h.da.floor, h.da.id, nil
}
