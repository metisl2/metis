package proofverify

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func installedSignatureRange(t *testing.T, network string) (string, *genesis.Image, protocol.Head, da.BatchManifest) {
	t.Helper()
	t.Chdir("../..")
	image, err := genesis.BuildApproved(network, "contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	disk := t.TempDir()
	if err := image.Install(disk); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNode(disk, image)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	wantHead := n.Head()
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	manifest, _, err := da.BuildBatch([][]byte{raw}, image.Schedule, image.GenesisAnchorRoot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return disk, image, wantHead, manifest
}

func TestSignatureFilesVerifyAndImport(t *testing.T) {
	const network = "spec/genesis"
	disk, image, wantHead, manifest := installedSignatureRange(t, network)
	source := image.Schedule.VersionAt(manifest.StartExecutionTime)
	cfgPath, journalPath, artifactPath, id := pinnedSignatureFiles(t, manifest, source)

	for _, install := range []bool{false, true} {
		got, err := SignatureFiles(t.Context(), cfgPath, journalPath, artifactPath, disk, network, install)
		if err != nil || got != id.Hex() {
			t.Fatalf("install=%v: artifact %s, error %v", install, got, err)
		}
		reopened, err := node.OpenNode(disk, image)
		if err != nil {
			t.Fatal(err)
		}
		proof, err := reopened.History().SignatureEvidence(wantHead.H)
		if err != nil || (proof != nil) != install || reopened.Head() != wantHead {
			t.Fatalf("install=%v: unexpected proof presence or changed head: %v", install, err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSignatureFilesAfterSafetyHalt(t *testing.T) {
	const network = "spec/genesis"
	disk, image, head, manifest := installedSignatureRange(t, network)
	n, err := node.OpenNode(disk, image)
	if err != nil {
		t.Fatal(err)
	}
	halt := n.HaltSettlement([]byte("settlement conflict"))
	if err := n.Close(); err != nil || !errors.Is(halt, consensus.ErrSafetyHalt) {
		t.Fatal(err, halt)
	}

	source := image.Schedule.VersionAt(manifest.StartExecutionTime)
	cfg, journal, artifact, id := pinnedSignatureFiles(t, manifest, source)
	got, err := SignatureFiles(t.Context(), cfg, journal, artifact, disk, network, false)
	if err != nil || got != id.Hex() {
		t.Fatalf("audit after halt returned %q, error %v", got, err)
	}
	// The verifier accepts this second artifact, but its journal does not
	// match the installed range. The audit must still compare local history.
	manifest.AuthListCommitment[0] ^= 1
	otherCfg, otherJournal, otherArtifact, _ := pinnedSignatureFiles(t, manifest, source)
	if _, err := SignatureFiles(t.Context(), otherCfg, otherJournal, otherArtifact, disk, network, false); err == nil || err.Error() != "signature journal differs from locally installed history" {
		t.Fatalf("audit of a conflicting journal returned %v", err)
	}
	if _, err := SignatureFiles(t.Context(), cfg, journal, artifact, disk, network, true); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatalf("import after halt returned %v", err)
	}
	reopened, err := node.OpenNode(disk, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	proof, err := reopened.History().SignatureEvidence(head.H)
	if err != nil || proof != nil || reopened.Head() != head || !reopened.Halted() {
		t.Fatalf("unexpected proof, head or halt state after audit and rejected import: %v", err)
	}
}

// pinnedSignatureFiles creates a test verifier which accepts only the exact
// supplied SSZ artifact. This exercises delivery and routing, not a zk proof.
func pinnedSignatureFiles(t *testing.T, manifest da.BatchManifest, source protocol.ProtocolVersion) (string, string, string, common.Hash) {
	t.Helper()
	proofVersion, program, key, format := protocol.SignatureProofVersion(1), common.Hash{2}, common.Hash{3}, common.Hash{4}
	journal := protocol.SignaturePublicValues{
		NetworkInstanceID: manifest.NetworkInstanceID, ProtocolVersion: source, SignatureProofVersion: proofVersion,
		StartHeight: manifest.StartHeight, EndHeight: manifest.EndHeight, ParentBlockID: manifest.ParentBlockID,
		LastBlockID: manifest.LastBlockID, AuthListCommitment: manifest.AuthListCommitment,
	}
	artifact := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: program, VerifyingKeyID: key, FormatID: format, PublicValues: journal.Bytes(), Proof: []byte{5}}
	id, err := artifact.ID()
	if err != nil {
		t.Fatal(err)
	}
	artifactBytes, err := protocol.MarshalSSZ(&artifact)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name string, data []byte, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	body := []byte("#!/bin/sh\ncd \"${0%/*}\" && /usr/bin/cmp - artifact && /bin/cat response\n")
	cfg := SignatureConfig{Executable: write("verifier", body, 0700), ExecutableSHA256: sha256.Sum256(body), NetworkInstanceID: manifest.NetworkInstanceID,
		ProtocolVersion: source, SignatureProofVersion: proofVersion, ProgramID: program, VerifyingKeyID: key, FormatID: format, MaxProofBytes: 32, MaxConcurrent: 1, TimeoutMillis: 1000}
	other := cfg
	other.ProgramID[0]++
	config, err := json.Marshal(SignatureRoutes{other, cfg})
	if err != nil {
		t.Fatal(err)
	}
	write("response", id[:], 0600)
	cfgPath := write("config", config, 0600)
	journalPath := write("journal", journal.Bytes(), 0600)
	artifactPath := write("artifact", artifactBytes, 0600)
	return cfgPath, journalPath, artifactPath, id
}

// TestFinalizedMultiBatchDelivery uses the two actual publications, their
// finalized receipt and a replayed node from settlement-live capacity-range.
// A pinned signature fixture checks routing against the submitted development
// aggregate. Neither artifact is a production proof.
func TestFinalizedMultiBatchDelivery(t *testing.T) {
	work := os.Getenv("METIS_SETTLEMENTS_FIXTURE")
	if work == "" {
		t.Skip("requires a capacity-range settlement-live run")
	}
	t.Chdir("../..")
	path := func(name string) string { return filepath.Join(work, name) }
	pub, err := jsonfile.Read[l1sync.SettlementPublication](path("capacity.verified-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := jsonfile.Read[struct {
		AcceptedID, BatchCommitment, TransactionHash common.Hash
		Proof                                        hexutil.Bytes
	}](path("capacity.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pub.Batches) != 2 || pub.AcceptedID != receipt.AcceptedID || pub.Accepted.BatchCommitment != receipt.BatchCommitment || len(receipt.Proof) == 0 {
		t.Fatal("expected the two-Batch acceptance and its aggregate proof")
	}
	aggregate := filepath.Join(t.TempDir(), "aggregate")
	for i, b := range pub.Batches {
		cfg, journal, artifact, id := pinnedSignatureFiles(t, b.Manifest, protocol.ProtocolV1)
		check := func(proof []byte) ([]byte, error) {
			t.Helper()
			if err := os.WriteFile(aggregate, proof, 0600); err != nil {
				t.Fatal(err)
			}
			return exec.CommandContext(t.Context(), "node", "tools/da/check-proof-delivery.mjs", path("metis-node"), path("metis-da"), cfg, journal, artifact, aggregate, path("source"), path("independent"), path("route.json"), path("publication-evidence-capacity"), receipt.AcceptedID.Hex()).CombinedOutput()
		}
		out, err := check(receipt.Proof)
		if err != nil {
			t.Fatalf("batch %d: %v: %s", i, err, out)
		}
		var got struct{ ArtifactID, BatchID, BatchCommitment, AcceptedID, TransactionHash common.Hash }
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("batch %d: %v: %s", i, err, out)
		}
		if got.ArtifactID != id || got.BatchID != b.BatchID || got.BatchCommitment != receipt.BatchCommitment || got.AcceptedID != receipt.AcceptedID || got.TransactionHash != receipt.TransactionHash {
			t.Fatalf("batch %d: wrong delivery %+v", i, got)
		}
		if i == 0 {
			wrong := bytes.Clone(receipt.Proof)
			wrong[0] ^= 1
			if out, err := check(wrong); err == nil || !bytes.Contains(out, []byte("delivered aggregate differs from finalized acceptRange calldata")) {
				t.Fatalf("expected aggregate mismatch for the internal endpoint: %v: %s", err, out)
			}
		}
	}
}
