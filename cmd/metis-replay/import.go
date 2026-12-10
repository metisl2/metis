package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func addImportCommands(root *cobra.Command) {
	imp := &cobra.Command{Use: "import DIRECTORY", Args: cobra.ExactArgs(1), Short: "Verify and install a retrieved manifest.json and ordered N.blob files"}
	dir := imp.Flags().String("datadir", "", "offline destination")
	source := imp.Flags().String("network", "", "approved Genesis network directory")
	history := imp.Flags().String("history", "", "independent directory of optional H.history.json evidence")
	signed := imp.Flags().String("records", "", "independent signed H.ssz inputs")
	imp.RunE = withReplaySignals(func(cmd *cobra.Command, args []string) error {
		err := importBatch(cmd.Context(), *dir, *source, *history, *signed, args[0])
		if mismatch, ok := errors.AsType[da.BlobMismatch](err); ok {
			_, _ = fmt.Fprintln(os.Stdout, int(mismatch))
			os.Exit(3)
		}
		if errors.Is(err, errCandidate) {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return err
	})
	mirror := &cobra.Command{Use: "fetch-blob VERSIONED_HASH URL...", Args: cobra.MinimumNArgs(2), Short: "Read the first matching original Blob from the supplied mirrors"}
	mirror.RunE = withReplaySignals(func(cmd *cobra.Command, args []string) error {
		err := fetchBlob(cmd.Context(), args, os.Stdout)
		if errors.Is(err, errInvalidMirrorBlob) {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return err
	})
	root.AddCommand(imp, mirror)
}

var errCandidate = errors.New("batch rejected or missing replay input")

func importBatch(ctx context.Context, dir, source, history, signed, path string) (err error) {
	if dir == "" {
		return errors.New("datadir required")
	}
	img, err := genesis.BuildApproved(source, "contracts/out")
	if err != nil {
		return err
	}
	m, records, err := readBatch(path, protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain), img.ProfilesAt)
	if err != nil {
		return errors.Join(errCandidate, err)
	}
	if signed == "" {
		return errors.Join(errCandidate, errors.New("SIGNATURE_AUTH_PENDING: independent signed records are required"))
	}
	stage, err := newReplayWorkspace(ctx, dir, img, true, "")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stage.close()) }()
	var output bytes.Buffer
	if err := installRecords(ctx, stage.node, history, signed, m, records, &output); err != nil {
		return err
	}
	if err := stage.publish(); err != nil {
		return err
	}
	_, err = output.WriteTo(os.Stdout)
	return err
}

func installRecords(ctx context.Context, n *metisnode.Node, history, signed string, m da.BatchManifest, records []protocol.ReplayRecord, verified io.Writer) error {
	if base, ok := n.SnapshotHead(); ok && m.StartHeight <= base.H {
		return fmt.Errorf("%w: batch requires replay at or before snapshot base H%d", errCandidate, base.H)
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
				return fmt.Errorf("height %d: %w", h, errors.Join(errCandidate, err))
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

var errInvalidMirrorBlob = errors.New("invalid mirror blob")

func fetchBlob(ctx context.Context, args []string, dst io.Writer) error {
	var expected common.Hash
	if err := expected.UnmarshalText([]byte(args[0])); err != nil {
		return err
	}
	var reasons []error
	for _, url := range args[1:] {
		var blob kzg4844.Blob
		read, cancel := context.WithTimeout(ctx, 30*time.Second)
		data, err := readMirror(read, url, len(blob))
		cancel()
		if err != nil {
			if errors.Is(err, errObjectTooLarge) {
				err = errors.Join(errInvalidMirrorBlob, err)
			}
			reasons = append(reasons, err)
			continue
		}
		if _, err := dastore.DecodeBlob(data, expected); err != nil {
			reasons = append(reasons, errors.Join(errInvalidMirrorBlob, err))
			continue
		}
		_, err = dst.Write(data)
		return err
	}
	return errors.Join(reasons...)
}

var errObjectTooLarge = errors.New("blob object exceeds extent")

func readMirror(ctx context.Context, url string, maximum int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mirror returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maximum)+1))
	if len(data) > maximum {
		return nil, errObjectTooLarge
	}
	return data, err
}
