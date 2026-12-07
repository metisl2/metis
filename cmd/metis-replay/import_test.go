package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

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
	blobs := make([]kzg4844.Blob, len(p.Manifest.BlobVersionedHashes))
	for i := range blobs {
		blobs[i], err = a.Blob(p.ID, uint32(i))
		if err != nil {
			t.Fatal(err)
		}
	}
	records, err := da.RecoverBatch(p.Manifest, blobs, protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain))
	if err != nil {
		t.Fatal(err)
	}
	var cursorRows bytes.Buffer
	err = installRecords(t.Context(), n, "", p.Manifest, records, &cursorRows)
	if !errors.Is(err, errCandidate) || cursorRows.Len() != 0 || n.Head() != base || n.Halted() {
		t.Fatalf("pre-anchor batch advanced replay: rows %q, error %v", cursorRows.Bytes(), err)
	}
}
