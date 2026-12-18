package noderun

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"

	"github.com/libp2p/go-libp2p/core/peer"

	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Local admission limits for one download, independent of proof validity.
const maxSignatureSyncHeights = 1024
const maxSignatureStageBytes = 512 << 20

func (s *service) syncSignatureRange(ctx context.Context, from peer.ID) error {
	parent := s.commonHead()
	a, err := s.host.FetchSignatureEvidence(ctx, from, parent.H+1, s.proofConfig.MaxProofBytes, maxSignatureSyncHeights, true)
	if err != nil {
		return err
	}
	j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil {
		return err
	}
	c := s.proofConfig
	if j.SourceProfileID != c.SourceProfileID || j.SignatureProfileID != c.SignatureProfileID || a.ProgramID != c.ProgramID || a.VerifyingKeyID != c.VerifyingKeyID || a.FormatID != c.FormatID {
		return errors.New("unsupported signature proof profile")
	}
	installErr := s.syncEvidenceSuffix(ctx, from, parent, j.StartHeight, j.EndHeight, a, nil)
	if installErr == nil || errors.Is(installErr, consensus.ErrSafetyHalt) || j.StartHeight > parent.H {
		return installErr
	}
	return errors.Join(installErr, s.checkPeerSignatureConflict(ctx, from, j, a))
}

// maxFinalizedManifestBytes bounds the manifests of one settlement read from an
// evidence file, as the reply that carries them to a peer is bounded.
const maxFinalizedManifestBytes = 64 << 10

// finalizedManifest returns the ABI manifests of the settlement whose Accepted
// record carries BatchID id.
func (s *service) finalizedManifest(id common.Hash) ([]byte, error) {
	raw, err := s.node.History().FinalizedManifest(id)
	if err == nil || s.retention.FinalityEvidence == "" {
		return raw, err
	}
	f, err := os.Open(filepath.Join(s.retention.FinalityEvidence, id.Hex()+".manifest.abi")) // #nosec G703 -- filename is the hex-encoded BatchID.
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

func (s *service) syncFinalizedRange(ctx context.Context, from peer.ID) error {
	parent := s.commonHead()
	for _, f := range s.node.History().FinalizedCandidates(parent.H) {
		if f.Head.H-parent.H > maxSignatureSyncHeights {
			continue
		}
		var m da.SettledManifests
		raw, err := s.finalizedManifest(f.BatchID)
		if err == nil {
			m, err = da.DecodeSettledManifests(raw)
		}
		if err != nil {
			m, err = s.host.FetchFinalizedManifest(ctx, from, f.BatchID)
		}
		if err != nil {
			continue
		}
		id, err := m.ID()
		start, end := m.First().StartHeight, m.Last().EndHeight
		if err != nil || id != f.BatchID || start > parent.H+1 || end != f.Head.H || end-start >= maxSignatureSyncHeights {
			continue
		}
		return s.syncEvidenceSuffix(ctx, from, parent, start, end, nil, m)
	}
	return p2p.ErrMissingHistory
}

func (s *service) syncEvidenceSuffix(ctx context.Context, from peer.ID, parent protocol.Head, start, end uint64, a *protocol.ProofArtifact, m da.SettledManifests) error {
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
	peers := s.host.EvidenceSources(from)
	type stagedHeight struct {
		input  metisnode.EvidenceHeight
		offset int64
		length int
	}
	inputs := make(map[uint64]stagedHeight)
	used, offset := 0, int64(0)
	base := s.node.History().Records().HistoryBaseHeight()
	first := parent.H + 1
	if start <= base {
		if start != 1 {
			return errors.New("snapshot overlap needs a range with an authenticated parent")
		}
		first = start
	}
	for h := first; ; h++ {
		if h > base && h <= parent.H {
			h = parent.H + 1
		}
		input, err := s.fetchEvidenceHeight(ctx, peers, h)
		if err != nil {
			return err
		}
		raw, err := protocol.MarshalSSZ(&input.Record)
		if err != nil {
			return err
		}
		used += len(raw) + len(input.Source) + len(input.Witness)
		for _, k := range input.Keys {
			used += len(k.PublicKey)
		}
		if used > maxSignatureStageBytes {
			return errors.New("history range exceeds staging budget")
		}
		size, err := file.Write(input.Witness)
		if err != nil {
			return err
		}
		input.Witness = nil
		inputs[h] = stagedHeight{input, offset, size}
		offset += int64(size)
		if h == end {
			break
		}
	}
	load := func(h uint64) (metisnode.EvidenceHeight, error) {
		v := inputs[h]
		v.input.Witness = make([]byte, v.length)
		_, err := file.ReadAt(v.input.Witness, v.offset)
		return v.input, err
	}
	return s.installDownloadedHistory(ctx, from, parent, end, a, m, load)
}

// Serialize final admission and publication after all network reads have completed.
func (s *service) installDownloadedHistory(ctx context.Context, from peer.ID, parent protocol.Head, end uint64, a *protocol.ProofArtifact, m da.SettledManifests, load func(uint64) (metisnode.EvidenceHeight, error)) error {
	s.stateGeneration.Lock()
	defer s.stateGeneration.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.admitStep(ctx, parent.H+1); err != nil {
		return err
	}
	if s.node.Head() != parent || s.stopping {
		return errors.New("signature sync parent or signing role changed")
	}
	obs, err := s.active.Observed(parent.H + 1)
	if err != nil || obs != nil {
		return errors.Join(err, errors.New("pending observed auction"))
	}
	install := func() error {
		if m != nil {
			return s.node.InstallFinalizedRange(ctx, m, load)
		}
		return s.node.InstallSignatureRange(ctx, s.proofConfig.SignatureProfileID, s.proofVerifier, a, load)
	}
	if s.signer != nil {
		if err := s.node.CheckSigningHistory(s.signer); err != nil {
			return err
		}
		err = s.signer.InstallIdleRange(parent.H+1, end, install)
	} else {
		err = install()
	}
	s.host.Update(s.node.RouteAuthority())
	if err == nil {
		s.signalHistory()
		s.setProgress(syncProgress{syncingHistory, from, ""})
	}
	return err
}

// The record and auxiliary material may come from different peers. Header
// identities select the record; the node verifies the witness against its parent.
func (s *service) fetchEvidenceHeight(ctx context.Context, peers p2p.EvidenceSources, h uint64) (metisnode.EvidenceHeight, error) {
	var input metisnode.EvidenceHeight
	for _, id := range peers.Records {
		page, err := s.host.HistoryAvailability(ctx, id, p2p.AvailabilityRequest{Height: h})
		if err != nil || page.Record.Height != h {
			continue
		}
		r, err := s.host.FetchReplayRecord(ctx, id, page.Record, protocol.BlockIDDomain(s.image.ConsensusProfile().BlockDomain))
		if err == nil {
			input.Record = *r
			break
		}
	}
	if input.Record.Header.Height != h {
		return input, p2p.ErrMissingHistory
	}
	for _, source := range []struct {
		ids   []peer.ID
		fetch func(context.Context, peer.ID, uint64) (storage.ReplayBundle, error)
	}{{peers.Witnesses, s.host.FetchBundle}, {peers.Relays, s.host.FetchRelayedBundle}} {
		for _, id := range source.ids {
			b, err := source.fetch(ctx, id, h)
			if err != nil || len(b.Witness) == 0 {
				continue
			}
			if len(b.Record) > 0 {
				r, err := protocol.DecodeRecord(b.Record)
				if err != nil || r.Header != input.Record.Header {
					continue
				}
			}
			input.Source, input.Witness = b.Source, b.Witness
			break
		}
		if len(input.Witness) > 0 {
			break
		}
	}
	if len(input.Witness) == 0 {
		return input, p2p.ErrMissingWitness
	}
	if protocol.CommitResult(input.Record.Header.Kind) == protocol.Normal {
		var err error
		input.Keys, err = s.fetchRangeKeys(ctx, s.node.History(), peers.Keys, &input.Record)
		if err != nil {
			return input, err
		}
	}
	return input, nil
}

func (s *service) fetchRangeKeys(ctx context.Context, view *metisnode.History, peers []peer.ID, r *protocol.ReplayRecord) (map[protocol.Hash]protocol.SigningKey, error) {
	obs, err := r.KeyRevealAuthStatements()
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
		for _, id := range peers {
			openings, err := s.host.FetchPublicKeys(ctx, id, []protocol.KeyRecord{ref})
			if err == nil && len(openings) == 1 {
				keys[ref.KeyID] = protocol.SigningKey{Algorithm: ref.Algorithm, PublicKey: openings[0].PublicKey}
				break
			}
		}
		if _, ok := keys[ref.KeyID]; !ok {
			return nil, protocol.ErrPublicKeyUnavailable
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
	records := make([]protocol.ReplayRecord, 0, j.EndHeight-j.StartHeight+1)
	var used int
	domain := protocol.BlockIDDomain(s.image.ConsensusProfile().BlockDomain)
	for h := j.StartHeight; ; h++ {
		page, err := s.host.HistoryAvailability(ctx, from, p2p.AvailabilityRequest{Height: h})
		if err != nil {
			return err
		}
		if page.Record.Height != h {
			return p2p.ErrMissingHistory
		}
		r, err := s.host.FetchReplayRecord(ctx, from, page.Record, domain)
		if err != nil {
			return err
		}
		raw, err := protocol.MarshalSSZ(r)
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
	return s.headerResult(s.node.CheckSignatureConflict(ctx, s.proofConfig.SignatureProfileID, s.proofVerifier, a, records))
}
