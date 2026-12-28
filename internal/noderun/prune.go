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
	if has, err := view.Records().HasWitness(height); err != nil {
		return nil
	} else if has {
		missing, err := view.MissingCandidateWitness(height)
		if err != nil {
			return nil
		}
		if !missing {
			if complete, err := view.HasNativeSource(height); err != nil || complete {
				return nil
			}
		}
	}
	progress, err := view.WitnessPruneProgress()
	if err != nil {
		return nil
	}
	history, err := view.HistoryProgress()
	if err != nil {
		return nil
	}
	var sources []peer.ID
	for _, verified := range [][2]metisnode.VerifiedArchive{progress.Archives, history.Archives} {
		for _, archive := range verified {
			id := archive.Peer
			if id != "" && archive.NativeDomain == "" && archive.Cursor.Head.H >= height && slices.Contains(s.archives, id) && !slices.Contains(sources, id) {
				sources = append(sources, id)
			}
		}
	}
	return sources
}

// One reader per peer and audit. A finalized certificate covers the full
// installed interval. Rechecking it for each row would rescan the whole
// settlement for every witness when its certificate is absent locally.
type archiveReader struct {
	anchors   metisnode.RecoveredAnchors
	peer      peer.ID
	finalized protocol.HistoryEvidenceRange
}

func (r *archiveReader) manifests(ctx context.Context, host *p2p.Host, h uint64, f protocol.HistoryEvidenceRange) (da.SettledManifests, error) {
	if f.Start > h || f.End < h {
		return nil, errors.New("archive manifest excludes replay height")
	}
	if r.finalized == f {
		return nil, nil
	}
	m, err := host.FetchFinalizedManifest(ctx, r.peer, f.ID)
	if err != nil {
		return nil, archiveFetchError(ctx, r.peer, err)
	}
	if m.First().StartHeight != f.Start || m.Last().EndHeight != f.End {
		return nil, errors.New("archive manifest differs from advertised range")
	}
	return m, nil
}

// replayArchive authenticates the range starting after the trusted cursor.
// A freshly imported Full first checks that the peer arrives at its snapshot.
func (s *service) replayArchive(ctx context.Context, id peer.ID, cur metisnode.ArchiveCursor, through uint64, anchors metisnode.RecoveredAnchors) (metisnode.ArchiveCursor, error) {
	view := s.node.History()
	if through > view.Head().H {
		return cur, errPruneInterval
	}
	base, _ := view.SnapshotHead()
	reader := archiveReader{peer: id, anchors: anchors}
	for cur.Head.H < through {
		height := cur.Head.H + 1
		bundle, err := s.host.FetchBundle(ctx, id, height)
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
			cur, _, err = s.replayProvenArchiveHeight(ctx, &reader, cur, bundle)
			if err != nil {
				return cur, err
			}
			continue
		}
		cur, err = s.replaySignedArchiveHeight(ctx, view, base, cur, bundle, anchors)
		if err != nil {
			return cur, err
		}
	}
	return cur, nil
}

func (s *service) replaySignedArchiveHeight(ctx context.Context, view *metisnode.History, base protocol.Head, cur metisnode.ArchiveCursor, bundle storage.ReplayBundle, anchors metisnode.RecoveredAnchors) (metisnode.ArchiveCursor, error) {
	height := cur.Head.H + 1
	r, err := protocol.DecodeRecord(bundle.Record)
	if err != nil {
		return cur, err
	}
	if r.Header.Height != height {
		return cur, fmt.Errorf("archive returned height %d for %d", r.Header.Height, height)
	}
	local, err := s.installedArchiveHead(view, base, r)
	if err != nil {
		return cur, err
	}
	next, _, err := view.AdvanceArchiveCursor(ctx, cur, r, bundle, anchors, s.haltArchiveSource)
	if err != nil {
		return cur, fmt.Errorf("archive replay height %d: %w", height, err)
	}
	if local.H != 0 && next.Head != local {
		return cur, fmt.Errorf("archive differs at height %d", height)
	}
	return next, nil
}

func (s *service) haltArchiveSource(prior, proof *l1source.History) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revokeOnHalt(s.node.HaltL1Source(prior, proof))
}

func (s *service) installedArchiveHead(view *metisnode.History, base protocol.Head, r *protocol.Record) (protocol.Head, error) {
	height := r.Header.Height
	switch {
	case height < base.H || height > view.Head().H:
		// Independent recovery can start with no local history. The
		// archive must still reproduce the authenticated recovery target.
		return protocol.Head{}, nil
	case height == base.H:
		return base, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.revokeOnHalt(s.node.CheckInstalledRecordHeader(r)); err != nil {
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
			return cur, errors.New("archive cursor differs from installed history")
		}
	}
	return cur, nil
}

func (s *service) verifyArchives(ctx context.Context, progress metisnode.WitnessPruneProgress, through, recheckFrom uint64, anchors metisnode.RecoveredAnchors) (metisnode.WitnessPruneProgress, error) {
	if len(s.archives) != 2 || s.archives[0] == s.archives[1] {
		return progress, errPruneArchives
	}
	view := s.node.History()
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
			if _, err := s.replayArchive(ctx, id, prefix, min(cur.Head.H, through), anchors); err != nil {
				return progress, err
			}
		}
		cur, err = s.replayArchive(ctx, id, cur, through, anchors)
		if err != nil {
			return progress, err
		}
		progress.Archives[i] = metisnode.VerifiedArchive{Peer: id, Cursor: cur}
	}
	return progress, nil
}

// Retire the P2P cache entry, drain admin exports and RPC views, then
// acquire the coordinator. Readers can need the coordinator to finish.
func (s *service) pruneHistoryRange(ctx context.Context, operation string, from, to uint64, remove func(chainWriter) error) error {
	commit := func() error { return s.replaceState(ctx, operation, remove) }
	if s.history != nil {
		return s.history.Prune(from, to, commit)
	}
	return commit()
}

func (s *service) pruneWitnesses(ctx context.Context, from, to uint64) (protocol.Head, error) {
	if !s.pruning.CompareAndSwap(false, true) {
		return protocol.Head{}, errPruneBusy
	}
	defer s.pruning.Store(false)
	view := s.node.History()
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
	if s.signer == nil {
		var recheckFrom uint64
		if to > progress.Through {
			recheckFrom = max(from, progress.Through+1)
		}
		progress, err = s.verifyArchives(ctx, progress, to, recheckFrom, nil)
		if err != nil {
			return target, err
		}
	}
	err = s.pruneHistoryRange(ctx, "witness_prune", from, to, func(chainWriter) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		if s.signer != nil {
			err = s.node.PruneLocalWitnesses(from, to, progress)
		} else {
			err = s.node.PruneVerifiedWitnesses(from, to, progress)
		}
		if err == nil {
			s.refreshHistoryRanges()
		}
		return err
	})
	return target, err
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

func (s *service) replayProvenArchiveHeight(ctx context.Context, reader *archiveReader, cur metisnode.ArchiveCursor, b storage.ReplayBundle) (metisnode.ArchiveCursor, *protocol.ReplayRecord, error) {
	id := reader.peer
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
	var proof *protocol.ProofArtifact
	var m da.SettledManifests
	if f := page.FinalizedRange; f.Start != 0 {
		m, err = reader.manifests(ctx, s.host, h, f)
		if err != nil {
			return cur, nil, err
		}
	} else {
		if s.proofVerifier == nil || page.SignatureRange.Start == 0 {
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
		if err := s.proofConfig.Approve(j, proof); err != nil {
			return cur, nil, err
		}
	}
	var next metisnode.ArchiveCursor
	err = s.withWriter(func(chainWriter) error {
		if m != nil || proof != nil {
			if err := s.node.VerifyArchiveRange(ctx, s.proofVerifier, proof, m); err != nil {
				return err
			}
		}
		next, err = s.replayInstalledWitness(ctx, cur, r, b, reader.anchors)
		return err
	})
	if err != nil {
		return cur, nil, err
	}
	if m != nil {
		reader.finalized = page.FinalizedRange
	}
	return next, r, nil
}

// A range proof authorizes installation. The archive must also serve the
// exact installed inputs and a witness that reproduces the same head. Called
// under the writer so an authenticated source conflict can halt immediately.
func (s *service) replayInstalledWitness(ctx context.Context, cur metisnode.ArchiveCursor, r *protocol.ReplayRecord, b storage.ReplayBundle, anchors metisnode.RecoveredAnchors) (metisnode.ArchiveCursor, error) {
	view := s.node.History()
	h := cur.Head.H + 1
	local, err := view.Records().InstalledReplay(h)
	if err != nil {
		return cur, err
	}
	// Open a DA-restored penalty with the Archive's candidate before
	// comparing full records and independently replaying its witness.
	if local.PublicOnly() {
		local, err = local.WithCandidate(r.OriginalInput)
		if err != nil {
			return cur, err
		}
	}
	if !local.EqualInputs(r) {
		return cur, errors.New("archive canonical replay differs from installed evidence")
	}
	next, _, err := s.node.AdvanceProvenArchiveCursor(ctx, cur, r, b, anchors)
	if err != nil {
		return cur, s.revokeOnHalt(err)
	}
	head, err := view.Records().InstalledHeadAt(h)
	if err != nil || next.Head != head {
		return cur, errors.Join(err, errors.New("archive witness produced different installed state"))
	}
	return next, nil
}
