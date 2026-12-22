package replay

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func TestReadBatchIndexedBlobMismatch(t *testing.T) {
	const fixture = "../../spec/testvectors/da/segment"
	v, err := jsonfile.Read[struct {
		Manifest            da.BatchManifest
		BlobVersionedHashes []common.Hash
	}](filepath.Join(fixture, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, value := range map[string]any{"manifest.json": v.Manifest, "blob-hashes.json": v.BlobVersionedHashes} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join(fixture, "blob.bin"))
	if err != nil {
		t.Fatal(err)
	}
	schedule := v1Schedule
	path := filepath.Join(dir, "0.blob")
	_, _, err = readBatch(dir, schedule)
	if pos, ok := errors.AsType[*da.BlobError](err); !ok || pos.Index != 0 || !errors.Is(err, os.ErrNotExist) || errors.Is(err, da.ErrBlobMismatch) {
		t.Fatalf("missing carrier reported as invalid: %v", err)
	}
	if err := os.WriteFile(path, make([]byte, len(data)), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err = readBatch(dir, schedule)
	if pos, ok := errors.AsType[*da.BlobError](err); !ok || pos.Index != 0 || !errors.Is(err, da.ErrBlobMismatch) {
		t.Fatalf("wrong carrier did not identify the Blob to retry: %v", err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, records, err := readBatch(dir, schedule); err != nil || len(records) != 1 {
		t.Fatalf("recovery with the original Blob: %v", err)
	}
}

// derive.mjs advances its strict cursor only from successful import output.
func TestSnapshotBatchReplayCursor(t *testing.T) {
	run := os.Getenv("METIS_SNAPSHOT_RUN")
	if run == "" {
		t.Skip("requires settlement snapshot archive")
	}
	work := filepath.Dir(run)
	img, err := genesis.BuildApproved(filepath.Join(work, "source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	n, err := metisnode.OpenNode(filepath.Join(run, "full"), img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	base, ok := n.SnapshotHead()
	p, err := jsonfile.Read[da.Prepared](filepath.Join(work, "fulu.batch.json"))
	if err != nil || !ok || p.Manifest.EndHeight != base.H {
		t.Fatalf("expected Batch ending at installed snapshot: %v", err)
	}
	a, err := da.OpenArchive(filepath.Join(work, "archive"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	blobs := make([]kzg4844.Blob, len(p.BlobVersionedHashes))
	for i := range blobs {
		blobs[i], err = a.Blob(p.ID, uint32(i))
		if err != nil {
			t.Fatal(err)
		}
	}
	records, err := da.RecoverBatch(p.Manifest, blobs, img.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	var cursorRows bytes.Buffer
	err = installRecords(t.Context(), n, "", "", p.Manifest, records, &cursorRows)
	if !errors.Is(err, ErrCandidate) || cursorRows.Len() != 0 || n.Head() != base || n.Halted() {
		t.Fatalf("pre-anchor batch advanced replay: rows %q, error %v", cursorRows.Bytes(), err)
	}
}

var v1Schedule, _ = protocol.NewSchedule(protocol.ProtocolV1, 0, nil)
