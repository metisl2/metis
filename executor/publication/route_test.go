package publication

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/l1source/checkpoint"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestStagedRecordDoesNotAuthorizeArchive(t *testing.T) {
	v, err := jsonfile.Read[struct {
		Accepted   checkpoint.VerifiedAccepted
		AcceptedID common.Hash
	}]("../../spec/testvectors/executor/staged-root.json")
	if err != nil {
		t.Fatal(err)
	}
	post := v.Accepted
	f := frozenEvidence{
		Proof:    bridge.RootProof{AcceptedID: v.AcceptedID, Height: post.H},
		Record:   post.RecordABI(),
		Snapshot: indexer.Snapshot{Head: protocol.Head{H: post.H, E: post.E, BlockID: post.BlockID, ConsensusRoot: post.ConsensusRoot, ExecutionHash: post.ExecutionHash, ExecutionRoot: post.ExecutionRoot}, Checkpoint: post.Outbox},
	}
	if err := f.Snapshot.MatchAccepted(post); err != nil {
		t.Fatal(err)
	}
	if err := f.verifyArchive(t.TempDir(), &genesis.Image{}); err == nil || !strings.Contains(err.Error(), "missing authenticated Accepted evidence") {
		t.Fatalf("staged matching endpoint without independent finality: %v", err)
	}
}

func TestFrozenRouteAtFinalizedDeployment(t *testing.T) {
	work := os.Getenv("METIS_FROZEN_WORK")
	if work == "" {
		t.Skip("requires active signed Ethereum/Beacon deployment and staged RootRef")
	}
	work, err := filepath.Abs(work)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir("../..")
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), "contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	m, err := jsonfile.Read[Manifest](filepath.Join(work, "static-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	read := func(key string) []byte {
		data, err := os.ReadFile(filepath.Join(work, "static-stage", key))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	var f frozenEvidence
	f.Root, err = bridge.DecodeRootIdentity(read("v1/roots/" + m.RootIdentity.Hex() + "/root.bin"))
	if err != nil {
		t.Fatal(err)
	}
	f.Proof, err = bridge.DecodeRootProof(read("v1/root-evidence/" + m.RootIdentity.Hex() + "/" + m.Evidence.Hex() + ".bin"))
	if err != nil {
		t.Fatal(err)
	}
	f.Record = read("v1/accepted/" + f.Proof.AcceptedID.Hex() + "/record.bin")
	final, err := nativeRecord(work, image, f.Proof.AcceptedID)
	if err != nil {
		t.Fatal(err)
	}
	post := final.Record()
	f.Snapshot = indexer.Snapshot{Head: protocol.Head{H: post.H, E: post.E, BlockID: post.BlockID, ConsensusRoot: post.ConsensusRoot, ExecutionRoot: post.ExecutionRoot, ExecutionHash: post.ExecutionHash}, Checkpoint: post.Outbox}
	if err := f.verifyArchive(work, image); err != nil {
		t.Fatal(err)
	}
	f.Record[0] ^= 1
	if err := f.verifyArchive(work, image); err == nil {
		t.Fatal("archived record mismatch was accepted")
	}
}
