package l1sync

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

const (
	daHeadKey     = "da/head"
	daWorkKey     = "da/work"
	daBatchPrefix = "da/batch/"
)

// DAErrorReason is a bounded Prometheus label, shared with node telemetry.
type DAErrorReason string

const (
	daScanError    DAErrorReason = "scan"
	daProofError   DAErrorReason = "proof"
	daHistoryError DAErrorReason = "history"
	daIndexError   DAErrorReason = "index"
)

func DAErrorReasons() []DAErrorReason {
	return []DAErrorReason{daScanError, daProofError, daHistoryError, daIndexError}
}

// DAStatus is published by the single writer. Readers never touch the index.
type DAStatus struct {
	Ready            bool
	Scan, Target     uint64
	TargetHash       common.Hash
	Pending, Matched int
	LastSuccess      int64
	Errors           map[DAErrorReason]uint64
}

type daTracker struct {
	schedule               protocol.Schedule
	index                  *daIndex
	published              atomic.Pointer[DAStatus]
	status                 DAStatus
	scanRetry, repairRetry backoff
	stalledSince           time.Time
	repairPrimary          bool
	scanBase               common.Hash
	scanFrom               uint64
}

func (s *Sync) DAStatus() DAStatus {
	if p := s.da.published.Load(); p != nil {
		return *p
	}
	return DAStatus{}
}

func (d *daTracker) report() {
	status := d.status
	status.Errors = maps.Clone(status.Errors)
	d.published.Store(&status)
}

func (d *daTracker) failure(ctx context.Context, reason DAErrorReason, err error) {
	if ctx.Err() != nil {
		return
	}
	if d.status.Errors == nil {
		d.status.Errors = make(map[DAErrorReason]uint64)
	}
	d.status.Errors[reason]++
	d.report()
	telemetry.Log(ctx, slog.LevelWarn, "DA finalized synchronization failed", "reason", reason, "error", err)
}

type daPrefix struct {
	Genesis, Network, Instance common.Hash
	Head                       protocol.Head
	Proof                      publication.Point
	AcceptedID                 common.Hash
}

type daScan struct {
	Through uint64
	Target  publication.Point
	Lookup  common.Hash
}

type daWork struct {
	Base   common.Hash
	Scan   daScan
	Repair daScan
	Count  int
}

type daCandidate struct {
	Manifest  da.BatchManifest
	HintBlock uint64 `json:",omitempty"` // Latest discovery that the proof must cover.
	// A nonzero Proof means the complete bitmap was authenticated. Otherwise
	// Check distinguishes queued work from a proved incomplete publication.
	Proof          publication.Point
	Check, Matched bool
	Solo           bool
	Tail           protocol.Head
	retry          backoff // Process-local proof retry timer.
}

type daIndex struct {
	prefix                              daPrefix
	work                                daWork
	pending                             map[common.Hash]*daCandidate
	dirty                               map[common.Hash]bool
	reset, writePending, publishPending bool
	proofs, history                     []common.Hash
	missing, matched                    int
}

func (x *daIndex) remove(id common.Hash) {
	if c := x.pending[id]; c != nil {
		if c.Matched {
			x.matched--
		}
		if c.Manifest.StartHeight == 0 {
			x.missing--
		}
		delete(x.pending, id)
		x.dirty[id] = true
	}
}

func (x *daIndex) enqueue(id common.Hash, c *daCandidate) {
	switch {
	case c.Manifest.StartHeight == 0:
		x.missing++
	case c.Proof.Number != 0:
		x.history = append(x.history, id)
	case c.Check:
		x.proofs = append(x.proofs, id)
	}
}

func (s *Sync) restoreDA() error {
	if err := s.loadDA(); err != nil {
		return err
	}
	return s.publishDA()
}

func (s *Sync) loadDA() error {
	h, release := s.openHistory()
	defer release()
	records := h.Records()
	prefix := daPrefix{Genesis: records.GenesisHead().BlockID, Network: s.route.Network, Instance: s.route.Instance}
	x := &daIndex{prefix: prefix, pending: make(map[common.Hash]*daCandidate), dirty: make(map[common.Hash]bool), reset: true}
	if err := s.restorePrefix(x, h); err != nil {
		return err
	}
	s.da.index = x
	return nil
}

// A saved AcceptedID selects a specific reauthenticated endpoint.
// A matching local commit or a later L1 tip cannot replace it.
func (p daPrefix) matchesFinality(h *node.History) (bool, error) {
	if p.AcceptedID == (common.Hash{}) {
		return true, nil
	}
	floor, id, err := h.DAFloor()
	if err != nil || floor == nil || floor.H < p.Head.H {
		return false, err
	}
	if floor.H == p.Head.H {
		return id == p.AcceptedID, nil
	}
	for _, r := range h.FinalizedCandidates(p.Head.H - 1) {
		if r.Head.H == p.Head.H {
			return r.ID == p.AcceptedID, nil
		}
	}
	return false, nil
}

func (s *Sync) restorePrefix(x *daIndex, h *node.History) error {
	records := h.Records()
	var saved daPrefix
	ok, err := readDA(s, daHeadKey, &saved)
	if err != nil || !ok {
		return err
	}
	if saved.Genesis != x.prefix.Genesis || saved.Network != x.prefix.Network || saved.Instance != x.prefix.Instance ||
		saved.Head.H > records.Head().H || saved.Head.H < records.HistoryBaseHeight() {
		return nil
	}
	if saved.Head.H > 0 {
		if matches, err := saved.matchesFinality(h); err != nil || !matches {
			return err
		}
		got, err := records.InstalledHeadAt(saved.Head.H)
		if err != nil {
			return err
		}
		if got != saved.Head || saved.AcceptedID == (common.Hash{}) && (saved.Proof.Hash == (common.Hash{}) || saved.Proof.Number == 0) {
			return nil
		}
	} else if saved.Head != (protocol.Head{}) {
		return nil
	}
	// Once the prefix matches, lost suffix work must never discard it.
	x.prefix = saved
	var work daWork
	ok, err = readDA(s, daWorkKey, &work)
	if err != nil || !ok {
		return err
	}
	if work.Base != saved.Head.BlockID || !work.Scan.valid() || !work.Repair.valid() {
		return nil
	}
	ok, err = s.restoreCandidates(x, work.Count)
	if err != nil {
		return err
	}
	if !ok {
		clear(x.pending)
		return nil
	}
	x.reset, x.work = false, work
	return nil
}

func (c daScan) valid() bool {
	return c == (daScan{}) || (c.Through <= c.Target.Number && c.Target.Hash != (common.Hash{}))
}

func readDA[T daPrefix | daWork](s *Sync, key string, out *T) (bool, error) {
	exists, err := s.db.Has([]byte(key))
	if err != nil || !exists {
		return false, err
	}
	raw, err := s.db.Get([]byte(key))
	if err != nil {
		return false, err
	}
	return json.Unmarshal(raw, out) == nil, nil
}

func (s *Sync) restoreCandidates(x *daIndex, count int) (bool, error) {
	iter := s.db.NewIterator([]byte(daBatchPrefix), nil)
	defer iter.Release()
	for iter.Next() {
		var c daCandidate
		key := iter.Key()[len(daBatchPrefix):]
		if len(key) != common.HashLength || json.Unmarshal(iter.Value(), &c) != nil {
			return false, nil
		}
		id := common.BytesToHash(key)
		if c.Manifest.StartHeight != 0 {
			got, err := c.Manifest.ID()
			if err != nil || got != id || c.Manifest.NetworkInstanceID != s.route.Network || !c.Manifest.ValidPublicationRange(s.da.schedule) || c.Manifest.BlobCount() == 0 {
				return false, nil
			}
		} else if c.Manifest != (da.BatchManifest{}) || c.Matched || c.Check || c.Proof.Number != 0 {
			return false, nil
		}
		if c.Proof.Number != 0 && (c.Proof.Hash == (common.Hash{}) || c.Check) {
			return false, nil
		}
		if c.Matched && (c.Proof.Number == 0 || c.Tail.H != c.Manifest.EndHeight || c.Tail.BlockID != c.Manifest.LastBlockID) {
			return false, nil
		}
		// A persisted tail does not authenticate all the local Replay rows.
		// Rebuild each pending Batch on its first match after restart. The
		// authenticated bitmap remains usable without another L1 query.
		c.Matched, c.Tail = false, protocol.Head{}
		x.pending[id] = &c
	}
	if err := iter.Error(); err != nil {
		return false, err
	}
	if len(x.pending) != count {
		return false, nil
	}
	for id, c := range x.pending {
		x.enqueue(id, c)
	}
	return true, nil
}

// A suffix can be discarded independently of a valid prefix. Only changed
// candidate rows are rewritten, including when an old partial Batch wakes up.
func (s *Sync) commitDA() error {
	x := s.da.index
	updates := s.db.NewBatch()
	defer updates.Close()
	if x.reset {
		if err := updates.DeleteRange([]byte("da/"), []byte("da0")); err != nil {
			return err
		}
	}
	x.work.Count, x.work.Base = len(x.pending), x.prefix.Head.BlockID
	put := func(key []byte, value any) error {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return updates.Put(key, raw)
	}
	if err := put([]byte(daHeadKey), x.prefix); err != nil {
		return err
	}
	if err := put([]byte(daWorkKey), x.work); err != nil {
		return err
	}
	for id := range x.dirty {
		key := append([]byte(daBatchPrefix), id[:]...)
		if c := x.pending[id]; c != nil {
			if err := put(key, c); err != nil {
				return err
			}
		} else if err := updates.Delete(key); err != nil {
			return err
		}
	}
	if err := updates.Write(); err != nil {
		return err
	}
	if err := s.db.SyncKeyValue(); err != nil {
		return err
	}
	clear(x.dirty)
	x.reset, x.writePending = false, false
	return nil
}

func (s *Sync) publishDA() error {
	d := &s.da
	x := d.index
	// The index has already been restored or synced. Its cursor and
	// backlog remain valid if the node cannot publish the new Head.
	d.status.Ready = true
	d.status.Scan, d.status.Pending, d.status.Matched = x.work.Scan.Through, len(x.pending), x.matched
	d.report()
	head := x.prefix.Head
	if head.H > 0 {
		s.mu.Lock()
		current := s.view.DAFinalized
		s.mu.Unlock()
		if current == nil || *current != head {
			if err := s.publish(func(v *protocol.SettlementFacts) { v.DAFinalized = &head }); err != nil {
				x.publishPending = true
				return errors.Join(errors.New("publish DA prefix"), err)
			}
		}
	}
	x.publishPending = false
	return nil
}
