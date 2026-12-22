package publication

import (
	"context"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestRejectedLiveTaskLeavesNothingToRebuild(t *testing.T) {
	dir := t.TempDir()
	db, err := pebble.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	index, err := indexer.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = index.Close() }()
	v, err := jsonfile.Read[struct {
		Manifest   Manifest
		Accepted   checkpoint.VerifiedAccepted
		AcceptedID common.Hash
	}]("../../spec/testvectors/executor/staged-root.json")
	if err != nil {
		t.Fatal(err)
	}
	cut := settlementview.View{Accepted: v.Accepted, AcceptedID: v.AcceptedID, ExecutionHead: &types.Header{Number: big.NewInt(1)}}
	live := Live{cut: cut, publisher: Publisher{Index: index, Ledger: db}}
	task := Task{Height: v.Accepted.H, Manifest: v.Manifest, Stage: t.TempDir()}
	if err := live.Publish(t.Context(), task); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatalf("unavailable indexed endpoint: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = pebble.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	reopened := Publisher{Ledger: db, Index: index}
	if err := reopened.Rebuild(t.Context(), t.TempDir()); !errors.Is(err, ErrNoCompleted) {
		t.Fatalf("rejected live task became a recovery obligation: %v", err)
	}
}

func TestRejectedPermanentTaskCanBeCorrected(t *testing.T) {
	dir := t.TempDir()
	db, err := pebble.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	idx, err := indexer.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	task := Task{Manifest: Manifest{RootRef: common.Hash{3}, Count: 1}, Height: 5, Stage: "bad"}
	for _, height := range []uint64{5, 4} {
		task.Height = height
		pub := Publisher{Ledger: db, Index: idx}
		err = pub.PublishPermanent(t.Context(), "", task)
		if !errors.Is(err, pebble.ErrNotFound) {
			t.Fatalf("H%d failed to reach index check: %v", height, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, err = pebble.Open(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		task.Stage = "corrected"
	}
	if err := drain(t.Context(), db, time.Now(), func(context.Context, Task) error { return errors.New("rejected task survived restart") }); err != nil {
		t.Fatal(err)
	}
}

func TestPermanentRepairRequiresCompletedIdentity(t *testing.T) {
	db, err := pebble.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	index, err := indexer.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = index.Close() }()
	p := Publisher{Ledger: db, Index: index}
	task := Task{Manifest: Manifest{RootRef: common.Hash{2}, Count: 1}, Height: 4, Stage: "original"}
	reject := func(candidate Task) {
		t.Helper()
		if err := p.RepairPermanent(t.Context(), "", candidate); err == nil || !strings.Contains(err.Error(), "completed publication") {
			t.Fatalf("repair without matching history: %v", err)
		}
	}
	reject(task)
	if err := Promote(db, task); err != nil {
		t.Fatal(err)
	}
	reject(task)
	if err := drain(t.Context(), db, time.Now(), func(_ context.Context, got Task) error {
		if got != task {
			t.Fatalf("pending changed: %v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wrong := task
	wrong.Height++
	reject(wrong)
	wrong = task
	wrong.Manifest.Count++
	reject(wrong)
	task.Stage = "backup"
	if err := p.RepairPermanent(t.Context(), "", task); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatalf("completed identity should require index verification: %v", err)
	}
}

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
