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
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

var ErrCandidate = errors.New("batch rejected or missing replay input")

func SignedBatch(ctx context.Context, out io.Writer, img *genesis.Image, dir, history, signed, path string, resume bool) (err error) {
	if dir == "" {
		return errors.New("datadir required")
	}
	m, records, err := readBatch(path, protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain), img.ProfilesAt)
	if err != nil {
		return errors.Join(ErrCandidate, err)
	}
	if signed == "" {
		return errors.Join(ErrCandidate, errors.New("SIGNATURE_AUTH_PENDING: independent signed records are required"))
	}
	stage, err := newReplayWorkspace(ctx, dir, img, resume, "")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stage.close()) }()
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

func installRecords(ctx context.Context, n *metisnode.Node, history, signed string, m da.BatchManifest, records []protocol.ReplayRecord, verified io.Writer) error {
	if base, ok := n.SnapshotHead(); ok && m.StartHeight <= base.H {
		return fmt.Errorf("%w: batch requires replay at or before snapshot base H%d", ErrCandidate, base.H)
	}
	output := json.NewEncoder(verified)
	for i := range records {
		h := m.StartHeight + uint64(i)
		raw, err := readSignedReplay(signed, h, records[i])

		if err == nil && h > n.Head().H {
			err = stageHistory(n, history, h)
		}
		if err == nil {
			err = n.Import(ctx, raw)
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

func readSignedReplay(dir string, height uint64, expected protocol.ReplayRecord) ([]byte, error) {
	file, err := os.Open(filepath.Join(dir, fmt.Sprintf("%d.ssz", height))) // #nosec G304 -- independent archive selected by operator.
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
	record, err := protocol.DecodeRecord(raw)
	if err != nil {
		return nil, err
	}
	inputs, err := record.ReplayInputs()
	if err != nil {
		return nil, err
	}
	equal, err := inputs.EqualInputs(&expected)
	if err != nil {
		return nil, err
	}
	if !equal {
		return nil, errors.New("signed record differs from published replay inputs")
	}
	return raw, nil
}

func readBatch(path string, domain protocol.BlockIDDomain, schedule ...da.ProfilesAt) (da.BatchManifest, []protocol.ReplayRecord, error) {
	var m da.BatchManifest
	manifestFile, err := os.Open(filepath.Join(path, "manifest.json")) // #nosec G304 -- operator-selected retrieval directory.
	if err != nil {
		return da.BatchManifest{}, nil, err
	}
	defer func() { _ = manifestFile.Close() }()
	decoder := json.NewDecoder(manifestFile)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil {
		return da.BatchManifest{}, nil, err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return da.BatchManifest{}, nil, errors.New("trailing manifest data")
	}
	count := m.BlobCount()
	if count == 0 {
		return da.BatchManifest{}, nil, errors.New("invalid blob count")
	}
	blobs := make([]kzg4844.Blob, count)
	hashes, indexErr := jsonfile.Read[[]common.Hash](filepath.Join(path, "blob-hashes.json"))
	if indexErr != nil && !errors.Is(indexErr, os.ErrNotExist) {
		return da.BatchManifest{}, nil, indexErr
	}
	for i := range blobs {
		path := filepath.Join(path, fmt.Sprintf("%d.blob", i))
		b, err := os.ReadFile(path) // #nosec G304 -- caller-selected retrieval directory.
		if err != nil {
			return da.BatchManifest{}, nil, err
		}
		if len(b) != len(blobs[i]) {
			return da.BatchManifest{}, nil, da.BlobMismatch(i)
		}
		copy(blobs[i][:], b)
	}
	var records []protocol.ReplayRecord
	if indexErr == nil {
		records, err = da.RecoverIndexedBatch(m, blobs, hashes, domain, schedule...)
	} else {
		records, err = da.RecoverBatch(m, blobs, domain, schedule...)
	}
	if err != nil {
		return da.BatchManifest{}, nil, err
	}
	return m, records, nil
}

func stageHistory(n *metisnode.Node, dir string, h uint64) error {
	if dir == "" {
		return nil
	}
	src, err := jsonfile.Read[l1source.History](filepath.Join(dir, fmt.Sprintf("%d.history.json", h)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return n.StageHistory(&src)
}
