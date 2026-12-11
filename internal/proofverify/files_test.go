package proofverify

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func TestSignatureFilesVerifyAndImport(t *testing.T) {
	t.Chdir("../..")
	const network = "spec/genesis"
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
	manifest, _, err := da.BuildBatch([][]byte{raw}, protocol.BlockIDDomain(image.ConsensusProfile().BlockDomain))
	if err != nil {
		t.Fatal(err)
	}
	source, _ := image.ProfilesAt(manifest.StartHeight)
	profile, program, key, format := common.Hash{1}, common.Hash{2}, common.Hash{3}, common.Hash{4}
	journal := protocol.SignaturePublicValues{
		NetworkInstanceID: manifest.NetworkInstanceID, SourceProfileID: source, SignatureProfileID: profile,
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
		SourceProfileID: source, SignatureProfileID: profile, ProgramID: program, VerifyingKeyID: key, FormatID: format, MaxProofBytes: 32, MaxConcurrent: 1, TimeoutMillis: 1000}
	config, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	write("response", id[:], 0600)
	cfgPath := write("config", config, 0600)
	journalPath := write("journal", journal.Bytes(), 0600)
	artifactPath := write("artifact", artifactBytes, 0600)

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
