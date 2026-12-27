package noderun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

func (s *service) recoverySnapshotPath(accepted, registered common.Hash) string {
	return filepath.Join(s.dataDir, "recovery-snapshots", accepted.Hex()+"."+registered.Hex()+".json")
}

func (s *service) readRecoverySnapshot(accepted, registered common.Hash, offset int64, page []byte) (int, error) {
	file, err := os.Open(s.recoverySnapshotPath(accepted, registered))
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()
	return file.ReadAt(page, offset)
}

func (s *service) maintainRecoverySnapshots(ctx context.Context) error {
	if s.dataDir == "" || s.retention.FinalityEvidence == "" {
		return nil
	}
	view := s.node.History()
	settlement, err := view.SettlementView()
	if err != nil {
		return err
	}
	var failure error
	for _, finalized := range settlement.FinalizedRecords {
		if err := ctx.Err(); err != nil {
			return err
		}
		if finalized.RegisteredID == (common.Hash{}) || finalized.Head.H < view.StateAnchor().H {
			continue
		}
		if err := s.ensureRecoverySnapshot(ctx, view, finalized); err != nil {
			if failure == nil || errors.Is(failure, errMaintenanceWaiting) && !errors.Is(err, errMaintenanceWaiting) {
				failure = fmt.Errorf("recovery snapshot at H%d: %w", finalized.Head.H, err)
			}
		}
	}
	return failure
}

func (s *service) ensureRecoverySnapshot(ctx context.Context, view *metisnode.History, finalized protocol.FinalizedRange) error {
	target := s.recoverySnapshotPath(finalized.ID, finalized.RegisteredID)
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) { // #nosec G703 -- fixed subdirectory and hash-derived filename.
		return err
	}
	route, err := jsonfile.Read[checkpoint.AcceptedRoute](s.retention.SettlementRoute)
	if err != nil {
		return evidenceReadError(err)
	}
	dir := s.retention.FinalityEvidence
	reg, err := jsonfile.Read[checkpoint.Registration](filepath.Join(dir, finalized.RegisteredID.Hex()+".registration.json"))
	if err != nil {
		return evidenceReadError(err)
	}
	proof, err := jsonfile.Read[checkpoint.AcceptedEvidence](filepath.Join(dir, finalized.ID.Hex()+"."+finalized.RegisteredID.Hex()+".evidence.json"))
	if err != nil {
		return evidenceReadError(err)
	}
	trust := chainsnapshot.Trust{Route: route, AcceptedID: finalized.ID, RegisteredID: finalized.RegisteredID, HistoryVersion: finalized.HistoryVersion}
	// Replay must see the evidence and the signature sidecars from the
	// same generation. The completed snapshot owns all inputs it needs.
	release, err := s.pin(ctx)
	if err != nil {
		return err
	}
	snap, err := view.ExportSnapshot(ctx, trust, reg, proof, nil)
	release()
	if err != nil {
		return err
	}
	byID := filepath.Dir(target)
	if err := os.MkdirAll(byID, 0700); err != nil { // #nosec G703 -- fixed subdirectory under the selected node directory.
		return err
	}
	file, err := os.CreateTemp(byID, ".snapshot-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }() // #nosec G703 -- file was created in the private archive directory.
	if err := errors.Join(json.NewEncoder(file).Encode(snap), file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), target); err != nil { // #nosec G703 -- fixed subdirectory and hash-derived filename.
		return err
	}
	parent, err := os.Open(byID) // #nosec G304 G703 -- fixed subdirectory under the selected node directory.
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}

func (s *service) verifyRotationArchives(ctx context.Context, view *metisnode.History, trust chainsnapshot.Trust, anchor, target protocol.Head) error {
	if len(s.archives) != 2 || s.archives[0] == s.archives[1] {
		return errPruneArchives
	}
	prior, hasPrior := view.StateCheckpointTrust()
	for _, archive := range s.archives {
		if err := s.mesh.ConnectArchive(ctx, s.host, archive); err != nil {
			return archiveUnavailable(ctx, archive, err)
		}
		if _, err := s.recoverArchiveRange(ctx, archive, prior, hasPrior, anchor); err != nil {
			return fmt.Errorf("archive %s old state through H%d: %w", archive, anchor.H, err)
		}
		if _, err := s.recoverArchiveRange(ctx, archive, trust, true, target); err != nil {
			return fmt.Errorf("archive %s checkpoint H%d to H%d: %w", archive, anchor.H, target.H, err)
		}
	}
	return nil
}

func (s *service) recoverArchiveRange(ctx context.Context, archive peer.ID, trust chainsnapshot.Trust, useSnapshot bool, target protocol.Head) (metisnode.ArchiveCursor, error) {
	var empty metisnode.ArchiveCursor
	work, err := os.MkdirTemp(s.dataDir, ".archive-recovery-*")
	if err != nil {
		return empty, err
	}
	defer func() { _ = os.RemoveAll(work) }() // #nosec G703 -- private directory returned by MkdirTemp.
	store := work
	if useSnapshot {
		snap, err := s.fetchRecoverySnapshot(ctx, work, archive, trust.AcceptedID, trust.RegisteredID)
		if err != nil {
			return empty, err
		}

		if err := metisnode.InstallSnapshot(store, s.image, &snap, trust); err != nil {
			return empty, err
		}
	} else if err := s.image.Install(store); err != nil {
		return empty, err
	}
	n, err := metisnode.OpenNodeContext(ctx, store, s.image)
	if err != nil {
		return empty, err
	}
	defer func() { _ = n.Close() }()
	reader := archiveReader{peer: archive}
	for n.Head().H < target.H {
		if err := s.restoreArchiveHeight(ctx, &reader, n); err != nil {
			return empty, err
		}
	}
	if n.Head() != target {
		return empty, errors.New("archive recovery Common Head differs")
	}
	return n.CurrentArchiveCursor(), nil
}

func (s *service) restoreArchiveHeight(ctx context.Context, reader *archiveReader, n *metisnode.Node) error {
	archive := reader.peer
	h := n.Head().H + 1
	bundle, err := s.host.FetchBundle(ctx, archive, h)
	if err != nil {
		return archiveFetchError(ctx, archive, err)
	}
	if len(bundle.Record) > 0 {
		// Replay from the isolated parent, but retain signed and L1
		// conflicts on the live node before advancing the disposable store.
		view := s.node.History()
		base, _ := view.SnapshotHead()
		next, err := s.replaySignedArchiveHeight(ctx, view, base, n.CurrentArchiveCursor(), bundle, nil)
		if err != nil {
			return err
		}
		if _, err := n.ReplaySigned(ctx, storage.SignedReplay{Record: bundle.Record, Source: bundle.Source}, nil, nil, nil, nil); err != nil {
			return fmt.Errorf("replay height %d: %w", h, err)
		}
		if n.Head() != next.Head {
			return errors.New("restored archive state differs from authenticated witness")
		}
		return nil
	}
	next, r, err := s.replayProvenArchiveHeight(ctx, reader, n.CurrentArchiveCursor(), bundle)
	if err != nil {
		return err
	}
	if len(bundle.Source) > 0 {
		var source l1source.History
		if err := json.Unmarshal(bundle.Source, &source); err != nil {
			return err
		}
		if err := n.StageReplayHistory(&source, r); err != nil {
			return err
		}
	}
	if protocol.CommitResult(r.Header.Kind) == protocol.Normal {
		keys, err := s.fetchRangeKeys(ctx, n.History(), []peer.ID{archive}, r)
		if err != nil {
			return archiveFetchError(ctx, archive, err)
		}
		for id, key := range keys {
			if err := n.RetainPublicKey(protocol.KeyRecord{Algorithm: key.Algorithm, KeyID: id}, key.PublicKey); err != nil {
				return err
			}
		}
	}
	if err := n.ApplyAcceptedReplay(ctx, r); err != nil {
		return err
	}
	if n.Head() != next.Head {
		return errors.New("restored archive state differs from authenticated witness")
	}
	return nil
}

func (s *service) fetchRecoverySnapshot(ctx context.Context, work string, archive peer.ID, accepted, registered common.Hash) (chainsnapshot.Snapshot, error) {
	var snap chainsnapshot.Snapshot
	file, err := os.CreateTemp(work, ".snapshot-*")
	if err != nil {
		return snap, err
	}
	defer func() { _ = os.Remove(file.Name()) }() // #nosec G703 -- temporary file created in the private recovery workspace.

	err = s.host.FetchRecoverySnapshot(ctx, archive, accepted, registered, file)
	if err != nil {
		err = archiveFetchError(ctx, archive, err)
	} else {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err == nil {
		decoder := json.NewDecoder(file)
		err = decoder.Decode(&snap)
		if err == nil {
			var extra json.RawMessage
			if next := decoder.Decode(&extra); next != io.EOF {
				err = errors.New("unexpected trailing recovery snapshot data")
			}
		}
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return snap, err
	}

	return snap, nil
}
