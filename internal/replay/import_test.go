package replay

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testarchive"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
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
	t.Run("finalized identity", func(t *testing.T) {
		testSnapshotFinalizedIdentity(t, img, run)
	})
	n, err := metisnode.OpenNode(filepath.Join(run, "full"), img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	base, ok := n.SnapshotHead()
	p, err := jsonfile.Read[da.Prepared](filepath.Join(work, "first.batch.json"))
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

func testSnapshotFinalizedIdentity(t *testing.T, img *genesis.Image, run string) {
	dst := t.TempDir()
	stage, err := newReplayWorkspace(t.Context(), dst, img, false, filepath.Join(run, "full"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if stage.node != nil {
			_ = stage.close()
		}
	})
	trust, ok := stage.node.StateCheckpointTrust()
	if !ok {
		t.Fatal("missing authenticated checkpoint")
	}
	s, err := jsonfile.Read[snapshot.Snapshot](filepath.Join(run, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	record, err := s.Accepted(img, trust)
	if err != nil {
		t.Fatal(err)
	}
	cursor := filepath.Join(stage.dir, "genesis", replayCheckpointFile)
	pub := publication.Settlement{Accepted: record, AcceptedID: trust.AcceptedID}
	if _, through, err := resumeReplay(t.Context(), stage.node, cursor, []publication.Settlement{pub}, true); err != nil || through != record.H {
		t.Fatalf("matching checkpoint: H%d, %v", through, err)
	}
	stale := replayCheckpoint{AcceptedID: trust.AcceptedID, Head: stage.node.Head()}
	stale.AcceptedID[0] ^= 1
	if err := saveReplayCheckpoint(filepath.Dir(cursor), cursor, stale); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resumeReplay(t.Context(), stage.node, cursor, []publication.Settlement{pub}, false); err == nil || stage.node.Halted() {
		t.Fatalf("stale cursor must fail without a halt: %v", err)
	}
	if _, _, err := resumeReplay(t.Context(), stage.node, cursor, []publication.Settlement{pub}, true); err != nil {
		t.Fatal(err)
	}
	// Model the output of the finality verifier. A different Settlement
	// instance is not evidence against the imported checkpoint.
	id := func(instance common.Hash) common.Hash {
		return crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), trust.Route.Network[:], instance[:], pub.Accepted.RecordABI())
	}
	other := trust.Route.Instance
	other[0] ^= 1
	pub.AcceptedID = id(other)
	if _, _, err := resumeReplay(t.Context(), stage.node, cursor, []publication.Settlement{pub}, false); err == nil || stage.node.Halted() {
		t.Fatalf("different instance must fail without a halt: %v", err)
	}
	pub.Accepted.ProofConfigHash[0] ^= 1
	pub.AcceptedID = id(trust.Route.Instance)
	if _, _, err := resumeReplay(t.Context(), stage.node, cursor, []publication.Settlement{pub}, false); err == nil || stage.node.Halted() {
		t.Fatalf("a recomputed ID lacks an authenticated publication: %v", err)
	}
	// Exercise the durable handoff of a verified contradiction independently
	// from the synthetic statement rejected above.
	raw, err := json.Marshal([2]common.Hash{trust.AcceptedID, pub.AcceptedID})
	if err != nil {
		t.Fatal(err)
	}
	if err := stage.node.HaltSettlement(raw); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal(err)
	}
	if err := stage.close(); err != nil {
		t.Fatal(err)
	}
	if err := checkConflict(dst); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatalf("lost replay halt: %v", err)
	}
	raw, err = os.ReadFile(filepath.Join(dst, storage.ReplayConflictFile))
	if err != nil || !bytes.Contains(raw, []byte(trust.AcceptedID.Hex())) || !bytes.Contains(raw, []byte(pub.AcceptedID.Hex())) {
		t.Fatalf("missing conflict identities: %s, %v", raw, err)
	}
}

var v1Schedule, _ = protocol.NewSchedule(protocol.ProtocolV1, 0, nil)

func TestFinalizedConflictBeforeBlobRetrieval(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	testarchive.Extract(t, "../noderun/testdata/settlement-conflict.tar.gz", dir)
	img, err := genesis.BuildApproved(filepath.Join(dir, "source"), "../../contracts/out")
	check(err)
	history, dst := filepath.Join(dir, "history"), t.TempDir()
	before, err := Signed(ctx, img, dst, history, history, 5, false, nil)
	check(err)
	evidence := filepath.Join(dir, "publication-evidence-next")
	index, err := jsonfile.Read[publication.Index](filepath.Join(evidence, "publications.json"))
	check(err)
	groups, err := publication.VerifyFinalized(ctx, img, filepath.Join(dir, "route.json"), evidence, 5, index.AcceptedID, publication.ExactEndpoint)
	check(err)
	if len(groups) != 2 || groups[1].Accepted.BlockAnchor != before.BlockAnchor() {
		t.Fatal("matching H5 required")
	}
	// No DA cursor or Blob source exists. H3 already contradicts the live prefix.
	var out bytes.Buffer
	err = Finalized(ctx, &out, img, dst, history, "", true, groups, BlobSources{})
	if !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Errorf("missing H3 halt: %v", err)
	}
	n, err := metisnode.OpenNode(dst, img)
	check(err)
	defer func() { _ = n.Close() }()
	h3, err := n.Records().InstalledHeadAt(3)
	check(err)
	if h3.ConsensusRoot == groups[0].Accepted.ConsensusRoot || !n.Halted() || n.Head() != before {
		t.Fatal("lost the H3 conflict or replaced H5")
	}
}
