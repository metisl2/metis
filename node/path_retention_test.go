package node

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

func TestPathHistoryProofAndTransactionIndex(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	archive := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/normal-history.tar.gz", archive)
	dir := t.TempDir()
	path := installed(t, dir, img)
	defer func() { _ = path.Close() }()
	if path.StateScheme() != rawdb.PathScheme {
		t.Fatal("new store did not select Path MPT")
	}
	genesis := path.CurrentHeader()
	pinned, err := path.ExecutionChain().StateAt(genesis.Root, genesis.Number, genesis.Time)
	if err != nil {
		t.Fatal(err)
	}
	origin := path.image.FrozenExecution().Origin
	oldTrie, err := pinned.Database().OpenTrie(genesis.Root)
	if err != nil {
		t.Fatal(err)
	}
	for h := uint64(1); h <= 3; h++ {
		// ReplayDirectory checks the signed roots and authenticates the supplied
		// witness before executing against the persistent Path state.
		if err := path.ReplayDirectory(t.Context(), archive, h, nil); err != nil {
			t.Fatal(err)
		}
	}
	var oldProof trienode.ProofList
	if err := oldTrie.Prove(crypto.Keccak256(origin[:]), &oldProof); err != nil {
		t.Fatal("pinned trie lost its root during PathDB commit", err)
	}
	if got, err := trie.VerifyProof(genesis.Root, crypto.Keccak256(origin[:]), oldProof.Set()); err != nil || len(got) == 0 {
		t.Fatal("old view failed to prove under its original root", err)
	}
	if want := img.FreshExecutionAccount(origin).Code; !bytes.Equal(pinned.GetCode(origin), want) || pinned.Error() != nil {
		t.Fatal("pinned state lost the authenticated account", pinned.Error())
	}
	header := path.GetHeaderByNumber(path.image.Execution.Number + 1)
	body := rawdb.ReadBody(path.el, header.Hash(), header.Number.Uint64())
	if len(body.Transactions) == 0 || path.head.E <= header.Number.Uint64() {
		t.Fatal("fixture needs an old transaction-bearing execution block")
	}
	hashAt := body.Transactions[0].Hash()
	if _, _, err := path.MaintainTransactionIndex(1); err != nil {
		t.Fatal(err)
	}
	if err := path.Close(); err != nil {
		t.Fatal(err)
	}
	path, err = OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	chain := path.ExecutionChain()
	if tx, _, _, err := chain.PublishedTransaction(hashAt); err != nil || tx != nil {
		t.Fatal("pruned hash lookup reappeared on restart", err)
	}
	if block := chain.GetBlock(header.Hash(), header.Number.Uint64()); block == nil || block.Transactions()[0].Hash() != hashAt {
		t.Fatal("index pruning changed the original block")
	}
	if _, _, err := path.MaintainTransactionIndex(0); err != nil {
		t.Fatal(err)
	}
	if receipt, err := chain.TransactionReceipt(hashAt); err != nil || receipt == nil {
		t.Fatal("rebuilding hash indexes did not restore the receipt lookup", err)
	}

	key := path.image.FrozenExecution().Origin
	for _, h := range []*types.Header{path.GetHeaderByNumber(path.image.Execution.Number), header} {
		db, err := chain.StateAt(h.Root, h.Number, h.Time)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := db.Database().OpenTrie(h.Root)
		if err != nil {
			t.Fatal(err)
		}
		var proof trienode.ProofList
		secure := crypto.Keccak256(key[:])
		if err := tr.Prove(secure, &proof); err != nil {
			t.Fatal(err)
		}
		got, err := trie.VerifyProof(h.Root, secure, proof.Set())
		if err != nil || len(got) == 0 {
			t.Fatal("historical proof did not open under the canonical root", err)
		}
		var account types.StateAccount
		if err := rlp.DecodeBytes(got, &account); err != nil {
			t.Fatal(err)
		}
		if want := crypto.Keccak256Hash(img.FreshExecutionAccount(key).Code); !bytes.Equal(account.CodeHash, want[:]) {
			t.Fatal("proof opened an unexpected Origin contract")
		}
	}
}

func TestFinalizedStateRotation(t *testing.T) {
	run := os.Getenv("METIS_SNAPSHOT_RUN")
	if run == "" {
		t.Skip("requires settlement snapshot archive")
	}
	img := testgenesis.Approved(t)
	snapshot, err := jsonfile.Read[chainsnapshot.Snapshot](filepath.Join(run, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	trust, err := jsonfile.Read[chainsnapshot.Trust](filepath.Join(run, "trust.json"))
	if err != nil {
		t.Fatal(err)
	}
	if dir := os.Getenv("METIS_ROTATION_DIR"); dir != "" {
		n, err := OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = n.Close() }()
		stage := os.Getenv("METIS_ROTATION_CRASH")
		job, err := n.History().PrepareStateRotation(t.Context(), trust, snapshot.Registration, snapshot.Evidence)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := job.Close(); err != nil {
				t.Error(err)
			}
		})
		anchor := job.working.base.Head
		outbox, err := n.InstalledOutbox(anchor)
		if err != nil {
			t.Fatal(err)
		}
		record := protocol.FinalizedRange{ID: trust.AcceptedID, RegisteredID: trust.RegisteredID, Head: anchor, Outbox: &outbox}
		observer := protocol.SettlementView{
			Network: trust.Route.Network, Instance: trust.Route.Instance, Genesis: img.Commitments.GenesisBlockID,
			CanonicalView: common.Hash{1}, SafeView: common.Hash{2},
			Finalized: &anchor, FinalizedID: trust.AcceptedID, FinalizedRecords: []protocol.FinalizedRange{record},
		}
		writeObserver := func() {
			t.Helper()
			candidate := observer
			n.settlement.current.Store(&candidate)
		}
		if stage == "state-prepared" {
			observer.FinalizedRecords = nil
			writeObserver()
			n.Coordinator().Lock()
			cleanup, err := n.PublishStateRotation(t.Context(), job)
			n.Coordinator().Unlock()
			if cleanup != nil || err == nil || !strings.Contains(err.Error(), "waiting for the verified finalized checkpoint") || n.StateAnchor() != job.parent {
				t.Fatal("state rotation used a withdrawn finalized checkpoint", err)
			}
			observer.FinalizedRecords = []protocol.FinalizedRange{record}
		}
		if stage == "finality-replaced" {
			observer.FinalizedID[0] ^= 1
			observer.FinalizedRecords[0].ID = observer.FinalizedID
		}
		writeObserver()
		n.afterSync = func(at string) {
			if at == stage {
				os.Exit(73)
			}
		}
		n.Coordinator().Lock()
		cleanup, err := n.PublishStateRotation(t.Context(), job)
		n.Coordinator().Unlock()
		if stage == "finality-replaced" {
			if cleanup != nil || !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.StateAnchor() != job.parent {
				t.Fatal("state rotation did not halt on a replacement finalized identity", err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := cleanup(); err != nil {
			t.Fatal(err)
		}
		t.Fatal("expected exit before cleanup")
	}
	archive := filepath.Join(filepath.Dir(run), "history")
	for _, stage := range []string{"state-prepared", "state-published", "finality-replaced"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			n := installed(t, dir, img)
			if err := n.ReplayDirectory(t.Context(), archive, 5, nil); err != nil {
				t.Fatal(err)
			}
			latest := n.Head()
			old, err := n.Records().InstalledHeadAt(1)
			if err != nil {
				t.Fatal(err)
			}
			oldHeader := n.GetHeader(old.ExecutionHash, old.E)
			oldReceipts := rawdb.ReadReceiptsRLP(n.el, old.ExecutionHash, old.E)
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFinalizedStateRotation$")
			cmd.Env = append(os.Environ(), "METIS_ROTATION_DIR="+dir, "METIS_ROTATION_CRASH="+stage)
			out, err := cmd.CombinedOutput()
			wantExit := 73
			if stage == "finality-replaced" {
				wantExit = 0
			}
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != wantExit {
				t.Fatalf("rotation did not reach %s: %s: %v", stage, out, err)
			}
			n, err = OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = n.Close() }()
			if n.Head() != latest {
				t.Fatal("offline recovery changed the common head")
			}
			if n.Halted() != (stage == "finality-replaced") {
				t.Fatal("finality conflict did not survive reopening the node")
			}
			committed := stage == "state-published"
			anchor := n.StateAnchor()
			if committed != (anchor.H == snapshot.Header.Height) {
				t.Fatalf("selected checkpoint H%d after %s", anchor.H, stage)
			}
			_, retired := os.Stat(filepath.Join(dir, "genesis", storage.InitialStateDirectory))
			if committed && !errors.Is(retired, os.ErrNotExist) || !committed && retired != nil {
				t.Fatalf("previous state directory after %s: %v", stage, retired)
			}
			if _, _, err := n.InstalledView().NativeStateAt(old.H); (err != nil) != committed {
				t.Fatalf("old consensus state after %s: %v", stage, err)
			}
			if installed, err := n.Records().InstalledHeadAt(old.H); err != nil || installed != old {
				t.Fatal("lost installed history identity", err)
			}
			if n.GetHeader(old.ExecutionHash, old.E).Hash() != oldHeader.Hash() ||
				!bytes.Equal(oldReceipts, rawdb.ReadReceiptsRLP(n.el, old.ExecutionHash, old.E)) {
				t.Fatal("state rotation removed original execution history")
			}
			if committed && anchor.E > img.Execution.Number {
				genesis := n.GetHeaderByNumber(img.Execution.Number)
				_, err := n.ExecutionChain().StateAt(genesis.Root, genesis.Number, genesis.Time)
				if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("before E %d", anchor.E)) {
					t.Fatal("expired Ethereum state did not report retained boundary", err)
				}
			}
		})
	}
}
