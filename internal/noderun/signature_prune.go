package noderun

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// An audit replays the full prefix from each mount. It also checks redundancy
// when the network is idle and no new settlement range can be reclaimed.
const archiveAuditInterval = time.Hour

func (s *service) maintainSignatureHistory(ctx context.Context) {
	ticker := time.NewTicker(historyRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.signatureWake:
		}
		if err := s.runSignatureMaintenance(ctx, false); err != nil && !errors.Is(err, errPruneBusy) {
			telemetry.Log(ctx, slog.LevelWarn, "signature maintenance waiting", "reason", err.Error())
		}
	}
}

// Both automatic passes wake together and may take longer than a tick.
// Queue them so a busy archive check cannot starve the other pass.
func (s *service) lockArchiveMaintenance(ctx context.Context, manual bool) error {
	if manual {
		if !s.signatureMaintenance.TryLock() {
			return errPruneBusy
		}
	} else {
		s.signatureMaintenance.Lock()
	}
	if err := ctx.Err(); err != nil {
		s.signatureMaintenance.Unlock()
		return err
	}
	return nil
}

func (s *service) verifyRecoveryArchives(ctx context.Context, view *node.History, target protocol.FinalizedRange) (node.RecoveredHistory, error) {
	return recoveryarchive.VerifyPair(ctx, s.image, s.retention.SettlementRoute, s.retention.SignatureArchives, target, view, func(conflict node.RecoveryConflict) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.revokeOnHalt(s.node.HaltFromRecovery(conflict))
	})
}

func (s *service) maintainSignatures(ctx context.Context, manual bool) (bool, error) {
	if err := s.lockArchiveMaintenance(ctx, manual); err != nil {
		return false, err
	}
	defer s.signatureMaintenance.Unlock()
	view := s.node.History()
	p, err := view.SignatureProgress()
	if err != nil {
		return false, err
	}
	first := view.Records().FirstRecord()
	if first == 0 {
		return false, nil
	}
	through := max(p.Through, first-1)
	if s.signer != nil {
		through = min(through, s.signer.RetiredThrough())
	}
	target, audit, err := s.signatureTarget(view, p, through, manual)
	if err != nil || target.Head.H == 0 {
		return false, err
	}
	recovered, err := s.verifyRecoveryArchives(ctx, view, target)
	if err != nil {
		return false, err
	}
	coverage := recovered.Coverage
	settled, _, _ := coverage.Settlement()
	s.lastSignatureAudit = time.Now()
	if audit {
		return false, nil
	}
	if settled.First().StartHeight-1 != through {
		return false, errors.New("gap in recoverable settlement ranges")
	}
	return s.reclaimSignatures(ctx, view, p, coverage)
}

func (s *service) signatureTarget(view *node.History, p node.SignatureProgress, through uint64, manual bool) (protocol.FinalizedRange, bool, error) {
	head := view.Head()
	var target protocol.FinalizedRange
	for _, f := range view.FinalizedCandidates(through) {
		if f.Head.H <= head.H && head.H-f.Head.H >= s.retention.SignatureHistory && (target.Head.H == 0 || f.Head.H < target.Head.H) {
			target = f
		}
	}
	audit := target.Head.H == 0
	if audit {
		if p.Through == 0 || !manual && time.Since(s.lastSignatureAudit) < archiveAuditInterval {
			return target, true, nil
		}
		for _, f := range view.FinalizedCandidates(p.Through - 1) {
			if f.Head.H == p.Through && f.ID == p.AcceptedID {
				target = f
				break
			}
		}
		if target.Head.H == 0 {
			return target, true, errors.New("missing finalized history for archive audit")
		}
	}
	return target, audit, nil
}

func (s *service) reclaimSignatures(ctx context.Context, view *node.History, p node.SignatureProgress, coverage da.RecoveryCoverage) (bool, error) {
	settled, _, _ := coverage.Settlement()
	// The heights of the settlement are attached and reclaimed together.
	m := da.BatchManifest{StartHeight: settled.First().StartHeight, EndHeight: settled.Last().EndHeight}
	release, err := s.pin(ctx)
	if err != nil {
		return false, err
	}
	attach, err := s.node.PrepareFinalizedHistory(ctx, settled)
	// The prepared attachment rechecks the installed prefix on commit.
	// Drop the reader before queuing for exclusive access.
	release()
	if err != nil {
		return false, err
	}
	var changed, compaction, retired bool
	err = s.pruneHistoryRange(ctx, "signature_prune", m.StartHeight, m.EndHeight, func(w chainWriter) error {
		if err := w.attachFinalized(ctx, m.EndHeight, attach); err != nil {
			return err
		}
		if err := s.checkSignatureDuties(coverage, s.retention.SignatureHistory); err != nil {
			return err
		}
		var gc, retirement error
		if p.Through < m.EndHeight {
			gc = s.node.PruneSignatureBatch(ctx, coverage, s.retention.SignatureHistory)
			changed = gc == nil
			compaction = changed
		}
		if s.signer != nil && s.signer.RetiredThrough() < m.EndHeight && !s.node.Halted() {
			retirement = s.node.ReconcileSigningBatch(s.signer, coverage, s.retention.SignatureHistory, true)
			retired = retirement == nil
			changed = changed || retired
		}
		return errors.Join(gc, retirement)
	})
	if compaction {
		delta, compactErr := view.CompactSignatureHistory(m.StartHeight, m.EndHeight)
		s.statusMu.Lock()
		s.lastSignatureDiskDelta = delta
		s.statusMu.Unlock()
		err = errors.Join(err, compactErr)
	}
	if retired {
		delta, compactErr := storage.MeasureCompaction(s.signerJournal, s.signer.CompactJournal)
		s.statusMu.Lock()
		s.lastSignerDiskDelta = delta
		s.statusMu.Unlock()
		err = errors.Join(err, compactErr)
	}
	return changed, err
}

func (s *service) checkSignatureDuties(coverage da.RecoveryCoverage, window uint64) error {
	if s.signer != nil {
		if err := s.revokeOnHalt(s.node.CheckSigningHistory(s.signer)); err != nil {
			return err
		}
		return s.node.ReconcileSigningBatch(s.signer, coverage, window, false)
	}
	cfg, err := jsonfile.Read[OperatorConfig](filepath.Join(s.dataDir, OperatorConfigFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if cfg.SignerJournal == "" {
		_, err = os.Stat(filepath.Join(s.dataDir, defaultSignerJournal)) // #nosec G703 -- fixed journal directory under the selected node root.
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	return errors.Join(err, errors.New("offline signer journal requires duty reconciliation"))
}

func (s *service) runSignatureMaintenance(ctx context.Context, manual bool) error {
	changed, err := s.maintainSignatures(ctx, manual)
	s.statusMu.Lock()
	s.historyStatus.SignatureWaiting = errorText(err)
	s.statusMu.Unlock()
	if changed && err == nil {
		s.signalHistory()
	}
	return err
}
