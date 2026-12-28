package noderun

import (
	"bufio"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Local admission limits for one download, independent of proof validity.
const maxSignatureSyncHeights = 1024
const maxSignatureStageBytes = 512 << 20

func (s *service) syncSignatureRange(ctx context.Context, step *historyStep) error {
	from, parent := step.from, step.parent
	a, err := s.host.FetchSignatureEvidence(ctx, from, parent.H+1, s.proofConfig.MaxProofBytes(), maxSignatureSyncHeights, true)
	if err != nil {
		return err
	}
	j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil {
		return err
	}
	if err := s.proofConfig.Approve(j, a); err != nil {
		return err
	}
	installErr := s.syncEvidenceSuffix(ctx, step, j.StartHeight, j.EndHeight, a, nil)
	if installErr == nil || errors.Is(installErr, consensus.ErrSafetyHalt) || j.StartHeight > parent.H {
		return installErr
	}
	return errors.Join(installErr, s.checkPeerSignatureConflict(ctx, from, j, a))
}

// maxFinalizedManifestBytes bounds the manifests of one settlement read from an
// evidence file, as the reply that carries them to a peer is bounded.
const maxFinalizedManifestBytes = da.MaxSettlementBatches * da.ManifestABIBytes

// finalizedManifest returns the ABI manifests of the settlement whose Accepted
// record carries BatchCommitment id.
func (s *service) finalizedManifest(id common.Hash) ([]byte, error) {
	raw, err := s.node.History().FinalizedManifest(id)
	if err == nil || s.retention.FinalityEvidence == "" {
		return raw, err
	}
	f, err := os.Open(filepath.Join(s.retention.FinalityEvidence, id.Hex()+".manifest.abi")) // #nosec G703 -- filename is the hex-encoded BatchCommitment.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err = io.ReadAll(io.LimitReader(f, maxFinalizedManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > maxFinalizedManifestBytes || len(raw)%da.ManifestABIBytes != 0 {
		return nil, errors.New("invalid finalized manifest size")
	}
	return raw, nil
}

func (s *service) syncFinalizedRange(ctx context.Context, step *historyStep, candidates []protocol.FinalizedRange) error {
	from, parent := step.from, step.parent
	last := p2p.ErrMissingHistory
	for _, f := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		var m da.SettledManifests
		raw, err := s.finalizedManifest(f.BatchCommitment)
		if err == nil {
			m, err = da.DecodeSettledManifests(raw)
		}
		if err != nil {
			// The peer client checks the requested commitment on receipt.
			m, err = s.host.FetchFinalizedManifest(ctx, from, f.BatchCommitment)
		} else if id, idErr := m.ID(); idErr != nil {
			err = idErr
		} else if id != f.BatchCommitment {
			err = fmt.Errorf("commitment mismatch: got %s", id)
		}
		if err == nil {
			start, end := m.First().StartHeight, m.Last().EndHeight
			if start <= parent.H+1 && end == f.Head.H {
				err = s.syncEvidenceSuffix(ctx, step, start, end, nil, m)
				if !errors.Is(err, protocol.ErrUnsupportedVersion) || errors.Is(err, consensus.ErrSafetyHalt) {
					return err
				}
				// Only the locally certified commitment binds the execution
				// times. An alternative record can claim a later activation.
				span := m.Span()
				schedule := s.image.Schedule
				if schedule.VersionAt(span.StartExecutionTime) == schedule.VersionAt(span.EndExecutionTime) {
					if _, missing := schedule.RequireVersion(span.StartExecutionTime); missing != nil {
						return missing
					}
				}
				return fmt.Errorf("%w: replay version differs from finalized range", p2p.ErrInvalidBundle)
			}
			err = fmt.Errorf("range H%d-H%d cannot extend H%d to H%d", start, end, parent.H, f.Head.H)
		}
		// Keep one candidate for diagnosis. Exhaustion is still a missing
		// range, regardless of the candidate's transport or decoding error.
		last = fmt.Errorf("%w (finalized H%d %s: %s)", p2p.ErrMissingHistory, f.Head.H, f.BatchCommitment, err.Error())
	}
	return last
}

func (s *service) syncEvidenceSuffix(ctx context.Context, step *historyStep, start, end uint64, a *protocol.ProofArtifact, m da.SettledManifests) error {
	from, parent := step.from, step.parent
	if !s.rangeDownload.TryLock() {
		return errors.New("history range download already active")
	}
	defer s.rangeDownload.Unlock()
	file, err := os.CreateTemp(s.dataDir, "history-witness-*")
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if err := os.Remove(file.Name()); err != nil { // #nosec G703 -- unlink the private temporary file just created by this download.
		return err
	}
	if err := s.stageEvidenceSuffix(ctx, from, parent, start, end, m, file); err != nil {
		return err
	}
	reader := bufio.NewReader(file)
	load := func(h uint64) (metisnode.EvidenceHeight, error) {
		var row stagedHeight
		var input metisnode.EvidenceHeight
		if err := gob.NewDecoder(reader).Decode(&row); err != nil { // #nosec G709 -- private, locally encoded staging rows.
			return input, err
		}
		var err error
		input.Record, err = protocol.DecodeNativeReplay(row.Record)
		if err != nil {
			return input, err
		}
		if input.Record.Public().Header().Height != h {
			return input, errors.New("staged replay height mismatch")
		}
		input.Source, input.Witness, input.Keys = row.Source, row.Witness, row.Keys
		return input, nil
	}
	return s.installDownloadedHistory(ctx, step, end, a, m, load)
}

type stagedHeight struct {
	Record, Source, Witness []byte
	Keys                    map[protocol.Hash]protocol.SigningKey
}

func (row *stagedHeight) size() int {
	n := len(row.Record) + len(row.Source) + len(row.Witness)
	for _, key := range row.Keys {
		n += len(key.PublicKey)
	}
	return n
}

// A signature download has a single staging budget. Each Batch in an
// authenticated settlement has its own expanded record budget.
type evidenceBudget struct {
	manifests   da.SettledManifests
	batch, used int
}

func (b *evidenceBudget) admit(h uint64, row *stagedHeight) error {
	if b.manifests == nil {
		b.used += row.size()
		if b.used > maxSignatureStageBytes {
			return errors.New("history range exceeds staging budget")
		}
		return nil
	}
	for h > b.manifests[b.batch].EndHeight {
		b.batch++
		b.used = 0
	}
	b.used += len(row.Record)
	if b.used > da.MaxBatchBytes {
		return errors.New("finalized replay inputs exceed expanded Batch budget")
	}
	return nil
}

func (s *service) stageEvidenceSuffix(ctx context.Context, from peer.ID, parent protocol.Head, start, end uint64, m da.SettledManifests, file *os.File) error {
	peers := s.host.EvidenceSources(from)
	budget := evidenceBudget{manifests: m}
	s.mu.Lock()
	view, installed := s.node.History(), s.node.CurrentArchiveCursor()
	s.mu.Unlock()
	if installed.Head != parent {
		return errSyncing
	}
	base, _ := view.SnapshotHead()
	cursor := installed
	first := parent.H + 1
	if start <= base.H {
		if start != 1 {
			return errors.New("snapshot overlap needs a range with an authenticated parent")
		}
		first = start
		cursor = view.GenesisArchiveCursor()
	}
	for h := first; ; h++ {
		published := cursor.Published
		input, err := s.fetchEvidenceHeight(ctx, peers, h, view, &cursor)
		if err != nil {
			return err
		}
		if h == base.H {
			cursor, err = view.ResumeAfterSnapshot(cursor, installed)
			if err != nil {
				return err
			}
		}
		raw, err := input.Record.MarshalSSZ()
		if err != nil {
			return err
		}
		row := stagedHeight{raw, input.Source, input.Witness, input.Keys}
		if err := budget.admit(h, &row); err != nil {
			return err
		}
		if h > base.H && cursor.Published.BeaconSlot > published.BeaconSlot {
			offset, err := file.Seek(0, io.SeekCurrent)
			if err != nil {
				return err
			}
			cursor.IndexPublishedSource(published, func() ([]byte, error) {
				var prior struct{ Source []byte }
				section := io.NewSectionReader(file, offset, math.MaxInt64)
				err := gob.NewDecoder(section).Decode(&prior) // #nosec G709 -- private, locally encoded staging row.
				return prior.Source, err
			})
		}
		// Encode independently so an earlier source can be reopened by offset.
		if err := gob.NewEncoder(file).Encode(row); err != nil {
			return err
		}
		if h == end {
			break
		}
		if h == base.H {
			// The installer reads any intervening heights from local history.
			h = parent.H
		}
	}
	_, err := file.Seek(0, io.SeekStart)
	return err
}

// Serialize final admission and publication after all network reads have completed.
func (s *service) installDownloadedHistory(ctx context.Context, step *historyStep, end uint64, a *protocol.ProofArtifact, m da.SettledManifests, load func(uint64) (metisnode.EvidenceHeight, error)) error {
	return s.replaceState(ctx, "range", func(w chainWriter) error {
		from, parent := step.from, step.parent
		if err := step.admit(ctx, s, parent.H+1); err != nil {
			return err
		}
		if s.node.Head() != parent {
			return errors.New("signature sync parent changed")
		}
		result, err := w.installRange(ctx, end, a, m, load)
		if result.advanced() && step == s.syncer.active {
			step.parent = result.After
		}
		if err == nil {
			s.setProgress(syncProgress{syncingHistory, from, ""})
		}
		return err
	})
}

// Attaching coverage to installed history has no suffix. A download that
// installs new heights must also exclude concurrent signing duties.
func (w chainWriter) installRange(ctx context.Context, end uint64, a *protocol.ProofArtifact, m da.SettledManifests, load func(uint64) (metisnode.EvidenceHeight, error)) (installResult, error) {
	s := w.service
	install := func() error {
		if m != nil {
			return s.node.InstallFinalizedRange(ctx, m, load)
		}
		return s.node.InstallSignatureRange(ctx, s.proofVerifier, a, load)
	}
	return w.apply(func() error {
		if load == nil || s.signer == nil {
			return install()
		}
		if err := s.node.CheckSigningHistory(s.signer); err != nil {
			return err
		}
		return s.signer.InstallIdleRange(s.node.Head().H+1, end, install)
	})
}

// The record and auxiliary material may come from different peers. Header
// identities select the record; the node verifies the witness against its parent.
func (s *service) fetchEvidenceHeight(ctx context.Context, peers p2p.EvidenceSources, h uint64, view *metisnode.History, cursor *metisnode.ArchiveCursor) (metisnode.EvidenceHeight, error) {
	var input metisnode.EvidenceHeight
	for _, id := range peers.Records {
		page, err := s.host.HistoryAvailability(ctx, id, p2p.AvailabilityRequest{Height: h})
		if err != nil || page.Record.Height != h {
			continue
		}
		r, err := s.host.FetchReplayRecord(ctx, id, page.Record)
		if err == nil {
			input.Record = *r
			break
		}
	}
	if input.Record.Public().Header().Height != h {
		return input, p2p.ErrMissingHistory
	}
	next, err := s.fetchEvidenceWitness(ctx, peers, view, *cursor, &input)
	if err != nil {
		return input, err
	}
	if protocol.CommitResult(input.Record.Public().Header().Kind) == protocol.Normal {
		input.Keys, err = s.fetchRangeKeys(ctx, view, peers.Keys, &input.Record)
		if err != nil {
			return input, err
		}
	}
	*cursor = next
	return input, nil
}

// Keep each attempt scoped to this height. A different Archive may require
// an entirely different Manifest, even for the same authenticated record.
func (s *service) fetchEvidenceWitness(ctx context.Context, peers p2p.EvidenceSources, view *metisnode.History, parent metisnode.ArchiveCursor, input *metisnode.EvidenceHeight) (metisnode.ArchiveCursor, error) {
	h := input.Record.Public().Header().Height
	try := func(b storage.ReplayBundle, fetchErr error) (metisnode.ArchiveCursor, bool, error) {
		if fetchErr == nil {
			next, err := matchEvidenceBundle(ctx, view, b, &input.Record, parent)
			switch {
			case errors.Is(err, protocol.ErrScheduleConflict):
				// The decoded record disagrees with the schedule. Changing
				// the Witness cannot fix its signed production fields.
				return parent, true, fmt.Errorf("%w: %w", p2p.ErrInvalidBundle, err)
			case errors.Is(err, protocol.ErrUnsupportedVersion):
				// Another representation cannot supply missing local rules.
				return parent, true, err
			case errors.Is(err, l1source.ErrFinalityConflict):
				// Each UPDATE authenticates its L1 endpoint before the tentative
				// cursor advances. Recheck against that parent even if another
				// writer has since made the L2 range ineligible for installation.
				s.mu.Lock()
				defer s.mu.Unlock()
				return parent, true, s.revokeOnHalt(s.node.ConfirmArchiveConflict(parent, b.Source))
			case err == nil:
				input.Source, input.Witness = b.Source, b.Witness
				return next, true, nil
			}
		}
		canceled := ctx.Err()
		return parent, canceled != nil, canceled
	}
	for _, id := range peers.Witnesses {
		if next, done, err := try(s.host.FetchBundle(ctx, id, h)); done {
			return next, err
		}
	}
	for _, id := range peers.Relays {
		for _, alternate := range []bool{false, true} {
			if next, done, err := try(s.host.FetchRelayedBundle(ctx, id, h, alternate)); done {
				return next, err
			}
		}
	}
	return parent, p2p.ErrMissingWitness
}

// A proven record may be available separately from the base bundle.
func matchEvidenceBundle(ctx context.Context, view *metisnode.History, b storage.ReplayBundle, record *protocol.NativeReplay, parent metisnode.ArchiveCursor) (metisnode.ArchiveCursor, error) {
	if len(b.Witness) == 0 {
		return parent, p2p.ErrMissingWitness
	}
	if len(b.Record) != 0 {
		r, err := protocol.DecodeRecord(b.Record)
		if err != nil || r.Header != record.Public().Header() {
			return parent, p2p.ErrMissingWitness
		}
	}
	return view.CheckReplayBundle(ctx, parent, record, b)
}

func (s *service) fetchRangeKeys(ctx context.Context, view *metisnode.History, peers []peer.ID, r *protocol.NativeReplay) (map[protocol.Hash]protocol.SigningKey, error) {
	obs, err := r.Public().KeyRevealAuthStatements()
	if err != nil {
		return nil, err
	}
	keys := make(map[protocol.Hash]protocol.SigningKey)
	for _, o := range obs {
		ref := protocol.KeyRecord{Algorithm: o.Algorithm, KeyID: o.Context.KeyID}
		if _, ok := keys[ref.KeyID]; ok {
			continue
		}
		if _, err := view.PublicKey(ref); err == nil {
			continue
		}
		var fetchErr error
		for _, id := range peers {
			openings, err := s.host.FetchPublicKeys(ctx, id, []protocol.KeyRecord{ref})
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil && len(openings) == 1 {
				keys[ref.KeyID] = protocol.SigningKey{Algorithm: ref.Algorithm, PublicKey: openings[0].PublicKey}
				break
			}
			fetchErr = err
		}
		if _, ok := keys[ref.KeyID]; !ok {
			// Keep the last attempt's cause for single-Archive recovery.
			return nil, errors.Join(protocol.ErrPublicKeyUnavailable, fetchErr)
		}
	}
	return keys, nil
}

// A peer may extend a different authenticated branch over our installed prefix.
// Download only canonical records for the conflict check, without state writes.
func (s *service) checkPeerSignatureConflict(ctx context.Context, from peer.ID, j protocol.SignaturePublicValues, a *protocol.ProofArtifact) error {
	if j.StartHeight == 0 || j.EndHeight < j.StartHeight || j.EndHeight-j.StartHeight >= maxSignatureSyncHeights {
		return errors.New("invalid offered interval")
	}
	records := make([]protocol.NativeReplay, 0, j.EndHeight-j.StartHeight+1)
	var used int
	for h := j.StartHeight; ; h++ {
		page, err := s.host.HistoryAvailability(ctx, from, p2p.AvailabilityRequest{Height: h})
		if err != nil {
			return err
		}
		if page.Record.Height != h {
			return p2p.ErrMissingHistory
		}
		r, err := s.host.FetchReplayRecord(ctx, from, page.Record)
		if err != nil {
			return err
		}
		raw, err := r.MarshalSSZ()
		if err != nil {
			return err
		}
		used += len(raw)
		if used > maxSignatureStageBytes {
			return errors.New("conflict evidence exceeds staging budget")
		}
		records = append(records, *r)
		if h == j.EndHeight {
			break
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revokeOnHalt(s.node.CheckSignatureConflict(ctx, s.proofVerifier, a, records))
}
