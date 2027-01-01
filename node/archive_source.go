package node

import (
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Source observations belong to a single tentative replay. A CL-only
// UPDATE authenticates an interval even though Published does not advance.
// Keep these openings out of exported cursors and pruning checkpoints.
type observedInterval struct {
	parent, child l1source.Anchor
	history       *l1source.History
	read          func() ([]byte, error)
	prev          *observedInterval
}
type sourceTrail struct {
	published, candidate *observedInterval
	// An authenticated tip can arrive without usable ancestry. Keep only
	// its evidence until a complete interval accounts for it.
	unlinked *observedInterval
}

// observe runs before L2 admission. Only a complete interval can cover
// older tips. A rejected L2 plan or Witness leaves these facts intact.
func (t *sourceTrail) observe(parent, child l1source.Anchor, h *l1source.History, ancestry error) error {
	if child.BeaconSlot <= parent.BeaconSlot {
		return nil
	}
	complete := validInterval(parent, child, ancestry)
	var pending *observedInterval
	for p := t.unlinked; p != nil; p = p.prev {
		order, err := child.CompareFinalized(p.child)
		if err != nil || complete && order > 0 && !h.Contains(p.child) {
			return &sourceContradiction{prior: p, parent: parent, incoming: h}
		}
		if !complete && order == 0 {
			return nil
		}
		if complete && order < 0 {
			keep := *p
			keep.prev = pending
			pending = &keep
		}
	}
	if complete {
		t.unlinked = pending
		t.advance(parent, child, h, false)
	} else if t.candidate == nil || t.candidate.child.BeaconSlot < child.BeaconSlot {
		t.unlinked = &observedInterval{parent: parent, child: child, history: &l1source.History{Evidence: h.Evidence}, prev: t.unlinked}
	}
	return nil
}

func (t *sourceTrail) advance(parent, child l1source.Anchor, h *l1source.History, published bool) {
	if h == nil {
		return
	}
	just := &observedInterval{parent: parent, child: child, history: h}
	if published {
		just.prev = t.published
		t.published = just
		if t.candidate != nil && t.candidate.child.BeaconSlot <= child.BeaconSlot {
			t.candidate = nil
		}
	} else if t.candidate == nil || t.candidate.child.BeaconSlot < child.BeaconSlot {
		t.candidate = just
	}
}

// IndexPublishedSource replaces an in-memory opening with a reference
// to its private staging row. Keep only the unpublished candidate hot.
// The reader must remain valid until the tentative replay is reconciled.
func (c *ArchiveCursor) IndexPublishedSource(read func() ([]byte, error)) {
	c.sources.indexPublished(read)
}

func (t *sourceTrail) indexPublished(read func() ([]byte, error)) {
	if t.published == nil {
		return
	}
	latest := *t.published
	latest.history, latest.read = nil, read
	t.published = &latest
}

// Reopen only for an out-of-order observation or an actual contradiction.
// Detach the evidence from the staging file before reporting a conflict.
func (i *observedInterval) open() (*observedInterval, error) {
	if i == nil || i.read == nil {
		return i, nil
	}
	raw, err := i.read()
	if err != nil {
		return nil, err
	}
	var h l1source.History
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, err
	}
	return &observedInterval{parent: i.parent, child: i.child, history: &h}, nil
}

// ResumeAfterSnapshot changes from a reconstructed proof prefix to the
// installed chain. A CL-only observation above the published anchor is
// still evidence, even though the snapshot exposes only the latter.
func (v *History) ResumeAfterSnapshot(prefix, installed ArchiveCursor) (ArchiveCursor, error) {
	if v.historyBase == nil || prefix.Head != v.historyBase.Head {
		return ArchiveCursor{}, errors.New("reconstructed proof prefix differs from authenticated snapshot")
	}
	if c := prefix.sources.candidate; c != nil && c.child.BeaconSlot > installed.Published.BeaconSlot {
		installed.sources.candidate = c
	}
	for p := prefix.sources.unlinked; p != nil; p = p.prev {
		if p.child.BeaconSlot > installed.Published.BeaconSlot {
			keep := *p
			keep.prev = installed.sources.unlinked
			installed.sources.unlinked = &keep
		}
	}
	return installed, nil
}

// The immutable pair, not an error string or a remote cursor, is the
// evidence passed across the download / installation boundary.
type sourceContradiction struct {
	prior    *observedInterval
	parent   l1source.Anchor
	incoming *l1source.History
}

func (*sourceContradiction) Error() string { return l1source.ErrFinalityConflict.Error() }
func (*sourceContradiction) Unwrap() error { return l1source.ErrFinalityConflict }

func (t sourceTrail) compare(parent, child l1source.Anchor, h *l1source.History, err error) error {
	if child.BeaconSlot == 0 {
		return err
	}
	if errors.Is(err, l1source.ErrFinalityConflict) {
		prior, readErr := t.published.open()
		if readErr != nil {
			return readErr
		}
		return &sourceContradiction{prior: prior, parent: parent, incoming: h}
	}
	if child.BeaconSlot <= parent.BeaconSlot {
		for interval := t.published; interval != nil; interval = interval.prev {
			if child.BeaconSlot <= interval.parent.BeaconSlot {
				continue
			}
			known, readErr := interval.open()
			if readErr != nil {
				return readErr
			}
			if _, check := known.history.CheckEndpoint(child); errors.Is(check, l1source.ErrFinalityConflict) {
				return &sourceContradiction{prior: known, parent: parent, incoming: h}
			}
			break
		}
	} else if prior := t.candidate; prior != nil {
		if conflict := prior.compare(parent, child, h, err); conflict != nil {
			return conflict
		}
	}
	return err
}

// Both endpoints are authenticated. Only a complete interval spanning the
// earlier observation can disprove its ancestry. The two intervals may start
// at different parents after a tentative publication.
func (prior *observedInterval) compare(parent, child l1source.Anchor, incoming *l1source.History, ancestry error) error {
	if child.BeaconSlot <= prior.parent.BeaconSlot {
		return nil
	}
	var err error
	if validInterval(parent, child, ancestry) && prior.history.Evidence.Light.Data.Finalized.Beacon.Slot > parent.BeaconSlot {
		_, err = incoming.CompareInterval(prior.history)
	} else {
		_, err = prior.history.CheckEndpoint(child)
	}
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return &sourceContradiction{prior: prior, parent: parent, incoming: incoming}
	}
	return nil
}

// A rejected opening is a reason to check the same installed height. Only
// the live record and independently authenticated History can establish a halt.
type rejectedReplayHistory struct {
	height  uint64
	history *l1source.History
	cause   error
}

func (e *rejectedReplayHistory) Error() string { return e.cause.Error() }
func (e *rejectedReplayHistory) Unwrap() error { return e.cause }

// ConfirmRecoveryFailure runs before any source retry or publication of a
// temporary recovery. Reauthenticate both sides independently of L2 admission.
func (n *Node) ConfirmRecoveryFailure(cause error) error {
	rejected, overlap := errors.AsType[*rejectedReplayHistory](cause)
	if !overlap && !errors.Is(cause, l1source.ErrFinalityConflict) {
		return cause
	}
	var record protocol.ReplayRecord
	var readErr error
	if overlap {
		view := n.History()
		overlap = rejected.height >= view.Records().FirstRecord() && rejected.height <= view.Head().H
		if overlap {
			record, readErr = view.Records().InstalledReplay(rejected.height)
		}
	}
	n.runtime.coordinator.Lock()
	defer n.runtime.coordinator.Unlock()
	if overlap && readErr == nil {
		if err := n.checkReplayHistory(rejected.history, &record); errors.Is(err, consensus.ErrSafetyHalt) {
			return errors.Join(cause, err)
		}
	}
	// Missing local material never cancels an independently authenticated
	// contradiction retained while reading a base bundle.
	return errors.Join(n.confirmRecoveryFailure(cause), readErr)
}

func (n *Node) confirmRecoveryFailure(cause error) error {
	if n.halted {
		return errors.Join(cause, consensus.ErrSafetyHalt)
	}
	conflict, ok := errors.AsType[*sourceContradiction](cause)
	if !ok {
		return cause
	}
	incoming := conflict.incoming
	if prior := conflict.prior; prior != nil {
		if err := n.confirmHistoryPair(prior, conflict.parent, incoming); err != nil {
			// A temporary installer must be able to forward both openings
			// to its live owner even after it has halted locally.
			return errors.Join(cause, err)
		}
	}
	// A saved cursor is never authority. Compare the authenticated
	// endpoint with local Genesis, installed History and staged observations.
	if _, err := n.working().verifySourceHistory(incoming, common.Hash{}, n.haltSource); errors.Is(err, consensus.ErrSafetyHalt) {
		return err
	}
	return errors.New("archive History conflict not confirmed")
}

// Only independently authenticated openings can establish a conflict.
// An invalid or unrelated replacement is an ordinary recovery failure.
func (n *Node) confirmHistoryPair(prior *observedInterval, parent l1source.Anchor, incoming *l1source.History) error {
	auth := n.image.SourceAuthority()
	end, err := prior.history.Successor(auth, prior.parent)
	if end.BeaconSlot == 0 || prior.child.BeaconSlot != 0 && end.Finality != prior.child.Finality {
		return errors.New("unverified earlier History")
	}
	// Only a complete prior interval can authenticate a temporary
	// publication inside it. A detached tip still authenticates itself.
	complete := validInterval(prior.parent, end, err)
	interior := complete && parent.BeaconSlot > prior.parent.BeaconSlot && prior.history.Contains(parent)
	if complete && !interior {
		parent = prior.parent
	}
	child, ancestry := incoming.Successor(auth, parent)
	if child.BeaconSlot == 0 {
		return errors.New("unverified incoming History")
	}
	order, conflict := child.CompareFinalized(end)
	switch {
	case conflict != nil:
		return n.haltHistoryPair(prior, parent, incoming)
	case order < 0 && complete:
		if n.intervalContradicts(prior.history, prior.parent, child, false) {
			return n.haltHistoryPair(prior, parent, incoming)
		}
	case order > 0 && validInterval(parent, child, ancestry):
		if n.intervalContradicts(incoming, parent, end, interior) {
			return n.haltHistoryPair(prior, parent, incoming)
		}
	case order > 0:
		// A later opening can contradict the earlier authenticated tip
		// directly even when its supplied parent did not verify.
		if _, check := incoming.Successor(auth, end); errors.Is(check, l1source.ErrFinalityConflict) {
			return n.haltHistoryPair(prior, end, incoming)
		}
	}
	return nil
}

// The ancestry omits its starting parent. A cursor can supply the right
// root with a wrong slot. Only a known parent proves coverage of skipped
// slots below the oldest supplied Beacon header.
func (n *Node) intervalContradicts(h *l1source.History, parent, tip l1source.Anchor, interior bool) bool {
	if tip.BeaconSlot <= parent.BeaconSlot {
		return false
	}
	if covered, err := h.CheckCoveredEndpoint(tip); covered {
		return errors.Is(err, l1source.ErrFinalityConflict)
	}
	if interior {
		return true
	}
	for _, known := range []l1source.Anchor{n.source.parent, n.image.Anchor()} {
		if order, err := parent.CompareFinalized(known); err == nil && order == 0 {
			return true
		}
	}
	return false
}

func (n *Node) haltHistoryPair(prior *observedInterval, parent l1source.Anchor, incoming *l1source.History) error {
	raw, err := json.Marshal(struct {
		Prior, Incoming             *l1source.History
		PriorParent, IncomingParent l1source.Anchor
	}{prior.history, incoming, prior.parent, parent})
	if err != nil {
		return err
	}
	return n.haltOnConflict(raw)
}

// Successor also checks ancestry for a Beacon advance at the same EL
// block. This is evidence even though it cannot advance publication.
func validInterval(parent, child l1source.Anchor, err error) bool {
	return child.BeaconSlot > parent.BeaconSlot && (err == nil || errors.Is(err, l1source.ErrNotSuccessor))
}

// A fork or an overlap check can have a different parent from its installer.
func (n *installer) checkReplayObservation(parent, child l1source.Anchor, h *l1source.History, ancestry error) error {
	return n.checkSourceObservation(n.source, parent, child, h, ancestry)
}

func (v *History) checkArchiveObservation(parent, child l1source.Anchor, h *l1source.History, ancestry error) error {
	return v.checkSourceObservation(v.publishedSource, parent, child, h, ancestry)
}

// Check before admission of the L2 input. Otherwise a retry could conceal a
// contradiction with an observation that has yet to enter the published chain.
func (v *History) checkSourceObservation(live sourceState, parent, child l1source.Anchor, h *l1source.History, ancestry error) error {
	if child.BeaconSlot == 0 {
		return nil
	}
	// Staged and rolling observations belong to the installed view. A
	// download can advance several times before that view changes.
	if child.BeaconSlot <= live.parent.BeaconSlot {
		return v.checkPublishedObservation(child, h)
	}
	check := func(known *l1source.History) error {
		prior := observedInterval{parent: live.parent, history: known}
		return prior.compare(parent, child, h, ancestry)
	}
	raw, err := storage.ReplayCandidate(v.cl, live.parent.BeaconSlot)
	if err != nil {
		return err
	}
	if raw != nil {
		var installed l1source.History
		if err := json.Unmarshal(raw, &installed); err != nil {
			return err
		}
		// A later publication can cover a prefix of this CL-only interval.
		installed = installed.TrimAncestry(live.parent)
		if err := check(&installed); err != nil {
			return err
		}
	}
	latest, ok, err := storage.LatestObservedSource(v.cl, live.parentRoot)
	if err != nil {
		return err
	}
	if ok {
		prior, err := readSourceHistory(v.cl, live.parent, live.parentRoot, latest)
		if err != nil {
			return err
		}
		if err := check(&prior); err != nil {
			return err
		}
	}
	rolling, err := v.collection.LatestWitness(live.parentRoot)
	if err != nil || rolling == nil {
		return err
	}
	return check(rolling)
}

// A delayed endpoint can contradict an intermediate published interval.
func (v *History) checkPublishedObservation(child l1source.Anchor, h *l1source.History) error {
	raw, err := storage.PublishedSource(v.cl, child.BeaconSlot)
	if errors.Is(err, storage.ErrPublishedSourceMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	var known l1source.History
	if err := json.Unmarshal(raw, &known); err != nil {
		return err
	}
	if _, err = known.CheckCoveredEndpoint(child); errors.Is(err, l1source.ErrFinalityConflict) {
		return &sourceContradiction{incoming: h}
	}
	return err
}
