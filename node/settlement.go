package node

import (
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/protocol"
)

type settlementBackend struct {
	current    *atomic.Pointer[settlementObservation]
	check      *atomic.Pointer[SettlementCheck]
	onConflict func([]byte) error
}

// Pebble records the cumulative logical WAL input for each open store.
// Writes outside verified append operations invalidate match reuse. These
// counters never authenticate records or survive a reopen.
type historyWrites struct{ cl, el uint64 }

// One atomic publication joins the verifier observation to its matched
// prefix. A pinned reader may see newer observations, never a newer Local.
type settlementObservation struct {
	facts     protocol.SettlementFacts
	endpoints map[uint64]*protocol.FinalizedRange
	safe, tip *protocol.Head
	matched   []*finalizedMatch
	pending   []*protocol.FinalizedRange
	next      uint64
	baseID    common.Hash
	auditedH  uint64
}

// Only the local match is reusable. Registration and Batch metadata always
// come from the current verifier observation.
type finalizedMatch struct {
	head   protocol.Head
	id     common.Hash
	outbox *protocol.OutboxCheckpoint
}

func (m *finalizedMatch) matches(r *protocol.FinalizedRange) bool {
	if m.id != r.ID || m.head.BlockAnchor() != r.Head {
		return false
	}
	if m.outbox == nil || r.Outbox == nil {
		return m.outbox == r.Outbox
	}
	return *m.outbox == *r.Outbox
}

// Merge the verifier's ordered records with the previous installed matches.
// An out-of-order input can miss reuse, but still goes through full checks.
// Reopen one old height per publication, descending so that newly appended
// higher endpoints cannot starve the oldest ones.
func (o *settlementObservation) reuse(previous *settlementObservation) []*finalizedMatch {
	if previous == nil || previous.baseID != o.baseID || previous.facts.Instance != o.facts.Instance || len(previous.matched) == 0 {
		return nil
	}
	old := previous.matched
	i := sort.Search(len(old), func(i int) bool { return old[i].head.H >= previous.auditedH })
	if i == 0 {
		i = len(old)
	}
	o.auditedH = old[i-1].head.H
	reused := make([]*finalizedMatch, len(o.facts.FinalizedRecords))
	for i := range o.facts.FinalizedRecords {
		r := &o.facts.FinalizedRecords[i]
		for len(old) != 0 && old[0].head.H < r.Head.H {
			old = old[1:]
		}
		if len(old) == 0 {
			break
		}
		if old[0].head.H == r.Head.H && r.Head.H != o.auditedH && old[0].matches(r) {
			reused[i] = old[0]
		}
	}
	return reused
}

func (b settlementBackend) facts() *protocol.SettlementFacts {
	if b.current == nil {
		return nil
	}
	if o := b.current.Load(); o != nil {
		return &o.facts
	}
	return nil
}

func (o *settlementObservation) schedule(height uint64) {
	o.next = 0
	for _, a := range []*protocol.BlockAnchor{o.facts.Finalized, o.facts.Safe} {
		if a != nil && a.H > height && (o.next == 0 || a.H < o.next) {
			o.next = a.H
		}
	}
	if len(o.pending) > 0 && (o.next == 0 || o.pending[0].Head.H < o.next) {
		o.next = o.pending[0].Head.H
	}
}

// ExecutionAnchors reads no history rows in steady state. If material for
// the newly installed suffix was unavailable, retry the full projection
// until the next successful publication. Never cache absence on a read error.
func (h *History) ExecutionAnchors() (protocol.ExecutionAnchors, error) {
	if h.settlement.current == nil {
		return h.snapshotView().ExecutionAnchors(), nil
	}
	o := h.settlement.current.Load()
	if o == nil {
		return h.snapshotView().ExecutionAnchors(), nil
	}
	if o.next != 0 && o.next <= h.head.H {
		v, err := h.projectSettlement(o.facts, nil, nil)
		return v.ExecutionAnchors(), err
	}
	var safe, finalized *protocol.Head
	if o.safe != nil && h.hasConsensusHeight(o.safe.H) {
		safe = new(*o.safe)
	}
	if a := o.facts.Finalized; a != nil {
		if h.hasConsensusHeight(a.H) {
			if o.tip != nil {
				finalized = new(*o.tip)
			}
		} else if a.H > h.head.H {
			i := sort.Search(len(o.matched), func(i int) bool { return o.matched[i].head.H > h.head.H })
			if i > 0 && h.hasConsensusHeight(o.matched[i-1].head.H) {
				finalized = new(o.matched[i-1].head)
			}
		}
	}
	if h.base != nil && (finalized == nil || finalized.H < h.base.Head.H) {
		finalized = new(h.base.Head)
	}
	return protocol.NewExecutionAnchors(safe, finalized), nil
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

// SettlementCheck reports the last full check or failed publication.
// FirstH and LastH delimit the requested local records, including on error.
type SettlementCheck struct {
	Observed           time.Time
	AtH, FirstH, LastH uint64
	Error              string `json:",omitempty"`
}

func (h *History) LastSettlementCheck() *SettlementCheck {
	return h.settlement.check.Load()
}

func (h *History) recordSettlementCheck(facts protocol.SettlementFacts, err error) {
	check := &SettlementCheck{AtH: h.head.H, Observed: time.Now()}
	found := false
	for i := range facts.FinalizedRecords {
		at := facts.FinalizedRecords[i].Head.H
		if h.hasConsensusHeight(at) {
			if !found || at < check.FirstH {
				check.FirstH = at
			}
			found = true
			check.LastH = max(check.LastH, at)
		}
	}
	if err != nil {
		check.Error = err.Error()
	}
	h.settlement.check.Store(check)
}

// PublishSettlement installs an immutable view from the local L1 verifier.
func (n *Node) PublishSettlement(view protocol.SettlementFacts) (err error) {
	n.runtime.coordinator.Lock()
	defer n.runtime.coordinator.Unlock()
	history := *n.runtime.published.Load()
	// State rotation adds a durable AcceptedID. Revalidate the whole set
	// against that checkpoint before reusing any local matches.
	trust, _ := history.StateCheckpointTrust()
	observation := &settlementObservation{facts: view, baseID: trust.AcceptedID}
	writes := n.runtime.historyWrites()
	var reused []*finalizedMatch
	if check := history.LastSettlementCheck(); writes == n.runtime.matchedAt && (check == nil || check.Error == "") {
		reused = observation.reuse(history.settlement.current.Load())
	}
	defer func() {
		if reused == nil || err != nil {
			history.recordSettlementCheck(view, err)
		}
	}()
	projected, err := n.projectUnderCoordinator(history, view, observation, reused)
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
	observation.facts.DAFinalized = projected.DAFinalized
	observation.safe = projected.Safe
	if view.Finalized != nil && history.hasConsensusHeight(view.Finalized.H) {
		observation.tip = projected.Finalized
	}
	slices.SortFunc(observation.matched, func(a, b *finalizedMatch) int { return cmp.Compare(a.head.H, b.head.H) })
	slices.SortStableFunc(observation.pending, func(a, b *protocol.FinalizedRange) int { return cmp.Compare(a.Head.H, b.Head.H) })
	observation.schedule(history.head.H)
	history.cacheDA(projected)
	history.settlementSample = &SettlementSample{AtH: history.head.H, Observed: time.Now(), Safe: projected.Safe, Finalized: projected.Finalized}
	n.runtime.matchedAt = writes
	history.settlement.current.Store(observation)
	n.runtime.published.Store(&history)
	return nil
}

// HaltSettlement persists two conflicting authenticated settlement facts.
func (n *Node) HaltSettlement(evidence []byte) error {
	return n.persistSettlementConflict(evidence)
}

func (n *History) SettlementView() (protocol.SettlementView, error) {
	if view := n.settlement.facts(); view != nil {
		projected, err := n.projectSettlement(*view, nil, nil)
		n.recordSettlementCheck(*view, err)
		return projected, err
	}
	return n.snapshotView(), nil
}

func (n *History) projectSettlement(view protocol.SettlementFacts, index *settlementObservation, reused []*finalizedMatch) (protocol.SettlementView, error) {
	var empty protocol.SettlementView
	if view.Network != n.image.NetworkInstanceID() || view.Genesis != n.image.Commitments.GenesisBlockID || view.Instance == (common.Hash{}) {
		return empty, errors.New("wrong settlement view identity")
	}
	if (view.Finalized != nil) != (view.FinalizedID != (common.Hash{})) || (view.Accepted != nil) != (view.AcceptedID != (common.Hash{})) || (view.Safe != nil) != (view.SafeID != (common.Hash{})) {
		return empty, errors.New("missing accepted identity")
	}
	if err := n.checkFinalizedIdentities(view, reused, index); err != nil {
		return empty, err
	}
	if err := n.checkFinalizedRecords(view, index, reused); err != nil {
		return empty, err
	}
	selectInstalled(&view, n.head.H)
	if view.Safe != nil && n.outboxDomain != (common.Hash{}) && view.SafeOutbox == nil {
		return empty, errors.New("missing Safe Outbox checkpoint")
	}
	out := protocol.SettlementView{
		Network: view.Network, Instance: view.Instance, Genesis: view.Genesis, CanonicalView: view.CanonicalView, SafeView: view.SafeView,
		SafeID: view.SafeID, AcceptedID: view.AcceptedID, FinalizedID: view.FinalizedID,
		SafeOutbox: view.SafeOutbox, AcceptedOutbox: view.AcceptedOutbox,
		DATracking: view.DATracking, DAFinalized: view.DAFinalized,
	}
	if index == nil {
		out.FinalizedRecords = slices.DeleteFunc(slices.Clone(view.FinalizedRecords), func(r protocol.FinalizedRange) bool { return r.Head.H > n.head.H })
	}
	var err error
	out.Safe, err = n.projectAccepted(view.Safe, view.SafeOutbox)
	if err != nil {
		return empty, err
	}
	if out.Safe == nil {
		out.SafeID = common.Hash{}
	}
	out.Finalized, err = n.projectAccepted(view.Finalized, nil)
	if err != nil {
		return empty, err
	}
	if view.Finalized != nil && n.hasConsensusHeight(view.Finalized.H) && out.Finalized == nil {
		return empty, n.haltOnSettlementConflict(view)
	}
	// Apply the snapshot floor to the original observation. A newer record
	// rejected by local history must remain absent on the diagnostic RPC.
	switch a := view.Accepted; {
	case n.base != nil && (a == nil || a.H < n.base.Head.H):
		out.Accepted = n.base.Head.Observation()
		out.AcceptedID = n.base.Trust.AcceptedID
		out.AcceptedOutbox = nil
	case a != nil && !n.hasConsensusHeight(a.H):
		out.Accepted = &protocol.ObservedBlock{BlockAnchor: *a}
	case a != nil:
		local, err := n.projectAccepted(a, view.AcceptedOutbox)
		if err != nil {
			return empty, err
		}
		if local == nil {
			out.AcceptedID = common.Hash{}
			out.AcceptedOutbox = nil
		} else {
			out.Accepted = local.Observation()
		}
	}
	if b := n.base; b != nil && (out.Finalized == nil || out.Finalized.H < b.Head.H) {
		out.Finalized = new(b.Head)
		out.FinalizedID = b.Trust.AcceptedID
	}
	if !out.DATracking {
		out.DAFinalized = nil
	} else {
		out.DAFinalized = n.daHead(out)
	}
	return out, nil
}

type AnchorMatch uint8

const (
	AnchorUnavailable AnchorMatch = iota
	AnchorMismatch
	AnchorMatched
)

// MatchAnchor returns the complete installed head only on a match. A storage
// failure within coverage is distinct from a height outside this pinned view.
func (n *History) MatchAnchor(a protocol.StateAnchor) (protocol.Head, AnchorMatch, error) {
	if !n.hasConsensusHeight(a.H) {
		return protocol.Head{}, AnchorUnavailable, nil
	}
	h, err := n.Records().InstalledHeadAt(a.H)
	if err != nil {
		return protocol.Head{}, AnchorUnavailable, err
	}
	if a.BlockAnchor != h.BlockAnchor() {
		return protocol.Head{}, AnchorMismatch, nil
	}
	box, err := n.InstalledOutbox(h)
	if err != nil {
		return protocol.Head{}, AnchorUnavailable, err
	}
	if box != a.Outbox {
		return protocol.Head{}, AnchorMismatch, nil
	}
	return h, AnchorMatched, nil
}

func (n *History) projectAccepted(a *protocol.BlockAnchor, expected *protocol.OutboxCheckpoint) (*protocol.Head, error) {
	if a == nil || !n.hasConsensusHeight(a.H) {
		return nil, nil
	}
	if expected != nil {
		h, match, err := n.MatchAnchor(protocol.StateAnchor{BlockAnchor: *a, Outbox: *expected})
		if match != AnchorMatched {
			return nil, err
		}
		return &h, nil
	}
	h, err := n.Records().InstalledHeadAt(a.H)
	if err != nil || h.BlockAnchor() != *a {
		return nil, err
	}
	return &h, nil
}

func (n *History) checkFinalizedRecords(view protocol.SettlementFacts, index *settlementObservation, reused []*finalizedMatch) error {
	var foundTip bool
	if reused != nil {
		// Compact in place. At most one match is emitted per input row.
		index.matched = reused[:0]
	}
	for i := range view.FinalizedRecords {
		r := &view.FinalizedRecords[i]
		if !n.hasConsensusHeight(r.Head.H) {
			if index != nil && r.Head.H > n.head.H {
				index.pending = append(index.pending, r)
			}
			continue
		}
		if r.Outbox == nil && n.outboxDomain != (common.Hash{}) {
			return errors.New("missing finalized Outbox checkpoint")
		}
		if view.Finalized != nil && r.Head.H == view.Finalized.H && r.ID == view.FinalizedID {
			foundTip = true
		}
		if reused != nil && reused[i] != nil {
			index.matched = append(index.matched, reused[i])
			continue
		}
		h, err := n.projectAccepted(&r.Head, r.Outbox)
		if err != nil {
			return err
		}
		if h == nil {
			return n.haltOnSettlementConflict(view)
		}
		if index == nil || r.ID == (common.Hash{}) {
			continue
		}
		m := &finalizedMatch{head: *h, id: r.ID}
		if r.Outbox != nil {
			m.outbox = new(*r.Outbox)
		}
		index.matched = append(index.matched, m)
	}
	if n.outboxDomain != (common.Hash{}) && view.Finalized != nil && n.hasConsensusHeight(view.Finalized.H) && !foundTip {
		return errors.New("missing finalized Outbox record")
	}
	return nil
}

// The ID selects durable evidence for a snapshot, rotation, offline prefix
// or certificate. For a transient L1 observation retain the actual record.
type endpointIdentity struct {
	ID     common.Hash
	Source string
	Record *protocol.FinalizedRange
}

func (n *History) checkSettlementInstance(instance common.Hash) error {
	if n.base != nil && instance != n.base.Trust.Route.Instance {
		return errors.New("wrong settlement instance for snapshot")
	}
	if r := n.recovery.route.Instance; r != (common.Hash{}) && r != instance {
		return errors.New("wrong settlement instance for recovered history")
	}
	v := n.settlement.facts()
	if v != nil && v.Instance != instance {
		return errors.New("wrong settlement instance for local L1 view")
	}
	if v != nil || n.base != nil || n.recovery.route.Instance != (common.Hash{}) || n.head.H == 0 {
		return nil
	}
	// After a cold start the only deployment binding may be an online
	// certificate. The first L1 observation can be empty or disjoint from
	// its interval. Reopen one installed endpoint before accepting that view.
	it := n.cl.NewIterator([]byte(finalizedEndpointPrefix), nil)
	defer it.Release()
	if !it.Next() {
		return it.Error()
	}
	if len(it.Key()) != len(finalizedEndpointPrefix)+8 || len(it.Value()) != common.HashLength {
		return errors.New("invalid finalized endpoint locator")
	}
	h := binary.BigEndian.Uint64(it.Key()[len(finalizedEndpointPrefix):])
	_, err := n.certificateIdentity(instance, h, common.Hash(it.Value()))
	return err
}

// Compare only exact endpoints on this network and Settlement instance.
// Coverage, replay cursors and an unverified certificate locator carry no
// authority. Different registrations can authenticate the same AcceptedID.
func (n *History) conflictingEndpoint(instance common.Hash, h uint64, id common.Hash) (*endpointIdentity, error) {
	if id == (common.Hash{}) {
		return nil, errors.New("missing finalized record identity")
	}
	for _, base := range []*installedBase{n.base, n.historyBase} {
		if base != nil && h == base.Head.H && id != base.Trust.AcceptedID {
			return &endpointIdentity{ID: base.Trust.AcceptedID, Source: "snapshot"}, nil
		}
	}
	if r := n.recovery.at(h); r.end == h && h != 0 && r.id != id {
		return &endpointIdentity{ID: r.id, Source: recoveredPrefixKey}, nil
	}
	if o := n.settlement.current.Load(); o != nil {
		if r := o.endpoints[h]; r != nil && r.ID != id {
			return &endpointIdentity{ID: r.ID, Source: "L1", Record: r}, nil
		}
		if tip := o.facts.Finalized; tip != nil && tip.H == h && o.facts.FinalizedID != id {
			r := &protocol.FinalizedRange{Head: *tip, ID: o.facts.FinalizedID}
			return &endpointIdentity{ID: r.ID, Source: "L1", Record: r}, nil
		}
	}
	if h > n.head.H {
		return nil, nil
	}
	rotated, err := n.endpointID(stateAcceptedIDKey(h))
	if err != nil {
		return nil, err
	}
	if rotated != (common.Hash{}) && rotated != id {
		return &endpointIdentity{ID: rotated, Source: "state-accepted"}, nil
	}
	prior, err := n.endpointID(finalizedEndpointKey(h))
	if err != nil || prior == (common.Hash{}) || prior == id {
		return nil, err
	}
	return n.certificateIdentity(instance, h, prior)
}

func (n *History) endpointID(key []byte) (common.Hash, error) {
	if ok, err := n.cl.Has(key); err != nil || !ok {
		return common.Hash{}, err
	}
	raw, err := n.cl.Get(key)
	if err != nil || len(raw) != common.HashLength || common.Hash(raw) == (common.Hash{}) {
		return common.Hash{}, errors.Join(err, errors.New("invalid checkpoint identity"))
	}
	return common.Hash(raw), nil
}

// Reopen a certificate to establish the deployment or resolve a dispute.
// Authenticating the L1 record does not require unsigned replay approval.
func (n *History) certificateIdentity(instance common.Hash, h uint64, id common.Hash) (*endpointIdentity, error) {
	raw, err := n.cl.Get(finalityEvidenceKey(id))
	if err != nil {
		return nil, err
	}
	var f finalizedRangeEvidence
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	first, last, err := f.span()
	if err != nil || f.Record.ID != id || f.Record.Outbox == nil || f.Record.RegisteredID == (common.Hash{}) || f.Route != instance ||
		first.NetworkInstanceID != n.image.NetworkInstanceID() || last.EndHeight != h ||
		f.Record.Head.H != h || last.LastBlockID != f.Record.Head.BlockID {
		return nil, errors.Join(err, errors.New("invalid finalized endpoint locator"))
	}
	if n.coordinator.VerifyFinality == nil {
		_, err = f.Opening.CheckRecord(n.image, instance, f.Record)
	} else {
		_, err = n.coordinator.verifyFinality(n.image, &f)
	}
	if err != nil {
		return nil, err
	}
	return &endpointIdentity{ID: id, Source: "installed-finality", Record: &f.Record}, nil
}

func (n *History) checkFinalizedIdentities(view protocol.SettlementFacts, reused []*finalizedMatch, index *settlementObservation) error {
	if err := n.checkSettlementInstance(view.Instance); err != nil {
		return err
	}
	halt := func(h uint64, prior *endpointIdentity) error {
		raw, err := json.Marshal(struct {
			Height   uint64
			Prior    *endpointIdentity
			Incoming protocol.SettlementFacts
		}{h, prior, view})
		if err != nil {
			return err
		}
		return n.settlement.onConflict(raw)
	}
	check := func(h uint64, id common.Hash) error {
		prior, err := n.conflictingEndpoint(view.Instance, h, id)
		if err != nil {
			return err
		}
		if prior != nil {
			return halt(h, prior)
		}
		return nil
	}
	if view.Finalized != nil {
		if err := check(view.Finalized.H, view.FinalizedID); err != nil {
			return err
		}
	}
	// Only the initial publication builds this index. Suffix projection
	// shares it read-only with readers of the original observation.
	build := index != nil && index.endpoints == nil
	if build {
		index.endpoints = make(map[uint64]*protocol.FinalizedRange, len(view.FinalizedRecords))
	}
	for i := range view.FinalizedRecords {
		r := &view.FinalizedRecords[i]
		if r.ID == (common.Hash{}) {
			return errors.New("missing finalized record identity")
		}
		if build {
			if other := index.endpoints[r.Head.H]; other != nil && other.ID != r.ID {
				return halt(r.Head.H, &endpointIdentity{ID: other.ID, Source: "L1", Record: other})
			}
			if view.Finalized != nil && view.Finalized.H == r.Head.H && view.FinalizedID != r.ID {
				return halt(r.Head.H, &endpointIdentity{ID: view.FinalizedID, Source: "L1"})
			}
			index.endpoints[r.Head.H] = r
		}
		if reused != nil && reused[i] != nil {
			continue
		}
		if err := check(r.Head.H, r.ID); err != nil {
			return err
		}
	}
	return nil
}

func (n *History) haltOnSettlementConflict(view protocol.SettlementFacts) error {
	raw, err := json.Marshal(view)
	if err != nil {
		return err
	}
	return n.settlement.onConflict(raw)
}

// A conflict at a published height remains a conflict as the installed history
// extends. Serialize the halt with live installation and signing.
func (n *Node) persistSettlementConflict(raw []byte) error {
	n.runtime.coordinator.Lock()
	defer n.runtime.coordinator.Unlock()
	return n.haltOnConflict(raw)
}

func (n *History) hasConsensusHeight(h uint64) bool {
	return h <= n.head.H && (n.historyBase == nil || h >= n.historyBase.Head.H)
}
func (n *History) snapshotView() protocol.SettlementView {
	if n.base != nil {
		h := n.base.Head
		t := n.base.Trust
		return protocol.SettlementView{Network: t.Route.Network, Instance: t.Route.Instance, Genesis: n.image.Commitments.GenesisBlockID, Accepted: h.Observation(), Finalized: &h, AcceptedID: t.AcceptedID, FinalizedID: t.AcceptedID}
	}
	return protocol.SettlementView{}
}

func selectInstalled(view *protocol.SettlementFacts, height uint64) {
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
func (n *Node) projectUnderCoordinator(h History, v protocol.SettlementFacts, index *settlementObservation, reused []*finalizedMatch) (protocol.SettlementView, error) {
	backend := *h.installedBackend
	backend.settlement.onConflict = n.haltOnConflict
	h.installedBackend = &backend
	return h.projectSettlement(v, index, reused)
}

// DA may be ahead of the authenticated settlement floor.
type daProjection struct {
	head, floor *protocol.Head
	id          common.Hash
	retry       bool
}

// Check all newly covered endpoints even when DA tracking is disabled.
// Previously validated prefixes are immutable and can be shared with readers.
func (n *Node) refreshSettlement(view *History, previous daProjection) error {
	view.da = previous
	old := view.settlement.current.Load()
	if old == nil || old.next == 0 || old.next > view.head.H {
		return nil
	}
	o := *old
	f := o.facts
	update := protocol.SettlementFacts{
		Network: f.Network, Genesis: f.Genesis, Instance: f.Instance, DATracking: f.DATracking,
	}
	if a := f.Safe; a != nil && a.H >= old.next && a.H <= view.head.H {
		update.Safe, update.SafeID, update.SafeOutbox = a, f.SafeID, f.SafeOutbox
	}
	if a := f.Finalized; a != nil && a.H >= old.next {
		update.Finalized, update.FinalizedID = a, f.FinalizedID
	}
	for len(o.pending) > 0 && o.pending[0].Head.H <= view.head.H {
		update.FinalizedRecords = append(update.FinalizedRecords, *o.pending[0])
		o.pending = o.pending[1:]
	}
	projected, err := n.projectUnderCoordinator(*view, update, &o, nil)
	if err != nil {
		view.da.retry = f.DATracking
		return err
	}
	if update.Safe != nil {
		o.safe = projected.Safe
	}
	if update.Finalized != nil && update.Finalized.H <= view.head.H {
		o.tip = projected.Finalized
	}
	if projected.Finalized != nil && (previous.floor == nil || projected.Finalized.H >= previous.floor.H) {
		view.cacheDA(projected)
	}
	view.da.retry = false
	o.schedule(view.head.H)
	view.settlement.current.Store(&o)
	return nil
}

func (h *History) cacheDA(projected protocol.SettlementView) {
	h.da = daProjection{}
	if projected.DATracking {
		h.da = daProjection{head: projected.DAFinalized, floor: projected.Finalized, id: projected.FinalizedID}
	}
}

// PublishedDAHead is the effective DA projection for this installation.
func (h *History) PublishedDAHead() *protocol.Head { return h.da.head }

// DAFloor reopens history only if a newly installed endpoint could not be
// projected at installation time. A subsequent publication caches the result.
func (h *History) DAFloor() (*protocol.Head, common.Hash, error) {
	if h.da.retry {
		view, err := h.SettlementView()
		return view.Finalized, view.FinalizedID, err
	}
	return h.da.floor, h.da.id, nil
}
