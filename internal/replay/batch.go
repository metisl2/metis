package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/replay/settled"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

var ErrCandidate = errors.New("batch rejected or missing replay input")

func SignedBatch(ctx context.Context, out io.Writer, img *genesis.Image, dir, history, signed, path string, resume bool) (err error) {
	if dir == "" {
		return errors.New("datadir required")
	}
	m, err := jsonfile.Strict[da.BatchManifest](filepath.Join(path, "manifest.json"))
	if err != nil {
		return errors.Join(ErrCandidate, err)
	}
	stage, err := newReplayWorkspace(ctx, dir, img, resume, "")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stage.close()) }()
	if m.StartHeight == 0 {
		return errors.Join(ErrCandidate, errors.New("invalid Batch start height"))
	}
	parent, err := stage.node.History().InstalledPublication(m.StartHeight - 1)
	if err != nil || parent == nil || parent.Head.BlockID != m.ParentBlockID {
		return errors.Join(ErrCandidate, err, errors.New("unavailable or mismatched signed Batch parent"))
	}
	records, err := readBatch(path, m, img.Schedule, parent.AnchorRoot)
	if err != nil {
		return errors.Join(ErrCandidate, err)
	}
	// Report a bad carrier and its retry index before requesting the
	// independent signatures of a successfully decoded Batch.
	if signed == "" {
		return errors.Join(ErrCandidate, errors.New("SIGNATURE_AUTH_PENDING: independent signed records are required"))
	}
	var output bytes.Buffer
	if err := installRecords(ctx, stage.node, history, signed, m, records, &output); err != nil {
		return err
	}
	if err := stage.publish(ctx); err != nil {
		return err
	}
	_, err = output.WriteTo(out)
	return err
}

func installRecords(ctx context.Context, n *metisnode.Node, history, signed string, m da.BatchManifest, records []protocol.PublicReplay, verified io.Writer) error {
	if base, ok := n.SnapshotHead(); ok && m.StartHeight <= base.H {
		return fmt.Errorf("%w: batch requires replay at or before snapshot base H%d", ErrCandidate, base.H)
	}
	disk, err := os.OpenRoot(signed)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: SIGNATURE_AUTH_PENDING: missing signed height %d", ErrCandidate, m.StartHeight)
	}
	if err != nil {
		return err
	}
	defer func() { _ = disk.Close() }()
	output := json.NewEncoder(verified)
	for i := range records {
		h := m.StartHeight + uint64(i)
		raw, err := readSignedReplay(disk, h)
		if err == nil {
			err = importSignedReplay(ctx, n, history, disk, h, raw, &records[i])
		}
		if err != nil {
			var ioErr *os.PathError
			switch {
			case n.Halted():
				return errors.Join(consensus.ErrSafetyHalt, err)
			case errors.As(err, &ioErr), ctx.Err() != nil:
				return err
			default:
				return fmt.Errorf("height %d: %w", h, errors.Join(ErrCandidate, err))
			}
		}
		head, err := n.Records().InstalledHeadAt(h)
		if err != nil {
			return err
		}
		if err = output.Encode(head); err != nil {
			return err
		}
	}
	return nil
}

func importSignedReplay(ctx context.Context, n *metisnode.Node, history string, disk *os.Root, h uint64, raw []byte, expected *protocol.PublicReplay) error {
	record, err := protocol.DecodeRecord(raw)
	if err != nil {
		return err
	}
	if record.Header.Height != h {
		if expected != nil {
			return errors.New("signed record differs from published replay inputs")
		}
		return fmt.Errorf("archive returned height %d for %d", record.Header.Height, h)
	}
	overlap := h <= n.Head().H
	if overlap {
		// Authenticate a competing header before checking its body or asking
		// for History. Never stage a new candidate for an installed height.
		if err := n.Import(ctx, raw); err != nil {
			return err
		}
	}
	input, err := record.PublicReplay()
	if err != nil {
		return err
	}
	if expected != nil && !input.Equal(*expected) {
		return errors.New("signed record differs from published replay inputs")
	}
	if overlap {
		return checkSignedOverlap(ctx, n, history, disk, raw, input)
	}
	src, err := settled.ReadHistory(history, h)
	if err != nil {
		return err
	}
	if err := n.StageReplayHistory(src, &input); err != nil {
		return err
	}
	return n.Import(ctx, raw)
}

func checkSignedOverlap(ctx context.Context, n *metisnode.Node, history string, disk *os.Root, raw []byte, input protocol.PublicReplay) error {
	h := input.Header().Height
	src, err := settled.ReadHistory(history, h)
	if err != nil {
		return err
	}
	if input.Kind() == protocol.InvalidPayload {
		installed, err := n.Records().InstalledReplay(h)
		if err != nil {
			return err
		}
		if _, ok := installed.Native(); !ok {
			witness, err := disk.ReadFile(fmt.Sprintf("%d.witness.rlp", h))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("native penalty witness H%d: %w", h, err)
			}
			b := storage.ReplayBundle{Record: raw, Witness: witness}
			if src != nil {
				b.Source, err = json.Marshal(src)
				if err != nil {
					return err
				}
			}
			_, _, err = n.VerifyInstalledPenalty(ctx, h, b)
			return err
		}
	}
	return n.ObserveReplayHistory(&input, src)
}

func readSignedReplay(disk *os.Root, height uint64) ([]byte, error) {
	file, err := disk.Open(fmt.Sprintf("%d.ssz", height))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("SIGNATURE_AUTH_PENDING: missing signed height %d", height)
	}
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, protocol.MaxRecordBytes+1))
	if err := errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	return raw, nil
}

func readBatch(path string, m da.BatchManifest, schedule protocol.Schedule, published common.Hash) ([]protocol.PublicReplay, error) {
	count := m.BlobCount()
	if count == 0 {
		return nil, errors.New("invalid blob count")
	}
	blobs := make([]kzg4844.Blob, count)
	hashes, indexErr := jsonfile.Read[[]common.Hash](filepath.Join(path, "blob-hashes.json"))
	if indexErr != nil && !errors.Is(indexErr, os.ErrNotExist) {
		return nil, indexErr
	}
	for i := range blobs {
		path := filepath.Join(path, fmt.Sprintf("%d.blob", i))
		b, err := os.ReadFile(path) // #nosec G304 -- caller-selected retrieval directory.
		if err != nil {
			return nil, &da.BlobError{Index: i, Err: err}
		}
		if len(b) != len(blobs[i]) {
			return nil, &da.BlobError{Index: i, Err: da.ErrBlobMismatch}
		}
		copy(blobs[i][:], b)
	}
	if indexErr == nil {
		return da.RecoverIndexedBatch(m, blobs, hashes, schedule, published)
	}
	return da.RecoverBatch(m, blobs, schedule, published)
}
