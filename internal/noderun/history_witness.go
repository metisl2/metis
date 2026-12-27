package noderun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Select a complete settlement after the imported history base or the last
// receipt. Rotating state and retiring other witnesses leave both unchanged.
func historyWitnessTarget(records []protocol.FinalizedRange, p node.HistoryProgress, first, head, window uint64, audit bool) (protocol.FinalizedRange, error) {
	var next, previous protocol.FinalizedRange
	for _, f := range records {
		h := f.Head.H
		if h == p.Through && f.ID == p.AcceptedID && f.BatchCommitment == p.BatchCommitment {
			previous = f
		}
		if window != 0 && h >= first && h > p.Through && h <= head && head-h >= window && (next.Head.H == 0 || h < next.Head.H) {
			next = f
		}
	}
	if p.Through != 0 && (previous.Head.H == 0 || p.Through < first || p.Through > head) {
		return protocol.FinalizedRange{}, fmt.Errorf("%w: missing finalized history for History receipt", errMaintenanceWaiting)
	}
	if next.Head.H == 0 && audit {
		return previous, nil
	}
	return next, nil
}

func (s *service) maintainHistoryWitness(ctx context.Context, manual bool) (bool, error) {
	if err := s.lockArchiveMaintenance(ctx, manual); err != nil {
		return false, err
	}
	defer s.signatureMaintenance.Unlock()
	if !s.pruning.CompareAndSwap(false, true) {
		return false, errPruneBusy
	}
	defer s.pruning.Store(false)
	view := s.node.History()
	window := s.retention.HistoryWitness
	if s.retention.Mode != HistoryFull {
		window = 0
	}
	p, err := view.HistoryProgress()
	if err != nil || window == 0 && p.Through == 0 {
		return false, err
	}
	first := view.Records().FirstRecord()
	if first == 0 {
		return false, nil
	}
	head := view.Head().H
	due := manual || time.Since(s.lastHistoryAudit) >= archiveAuditInterval
	if window > 0 && head >= first && head-first >= window || p.Through != 0 && due {
		if err := s.historyWitnessSources(); err != nil {
			return false, err
		}
	}
	target, err := historyWitnessTarget(view.FinalizedCandidates(first-1), p, first, head, window, due)
	if err != nil || target.Head.H == 0 {
		return false, err
	}
	if view.Halted() || target.RegisteredID == (common.Hash{}) {
		return false, fmt.Errorf("%w: History needs a live node and verified registration", errMaintenanceWaiting)
	}
	audit := target.Head.H == p.Through
	if audit && !s.hasHistoryArchives(p) {
		return false, fmt.Errorf("%w: configured DA or native Archives differ from the retained History receipt", errMaintenanceWaiting)
	}
	recovered, err := recoveryarchive.VerifyPair(ctx, s.image, s.retention.SettlementRoute, s.retention.SignatureArchives, target, view)
	if err != nil {
		return false, err
	}
	if recovered.Evidence == nil && !recovered.NativeOnly() {
		return false, errors.New("unrecognized History proof configuration")
	}
	manifests, _, _ := recovered.Coverage.Settlement()
	if !audit && manifests.First().StartHeight-1 != max(first-1, p.Through) {
		return false, errors.New("gap in finalized History settlements")
	}
	archives, err := s.verifyHistoryArchives(ctx, view, target.Head.H, recovered.Anchors)
	if err != nil {
		return false, err
	}
	s.lastHistoryAudit = time.Now()
	// Disabling GC or increasing the window never retires deferred objects.
	// Continue auditing the archives needed by previously released heights.
	if audit && (p.Preserved || len(p.Deferred) == 0 || window == 0 || head-p.Through < window) {
		return false, nil
	}
	return s.reclaimHistoryWitness(ctx, view, p, recovered, archives, window)
}

// An audit cannot replace the receipt used for a relay or publication.
// A new complete settlement rechecks the full prefix and binds its own pair.
func (s *service) hasHistoryArchives(p node.HistoryProgress) bool {
	for i, a := range p.Archives {
		if !slices.ContainsFunc(s.retention.SignatureArchives, func(m da.RecoveryArchive) bool {
			return m.FailureDomain == p.Domains[i]
		}) {
			return false
		}
		switch s.role {
		case ObserverRole, GatewayRole:
			if a.NativeDomain != "" || a.Peer == "" || !slices.Contains(s.archives, a.Peer) {
				return false
			}
		case SequencerRole, ValidatorRole:
			if a.Peer != "" || a.NativeDomain == "" || a.NativeDomain != p.Domains[i] {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (s *service) historyWitnessSources() error {
	if s.retention.SettlementRoute == "" {
		return fmt.Errorf("%w: History needs an approved settlement route", errMaintenanceWaiting)
	}
	if len(s.retention.SignatureArchives) != 2 {
		return fmt.Errorf("%w: History needs two independent DA archives", errMaintenanceWaiting)
	}
	switch s.role {
	case ObserverRole, GatewayRole:
		if s.signer != nil || s.role == GatewayRole && s.history == nil {
			return errors.New("missing authorized History relay")
		}
		if len(s.archives) != 2 || s.archives[0] == s.archives[1] {
			return errPruneArchives
		}
	case ValidatorRole, SequencerRole:
		if s.signer == nil {
			return errors.New("signing role requires an open journal")
		}
	default:
		return errors.New("unsupported History retention role")
	}
	return nil
}

func (s *service) reclaimHistoryWitness(ctx context.Context, view *node.History, p node.HistoryProgress, recovered node.RecoveredHistory, archives [2]node.VerifiedArchive, window uint64) (bool, error) {
	manifests, _, _ := recovered.Coverage.Settlement()
	from, to := manifests.First().StartHeight, manifests.Last().EndHeight
	if len(p.Deferred) != 0 {
		from = min(from, p.Deferred[0])
	}
	// The journal requires an installed certificate for the interval. Its
	// watermark and signature retention window are independent of this pass.
	var attach func() error
	if s.signer != nil {
		var err error
		attach, err = s.node.PrepareFinalizedHistory(ctx, manifests)
		if err != nil {
			return false, err
		}
	}
	prune, err := s.node.PrepareHistoryPrune(ctx, recovered, archives, window)
	if err != nil {
		return false, err
	}
	role := s.role
	err = s.pruneHistoryRange(ctx, "history_witness", from, to, func(w chainWriter) error {
		h := s.node.Head().H
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.node.Halted() || s.role != role || s.retention.Mode != HistoryFull || s.retention.HistoryWitness != window || window == 0 || h < to || h-to < window || (s.signer != nil) != (attach != nil) {
			return errors.New("history maintenance eligibility changed")
		}
		if attach != nil {
			if _, err := w.apply(attach); err != nil {
				return err
			}
		}
		if err := s.checkSignatureDuties(recovered.Coverage, window); err != nil {
			return err
		}
		return prune()
	})
	if err != nil {
		return false, err
	}
	if to == p.Through {
		current, err := view.HistoryProgress()
		if err != nil || current.Released == p.Released && slices.Equal(current.Deferred, p.Deferred) {
			return false, err
		}
	}
	delta, err := view.CompactHistoryWitness(from, to)
	s.statusMu.Lock()
	s.lastHistoryDiskDelta = delta
	s.statusMu.Unlock()
	return true, err
}

// Reopen both native sources from Genesis, independently of the DA restore
// and of the execution Witness cursor. Hidden signers never dial Archives.
func (s *service) verifyHistoryArchives(ctx context.Context, view *node.History, through uint64, anchors node.RecoveredAnchors) ([2]node.VerifiedArchive, error) {
	var archives [2]node.VerifiedArchive
	if s.role == ObserverRole || s.role == GatewayRole {
		replayed, err := s.verifyArchives(ctx, node.WitnessPruneProgress{}, through, 1, anchors)
		return replayed.Archives, err
	}
	var previous os.FileInfo
	for i, mounted := range s.retention.SignatureArchives {
		cursor, info, err := s.replayNativeMount(ctx, view, mounted.Root, previous, through, anchors)
		if err != nil {
			return archives, fmt.Errorf("native Archive %s: %w", mounted.FailureDomain, err)
		}
		archives[i] = node.VerifiedArchive{NativeDomain: mounted.FailureDomain, Cursor: cursor}
		previous = info
	}
	return archives, nil
}

func (s *service) replayNativeMount(ctx context.Context, view *node.History, dir string, previous os.FileInfo, through uint64, anchors node.RecoveredAnchors) (node.ArchiveCursor, os.FileInfo, error) {
	cur := view.GenesisArchiveCursor()
	if through > view.Head().H {
		return cur, nil, errPruneInterval
	}
	root, err := os.OpenRoot(filepath.Join(dir, "native"))
	if err != nil {
		return cur, nil, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Stat(".")
	if err != nil || previous != nil && os.SameFile(previous, info) {
		return cur, nil, errors.Join(err, errors.New("missing or duplicate native Archive mount"))
	}
	base, _ := view.SnapshotHead()
	for cur.Head.H < through {
		h := cur.Head.H + 1
		if err := ctx.Err(); err != nil {
			return cur, nil, err
		}
		b, err := storage.ReadReplayBundle(root, h)
		if err != nil || len(b.Source) > storage.ReplaySourceLimit {
			return cur, nil, errors.Join(err, fmt.Errorf("unavailable native bundle at height %d", h))
		}
		next, err := s.replaySignedArchiveHeight(ctx, view, base, cur, b, anchors)
		if err != nil {
			return cur, nil, err
		}
		if s.role == ValidatorRole {
			// After checking for conflicts, require the original signed
			// representation for emergency Gateway catch-up.
			signed, err := view.Records().InstalledRecord(h)
			if !errors.Is(err, storage.ErrSignedRecordUnavailable) && (err != nil || !bytes.Equal(signed, b.Record)) {
				return cur, nil, errors.Join(err, fmt.Errorf("different Validator record at height %d", h))
			}
		}
		cur = next
	}
	return cur, info, nil
}

// Called under the coordinator after a missing Source. The mount can replace
// only an UPDATE proof. Retired signatures and offline installations cannot
// acquire a signed representation through this path.
func (s *service) recoveredPublication(ctx context.Context, height uint64) (storage.SignedReplay, error) {
	var b storage.SignedReplay
	if s.role != ValidatorRole || s.signer == nil {
		return b, storage.ErrPublishedSourceMissing
	}
	p, err := s.node.HistoryProgress()
	if err != nil || height == 0 || height > p.Through {
		return b, errors.Join(err, storage.ErrPublishedSourceMissing)
	}
	signed, err := s.node.Records().InstalledRecord(height)
	if err != nil {
		return b, err
	}
	r, err := s.node.Records().InstalledReplay(height)
	if err != nil {
		return b, err
	}
	pair := s.retention.SignatureArchives
	if err := da.CheckRecoveryDomains(pair); err != nil {
		return b, errors.Join(err, storage.ErrPublishedSourceMissing)
	}
	for _, mount := range pair {
		if err := ctx.Err(); err != nil {
			return b, err
		}
		i := slices.Index(p.Domains[:], mount.FailureDomain)
		if i < 0 || p.Archives[i].NativeDomain != mount.FailureDomain || p.Archives[i].Peer != "" || p.Archives[i].Cursor.Head.H < height {
			continue
		}
		source, err := s.publicationSource(mount.Root, &r, signed)
		if err == nil {
			return storage.SignedReplay{Record: signed, Source: source}, nil
		}
		if errors.Is(err, consensus.ErrSafetyHalt) {
			return b, s.revokeOnHalt(err)
		}
	}
	return b, storage.ErrPublishedSourceMissing
}

// The coordinator is held. Authenticate a different signed header before
// allowing a fallback to another mount, even when the proof is missing.
func (s *service) publicationSource(dir string, r *protocol.ReplayRecord, signed []byte) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Join(dir, "native"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	name := strconv.FormatUint(r.Header.Height, 10)
	record, err := root.ReadFile(name + ".ssz")
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(record, signed) {
		if other, err := protocol.DecodeRecord(record); err == nil && other.Header.Height == r.Header.Height {
			if err := s.node.CheckInstalledRecordHeader(other); err != nil {
				return nil, err
			}
		}
		return nil, storage.ErrPublishedSourceMissing
	}
	source, err := root.ReadFile(name + ".history.json")
	if err != nil || len(source) > storage.ReplaySourceLimit {
		return nil, storage.ErrPublishedSourceMissing
	}
	var proof l1source.History
	if err := json.Unmarshal(source, &proof); err != nil {
		return nil, err
	}
	return source, s.node.ObserveReplayHistory(r, &proof)
}
