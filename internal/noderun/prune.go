package noderun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

const witnessPruneBatch = 16

var (
	errPruneBusy          = errors.New("history maintenance already running")
	errPruneArchives      = errors.New("waiting for two distinct Archives")
	errArchiveUnavailable = errors.New("archive unavailable")
	errPruneInterval      = errors.New("invalid installed witness interval")
)

func archiveUnavailable(ctx context.Context, id peer.ID, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %s: %w", errArchiveUnavailable, id, err)
}

// Classify transport failures at the fetch boundary, before local replay
// and verification can return errors of their own.
func archiveFetchError(ctx context.Context, id peer.ID, err error) error {
	timeout, ok := errors.AsType[net.Error](err)
	if p2p.HistoryInterrupted(err) || errors.Is(err, network.ErrNoConn) || (ok && timeout.Timeout()) {
		return archiveUnavailable(ctx, id, err)
	}
	return err
}

func (s *service) verifiedWitnessArchives(height uint64) []peer.ID {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.node.History()
	if height == 0 || height < view.Records().FirstRecord() || height > view.Head().H {
		return nil
	}
	if has, err := view.Records().HasWitness(height); err != nil || has {
		return nil
	}
	progress, err := view.WitnessPruneProgress()
	if err != nil {
		return nil
	}
	// Keep the configured slot stable if only one Archive currently covers H.
	sources := make([]peer.ID, len(s.archives))
	for _, archive := range progress.Archives {
		if i := slices.Index(s.archives, archive.Peer); i >= 0 && archive.Cursor.Head.H >= height {
			sources[i] = archive.Peer
		}
	}
	return sources
}

// replayArchive authenticates the range starting after the trusted cursor.
// A freshly imported Full first checks that the peer arrives at its snapshot.
func (s *service) replayArchive(ctx context.Context, id peer.ID, cur metisnode.ArchiveCursor, through uint64) (metisnode.ArchiveCursor, error) {
	view := s.node.History().WithContext(ctx)
	base, _ := view.SnapshotHead()
	for cur.Head.H < through {
		height := cur.Head.H + 1
		bundle, err := s.host.FetchBundle(ctx, id, height)
		if err != nil {
			if conflict := s.checkIncompleteBundle(cur, bundle); conflict != nil {
				return cur, conflict
			}
		}
		if height <= base.H && (err != nil || len(bundle.Record) == 0) {
			// A peer that released its pre-snapshot sidecars can instead restore
			// the same authenticated baseline before serving its installed suffix.
			trust, _ := view.ImportedSnapshotTrust()
			cur, err = s.recoverArchiveRange(ctx, id, trust, true, base)
			if err != nil {
				return cur, err
			}
			continue
		}
		if err != nil {
			return cur, archiveFetchError(ctx, id, err)
		}
		if len(bundle.Record) == 0 {
			cur, _, err = s.replayProvenArchiveHeight(ctx, id, cur, bundle)
			if err != nil {
				return cur, err
			}
			continue
		}
		cur, err = s.replaySignedArchiveHeight(ctx, view, base, cur, bundle)
		if err != nil {
			return cur, err
		}
	}
	return cur, nil
}

// Check the independent Source even if a page fails, an Archive record
// is malformed or its matching local proof can no longer be opened.
func (s *service) checkIncompleteBundle(cur metisnode.ArchiveCursor, b storage.ReplayBundle) error {
	if len(b.Source) != 0 {
		_, err := s.node.History().ObserveArchiveSource(cur, b.Source)
		if errors.Is(err, l1source.ErrFinalityConflict) {
			return s.confirmArchiveFailure(err)
		}
	}
	return nil
}

func (s *service) confirmArchiveFailure(err error) error {
	err = s.node.ConfirmRecoveryFailure(err)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revokeOnHalt(err)
}

func (s *service) replaySignedArchiveHeight(ctx context.Context, view *metisnode.History, base protocol.Head, cur metisnode.ArchiveCursor, bundle storage.ReplayBundle) (metisnode.ArchiveCursor, error) {
	height := cur.Head.H + 1
	r, err := protocol.DecodeRecord(bundle.Record)
	var local protocol.Head
	if err == nil {
		if r.Header.Height != height {
			err = fmt.Errorf("archive returned height %d for %d", r.Header.Height, height)
		} else {
			local, err = s.installedArchiveHead(ctx, view, base, r)
		}
	}
	if err != nil {
		if conflict := s.checkIncompleteBundle(cur, bundle); conflict != nil {
			return cur, conflict
		}
		return cur, err
	}

	cur, _, err = view.AdvanceArchiveCursor(ctx, cur, r, bundle)
	if err != nil {
		return cur, fmt.Errorf("archive replay height %d: %w", height, s.confirmArchiveFailure(err))
	}
	if local.H != 0 && cur.Head != local {
		return cur, fmt.Errorf("archive differs at height %d", height)
	}
	return cur, nil
}

func (s *service) installedArchiveHead(ctx context.Context, view *metisnode.History, base protocol.Head, r *protocol.Record) (protocol.Head, error) {
	height := r.Header.Height
	switch {
	case height < base.H || height > view.Head().H:
		return protocol.Head{}, nil
	case height == base.H:
		return base, nil
	}
	if err := s.prepareOverlap(ctx, height); err != nil {
		return protocol.Head{}, err
	}
	s.mu.Lock()
	err := s.revokeOnHalt(s.node.CheckInstalledRecordHeader(r))
	s.mu.Unlock()
	if err != nil {
		return protocol.Head{}, err
	}
	return view.Records().InstalledHeadAt(height)
}

func archiveCursor(view *metisnode.History, previous [2]metisnode.VerifiedArchive, id peer.ID) (metisnode.ArchiveCursor, error) {
	cur := view.GenesisArchiveCursor()
	for _, saved := range previous {
		if saved.Peer == id {
			cur = saved.Cursor
		}
	}
	if cur.Head.H >= view.Records().FirstRecord() && cur.Head.H != 0 {
		local, err := view.Records().InstalledHeadAt(cur.Head.H)
		if err != nil || local != cur.Head {
			return cur, errors.Join(err, errors.New("archive cursor differs from installed history"))
		}
	}
	return cur, nil
}

func (s *service) verifyArchives(ctx context.Context, progress metisnode.WitnessPruneProgress, through, recheckFrom uint64) (metisnode.WitnessPruneProgress, error) {
	if len(s.archives) != 2 || s.archives[0] == s.archives[1] {
		return progress, errPruneArchives
	}
	view := s.node.History().WithContext(ctx)
	previous := progress.Archives
	parent := sync.OnceValues(func() (metisnode.ArchiveCursor, error) {
		if recheckFrom-1 < view.StateAnchor().H {
			// The recheck must still read the overlap from each Archive
			// when local state rotation has reclaimed its parent.
			return view.GenesisArchiveCursor(), nil
		}
		return view.ArchiveCursorAt(ctx, recheckFrom-1)
	})
	for i, id := range s.archives {
		if err := s.mesh.ConnectArchive(ctx, s.host, id); err != nil {
			return progress, archiveUnavailable(ctx, id, err)
		}
		cur, err := archiveCursor(view, previous, id)
		if err != nil {
			return progress, err
		}
		// A manual deletion can move a cursor ahead of the contiguous
		// pruned prefix. Check that the Archive still serves any overlap.
		if recheckFrom != 0 && recheckFrom <= cur.Head.H {
			prefix, err := parent()
			if err != nil {
				return progress, err
			}
			if _, err := s.replayArchive(ctx, id, prefix, min(cur.Head.H, through)); err != nil {
				return progress, err
			}
		}
		cur, err = s.replayArchive(ctx, id, cur, through)
		if err != nil {
			return progress, err
		}
		progress.Archives[i] = metisnode.VerifiedArchive{Peer: id, Cursor: cur}
	}
	return progress, nil
}

func (s *service) pruneWitnesses(ctx context.Context, from, to uint64) (protocol.Head, error) {
	if !s.pruning.CompareAndSwap(false, true) {
		return protocol.Head{}, errPruneBusy
	}
	defer s.pruning.Store(false)
	view := s.node.History().WithContext(ctx)
	if from == 0 || to < from || from < view.Records().FirstRecord() || to > view.Head().H {
		return protocol.Head{}, errPruneInterval
	}
	target, err := view.Records().InstalledHeadAt(to)
	if err != nil {
		return target, err
	}
	progress, err := view.WitnessPruneProgress()
	if err != nil {
		return target, err
	}
	var pruneVerified func() error
	if s.signer == nil {
		var recheckFrom uint64
		if to > progress.Through {
			recheckFrom = max(from, progress.Through+1)
		}
		progress, err = s.verifyArchives(ctx, progress, to, recheckFrom)
		if err != nil {
			return target, err
		}
		// The pruning guard excludes state rotation throughout both audits.
		pruneVerified, err = s.node.PrepareVerifiedWitnessPrune(ctx, from, to, progress)
		if err != nil {
			return target, err
		}
	}
	remove := func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		if s.signer != nil {
			err = s.node.PruneLocalWitnesses(from, to, progress)
		} else {
			err = pruneVerified()
		}
		if err == nil {
			s.refreshHistoryRanges()
		}
		return err
	}
	if s.history != nil {
		return target, s.history.Prune(from, to, remove)
	}
	return target, remove()
}

func (s *service) autoPruneWitnesses(ctx context.Context) {
	ctx, end := telemetry.Start(ctx, "maintenance", "witness_prune")
	changed := false
	view := s.node.History()
	progress, err := view.WitnessPruneProgress()
	first := view.Records().FirstRecord()
	if err == nil && s.signer == nil && len(s.archives) != 2 {
		err = errPruneArchives
	}
	if err == nil && first != 0 && view.Head().H > s.retention.Witness {
		from, limit := max(first, progress.Through+1), view.Head().H-s.retention.Witness
		if from <= limit {
			to := from + min(limit-from, witnessPruneBatch-1)
			_, err = s.pruneWitnesses(ctx, from, to)
			changed = err == nil
			if err == nil && to < limit {
				s.signalHistory()
			}
		}
	}
	finishMaintenance(ctx, "witness_prune", changed, err, end)
	s.statusMu.Lock()
	s.historyStatus.WitnessWaiting = errorText(err)
	s.statusMu.Unlock()
}

func (s *service) prune(w http.ResponseWriter, r *http.Request) {
	if s.history == nil || s.retention.Mode != HistoryFull {
		http.NotFound(w, r)
		return
	}
	from, e1 := strconv.ParseUint(r.PathValue("from"), 10, 64)
	to, e2 := strconv.ParseUint(r.PathValue("to"), 10, 64)
	if e1 != nil || e2 != nil || from == 0 || to < from {
		http.Error(w, "invalid height interval", http.StatusBadRequest)
		return
	}
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	target, err := s.pruneWitnesses(r.Context(), from, to)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		status := http.StatusConflict
		if errors.Is(err, errArchiveUnavailable) {
			status = http.StatusServiceUnavailable
		} else if errors.Is(err, errPruneInterval) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}
	_ = json.NewEncoder(w).Encode(struct {
		From, To uint64
		Head     protocol.Head
		Archives []peer.ID
	}{from, to, target, s.archives})
}

func (s *service) replayProvenArchiveHeight(ctx context.Context, id peer.ID, cur metisnode.ArchiveCursor, b storage.ReplayBundle) (_ metisnode.ArchiveCursor, _ *protocol.ReplayRecord, retErr error) {
	// Canonical record, manifest or proof retrieval can fail after the
	// base bundle has already supplied independently verifiable L1 facts.
	defer func() {
		if retErr != nil {
			if conflict := s.checkIncompleteBundle(cur, b); conflict != nil {
				retErr = conflict
			}
		}
	}()
	h := cur.Head.H + 1
	page, err := s.host.HistoryAvailability(ctx, id, p2p.AvailabilityRequest{Height: h})
	if err != nil {
		return cur, nil, archiveFetchError(ctx, id, err)
	}
	if page.Record.Height != h || page.Record.Parent != cur.Head.BlockID {
		return cur, nil, errors.New("archive replay identity mismatch")
	}
	r, err := s.host.FetchReplayRecord(ctx, id, page.Record)
	if err != nil {
		return cur, nil, archiveFetchError(ctx, id, err)
	}
	var end uint64
	var proof *protocol.ProofArtifact
	canProve := s.proofVerifier != nil && page.SignatureRange.Start != 0
	m, err := s.archiveManifests(ctx, id, h, page.FinalizedRange, canProve)
	if err != nil {
		return cur, nil, err
	}
	if m != nil {
		end = m.Last().EndHeight
	} else {
		if !canProve {
			return cur, nil, errors.New("archive lacks supported history evidence")
		}
		proof, err = s.host.FetchSignatureEvidence(ctx, id, h, s.proofConfig.MaxProofBytes(), maxSignatureSyncHeights, false)
		if err != nil {
			return cur, nil, archiveFetchError(ctx, id, err)
		}
		j, err := protocol.ParseSignaturePublicValues(proof.PublicValues)
		if err != nil || j.StartHeight > h || j.EndHeight < h {
			return cur, nil, errors.New("archive proof excludes height")
		}
		end = j.EndHeight
		if err := s.proofConfig.Approve(j, proof); err != nil {
			return cur, nil, err
		}
	}
	var installed *metisnode.History
	err = s.withWriter(func(w chainWriter) error {
		_, err := w.installRange(ctx, end, proof, m, nil)
		installed = s.node.History().WithContext(ctx)
		return err
	})
	if err != nil {
		return cur, nil, s.confirmArchiveFailure(err)
	}
	next, err := replayInstalledWitness(ctx, installed, cur, r, b)
	if err != nil {
		return cur, nil, s.confirmArchiveFailure(err)
	}
	return next, r, nil
}

// An advertisement is not authorization. With an independent proof route,
// check local availability before requesting the peer's Manifest. Only
// retrieval and policy selection can fall back. Installation errors are final.
func (s *service) archiveManifests(ctx context.Context, id peer.ID, h uint64, advertised protocol.HistoryEvidenceRange, canProve bool) (da.SettledManifests, error) {
	if advertised.Start == 0 {
		return nil, nil
	}
	var local *protocol.FinalizedRange
	if canProve {
		local = s.node.History().FinalizedArchiveCandidate(advertised)
		if local == nil {
			return nil, nil
		}
	}
	m, err := s.host.FetchFinalizedManifest(ctx, id, advertised.ID)
	if err != nil {
		if canProve {
			return nil, ctx.Err()
		}
		return nil, archiveFetchError(ctx, id, err)
	}
	if m.First().StartHeight > h || m.Last().EndHeight < h {
		return nil, errors.New("archive manifest excludes replay height")
	}
	if local != nil && s.node.CheckFinalizedDownload(*local, m.First(), false) != nil {
		return nil, ctx.Err()
	}
	return m, nil
}

// A range proof authorizes installation. The archive must also serve the
// exact installed inputs and a witness that reproduces the same head.
func replayInstalledWitness(ctx context.Context, view *metisnode.History, cur metisnode.ArchiveCursor, r *protocol.ReplayRecord, b storage.ReplayBundle) (metisnode.ArchiveCursor, error) {
	h := cur.Head.H + 1
	local, err := view.Records().InstalledReplay(h)
	if err != nil {
		return cur, err
	}
	if !local.EqualInputs(r) {
		return cur, errors.New("archive canonical replay differs from installed evidence")
	}
	next, _, err := view.AdvanceProvenArchiveCursor(ctx, cur, r, b)
	if err != nil {
		return cur, err
	}
	head, err := view.Records().InstalledHeadAt(h)
	if err != nil || next.Head != head {
		return cur, errors.Join(err, errors.New("archive witness produced different installed state"))
	}
	return next, nil
}
