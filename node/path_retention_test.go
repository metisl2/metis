package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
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
	fees := captureFeeHistory(t, path, header)
	fees.assertTxLookup(t, path, true)
	maintain := func(window, wantTail uint64) {
		t.Helper()
		for {
			changed, more, err := path.MaintainTransactionIndex(window)
			if err != nil || more && !changed {
				t.Fatalf("transaction index maintenance made no progress: %v", err)
			}
			if !more {
				break
			}
		}
		if tail := rawdb.ReadTxIndexTail(path.el); tail == nil || *tail != wantTail {
			t.Fatalf("transaction index did not reach E%d", wantTail)
		}
	}
	maintain(1, path.head.E)
	fees.assertBlock(t, path)
	fees.assertTxLookup(t, path, false)
	if err := path.Close(); err != nil {
		t.Fatal(err)
	}
	path, err = OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	chain := path.ExecutionChain()
	if tail := rawdb.ReadTxIndexTail(path.el); tail == nil || *tail != path.Head().E {
		t.Fatal("pruned lookup tail did not survive restart")
	}
	if tx, _, _, err := chain.PublishedTransaction(hashAt); err != nil || tx != nil {
		t.Fatal("pruned hash lookup reappeared on restart", err)
	}
	if block := chain.GetBlock(header.Hash(), header.Number.Uint64()); block == nil || block.Transactions()[0].Hash() != hashAt {
		t.Fatal("index pruning changed the original block")
	}
	fees.assertBlock(t, path)
	fees.assertTxLookup(t, path, false)
	maintain(0, path.image.Execution.Number+1)
	fees.assertBlock(t, path)
	fees.assertTxLookup(t, path, true)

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
	const publishedTip = "state-published-tip"
	run := os.Getenv("METIS_SNAPSHOT_RUN")
	if run == "" {
		t.Skip("requires settlement snapshot archive")
	}
	img := testgenesis.Approved(t)
	base, err := jsonfile.Read[chainsnapshot.Base](filepath.Join(run, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	trust, err := jsonfile.Read[chainsnapshot.Trust](filepath.Join(run, "trust.json"))
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Dir(run)
	tip, err := jsonfile.Read[struct {
		AcceptedID common.Hash
		Height     uint64
	}](filepath.Join(work, "next.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The later Accepted record puts E1 strictly below the new E2 state
	// boundary. The same registered checkpoint already authenticates both.
	tipEvidence, err := jsonfile.Read[checkpoint.AcceptedEvidence](filepath.Join(work, "accepted-finality",
		fmt.Sprintf("%s.%s.evidence.json", tip.AcceptedID, trust.RegisteredID)))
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
		if stage == publishedTip {
			trust.AcceptedID, base.Evidence = tip.AcceptedID, tipEvidence
			stage = "state-published"
		}
		job, err := n.History().PrepareStateRotation(t.Context(), trust, base.Registration, base.Evidence)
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
		record := protocol.FinalizedRange{ID: trust.AcceptedID, RegisteredID: trust.RegisteredID, HistoryVersion: trust.HistoryVersion, Head: anchor.BlockAnchor(), Outbox: &outbox}
		observer := protocol.SettlementFacts{
			Network: trust.Route.Network, Instance: trust.Route.Instance, Genesis: img.Commitments.GenesisBlockID,
			CanonicalView: common.Hash{1}, SafeView: common.Hash{2},
			Finalized: new(anchor.BlockAnchor()), FinalizedID: trust.AcceptedID, FinalizedRecords: []protocol.FinalizedRange{record},
		}
		writeObserver := func() {
			t.Helper()
			candidate := observer
			n.settlement.current.Store(&settlementObservation{facts: candidate})
		}
		if stage == "state-prepared" {
			observer.FinalizedRecords = nil
			writeObserver()
			n.runtime.coordinator.Lock()
			cleanup, err := n.PublishStateRotation(t.Context(), job)
			n.runtime.coordinator.Unlock()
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
		n.runtime.coordinator.Lock()
		cleanup, err := n.PublishStateRotation(t.Context(), job)
		n.runtime.coordinator.Unlock()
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
	archive := filepath.Join(work, "history")
	crash := func(t *testing.T, dir, stage string) {
		t.Helper()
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
	}
	t.Run("Recovered", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.CopyFS(dir, os.DirFS(filepath.Join(work, "recovered"))); err != nil {
			t.Fatal(err)
		}
		for _, step := range []struct {
			stage  string
			anchor uint64
		}{{"state-prepared", 0}, {"state-published", 2}, {publishedTip, 5}} {
			crash(t, dir, step.stage)
			n, err := OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			if n.StateAnchor().H != step.anchor || n.Head().H != 5 || n.Halted() {
				t.Fatalf("failed to recover H%d after %s", step.anchor, step.stage)
			}
			a, err := n.Records().InstalledPublicReplay(1)
			if err != nil {
				t.Fatal(err)
			}
			b, err := n.Records().InstalledPublicReplay(2)
			if err != nil {
				t.Fatal(err)
			}
			rootA, rootB := a.Body().BuildContext().PublicationPlan, b.Body().BuildContext().PublicationPlan
			if rootA == rootB || n.source.parentRoot != rootB || n.source.applied != rootA {
				t.Fatal("lost H5 Published or Applied after", step.stage)
			}
			if step.anchor == 2 && (n.base.Source.parentRoot != rootA || n.base.Source.applied != img.GenesisAnchorRoot()) {
				t.Fatal("CL-only candidate replaced the H2 publication")
			}
			if step.anchor == 5 && (n.base.Source.parentRoot != rootB || n.base.Source.applied != rootA) {
				t.Fatal("H5 did not inherit H4's Published and Applied")
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
		}
		for _, field := range []string{"Published", "Applied", "Origin", "Accepted", "Evidence", "Commit"} {
			t.Run(field, func(t *testing.T) {
				damaged := t.TempDir()
				if err := os.CopyFS(damaged, os.DirFS(dir)); err != nil {
					t.Fatal(err)
				}
				db, err := pebble.New(filepath.Join(damaged, "genesis", "cl"), 16, 16, "", false)
				if err != nil {
					t.Fatal(err)
				}
				g, err := readStateGeneration(db)
				if err != nil || g.Checkpoint == nil {
					t.Fatal("missing local generation", err)
				}
				c := g.Checkpoint
				switch field {
				case "Published":
					c.Published = c.Applied
				case "Applied":
					c.Applied = c.Published
				case "Origin":
					c.OriginStorageRoot[0] ^= 1
				case "Accepted":
					c.Trust.AcceptedID[0] ^= 1
				case "Commit":
					// H2 is an Accepted endpoint below the current state
					// generation. A damaged index must not establish a fork.
					if err := db.Put(storage.CommitKey(2), common.Hash{123}.Bytes()); err != nil {
						t.Fatal(err)
					}
				case "Evidence":
					ref, err := db.Get(recoveredHeightKey(2))
					if err != nil {
						t.Fatal(err)
					}
					ref[len(ref)-1] ^= 1
					if err := db.Put(recoveredHeightKey(2), ref); err != nil {
						t.Fatal(err)
					}
				}
				data, err := json.Marshal(g)
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(db.Put([]byte(stateGenerationKey), data), db.Close()); err != nil {
					t.Fatal(err)
				}
				if opened, err := OpenNode(damaged, img); err == nil {
					_ = opened.Close()
					t.Fatal("reopened with invalid checkpoint", field)
				} else if field == "Commit" && !strings.Contains(err.Error(), "installed replay header differs from commit") {
					t.Fatal("misclassified retained commit damage", err)
				}
			})
		}
	})
	t.Run("imported history", func(t *testing.T) {
		snap, err := jsonfile.Read[chainsnapshot.Snapshot](filepath.Join(run, "snapshot.json"))
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := InstallSnapshot(dir, img, &snap, trust); err != nil {
			t.Fatal(err)
		}
		n, err := OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		// H3 and H4 are distinct UPDATE obligations against the imported
		// Published. The successful H3 delivery cannot supply a missing H4.
		incomplete := t.TempDir()
		if err := os.CopyFS(incomplete, os.DirFS(archive)); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(incomplete, "4.history.json")); err != nil {
			t.Fatal(err)
		}
		if err := n.ReplayDirectory(t.Context(), incomplete, tip.Height, nil); !errors.Is(err, storage.ErrPublishedSourceMissing) ||
			n.Head().H != 3 || n.Halted() {
			t.Fatalf("expected a retryable H4 source gap at H%d: %v", n.Head().H, err)
		}
		// A later History window can reach this CL-only endpoint after EL
		// state has rotated past the imported snapshot. Its Applied root
		// still comes from the snapshot, independently of the new checkpoint.
		mid := n.CurrentArchiveCursor()
		domains := [2]string{"a", "b"}
		archives := [2]VerifiedArchive{{NativeDomain: "a", Cursor: mid}, {NativeDomain: "b", Cursor: mid}}
		if err := n.checkHistoryArchives(mid.Head, domains, archives); err != nil {
			t.Fatal("archive before state rotation", err)
		}
		if err := n.ReplayDirectory(t.Context(), archive, tip.Height, nil); err != nil {
			t.Fatal(err)
		}
		first := base.Header.Height + 1
		before := make(map[uint64]Archive)
		for h := first; h <= tip.Height; h++ {
			before[h], err = n.ExportArchive(t.Context(), h)
			if err != nil {
				t.Fatal(h, err)
			}
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		crash(t, dir, publishedTip)
		unrelated, err := os.ReadFile(filepath.Join(archive, "1.history.json"))
		if err != nil {
			t.Fatal(err)
		}
		for name, proof := range map[string][]byte{"empty History": []byte("{}"), "wrong History": unrelated} {
			t.Run(name, func(t *testing.T) {
				damaged := t.TempDir()
				if err := os.CopyFS(damaged, os.DirFS(dir)); err != nil {
					t.Fatal(err)
				}
				db, err := pebble.New(filepath.Join(damaged, "genesis", "cl"), 16, 16, "", false)
				if err != nil {
					t.Fatal(err)
				}
				key, _, err := storage.ReadReferencedSource(db, first)
				if err != nil || key == nil {
					_ = db.Close()
					t.Fatal("missing retained UPDATE", err)
				}
				if err := errors.Join(db.Put(key, proof), db.Close()); err != nil {
					t.Fatal(err)
				}
				if opened, err := OpenNode(damaged, img); err == nil {
					_ = opened.Close()
					t.Fatal("reopened with a damaged native UPDATE proof")
				} else if !strings.Contains(err.Error(), "state checkpoint native UPDATE H3") || errors.Is(err, l1source.ErrFinalityConflict) {
					t.Fatal("misclassified local proof damage", err)
				}
			})
		}
		n, err = OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = n.Close() }()
		if n.Records().FirstRecord() != first || n.StateAnchor().H != tip.Height {
			t.Fatal("lost imported boundary or rotated state")
		}
		if err := n.checkHistoryArchives(mid.Head, domains, archives); err != nil {
			t.Fatal("lost Applied for a CL-only archive after state rotation", err)
		}
		for _, field := range []string{"Applied", "OriginStorageRoot"} {
			bad := archives
			for i := range bad {
				if field == "Applied" {
					bad[i].Cursor.Applied[0] ^= 1
				} else {
					bad[i].Cursor.OriginStorageRoot[0] ^= 1
				}
			}
			if err := n.checkHistoryArchives(mid.Head, domains, bad); err == nil {
				t.Fatal("accepted two matching archives with an incorrect", field)
			}
		}
		later := trust
		later.AcceptedID = tip.AcceptedID
		external, err := n.ExportSnapshot(t.Context(), later, base.Registration, tipEvidence, nil)
		if err != nil || len(external.Sources) != 2 {
			t.Fatal("lost original source chain during state rotation", err)
		}
		if err := InstallSnapshot(t.TempDir(), img, external, later); err != nil {
			t.Fatal("independent import of the re-exported snapshot", err)
		}
		for h := first; h <= tip.Height; h++ {
			got, err := n.ExportArchive(t.Context(), h)
			if err != nil || !reflect.DeepEqual(before[h], got) {
				t.Errorf("retained archive H%d differs after rotation: %v", h, err)
			}
		}
	})
	for _, stage := range []string{"state-prepared", "state-published", publishedTip, "finality-replaced"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			n := installed(t, dir, img)
			if err := n.ReplayDirectory(t.Context(), archive, tip.Height, nil); err != nil {
				t.Fatal(err)
			}
			latest := n.Head()
			before, err := n.ExportArchive(t.Context(), latest.H)
			if err != nil || before.Candidate == nil {
				t.Fatal("missing tip execution penalty before rotation", err)
			}
			historicalAnchor, err := n.Records().InstalledHeadAt(base.Header.Height)
			if err != nil || historicalAnchor.E >= latest.E || historicalAnchor.H >= latest.H {
				t.Fatal("historical checkpoint needs an installed execution suffix", err)
			}
			old, err := n.Records().InstalledHeadAt(1)
			if err != nil {
				t.Fatal(err)
			}
			oldHeader := n.GetHeader(old.ExecutionHash, old.E)
			fees := captureFeeHistory(t, n, oldHeader)
			fees.assertTxLookup(t, n, true)
			if _, err := n.ExecutionChain().StateAt(oldHeader.Root, oldHeader.Number, oldHeader.Time); err != nil {
				t.Fatal("expected state for the fee-bearing block before rotation", err)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			crash(t, dir, stage)
			if stage == "state-published" {
				checkRotatedBatch(t, work, dir, img, historicalAnchor)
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
			after, err := n.ExportArchive(t.Context(), latest.H)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("rotation changed the retained penalty archive", err)
			}
			committed := stage == "state-published" || stage == publishedTip
			anchor := n.StateAnchor()
			wantAnchor := n.Records().GenesisHead()
			switch stage {
			case "state-published":
				wantAnchor = historicalAnchor
			case publishedTip:
				wantAnchor = latest
			}
			if anchor != wantAnchor {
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
			fees.assertBlock(t, n)
			fees.assertTxLookup(t, n, true)
			if committed && anchor.E > img.Execution.Number {
				genesis := n.GetHeaderByNumber(img.Execution.Number)
				_, err := n.ExecutionChain().StateAt(genesis.Root, genesis.Number, genesis.Time)
				if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("before E %d", anchor.E)) {
					t.Fatal("expired Ethereum state did not report retained boundary", err)
				}
			}
			_, err = n.ExecutionChain().StateAt(oldHeader.Root, oldHeader.Number, oldHeader.Time)
			if stage == publishedTip {
				if old.E >= anchor.E || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("before E %d", anchor.E)) {
					t.Fatalf("fee-bearing state E%d should be outside coverage starting at E%d: %v", old.E, anchor.E, err)
				}
				t.Logf("state rotated to H%d/E%d, preserving fee history at E%d", anchor.H, anchor.E, old.E)
			} else if err != nil {
				t.Fatalf("fee-bearing state E%d should remain readable at anchor E%d: %v", old.E, anchor.E, err)
			}
		})
	}
}

// Read the committed boundary after the process exits and before startup
// recovery. Compare with the producer's Gloas batch on the same route.
func checkRotatedBatch(t *testing.T, work, dir string, img *genesis.Image, parent protocol.Head) {
	t.Helper()
	inputs, err := jsonfile.Read[struct {
		Target            da.SettlementTarget
		Prepared          []da.Prepared
		PublishedOpenings []genesis.PublishedOpening
	}](filepath.Join(work, "next.inputs.json"))
	if err != nil || len(inputs.Prepared) != 1 || len(inputs.PublishedOpenings) != 1 || inputs.Prepared[0].Parent != parent {
		t.Fatal("expected the producer's batch at the historical checkpoint", err)
	}
	want := inputs.Prepared[0]
	blobs, err := os.ReadFile(filepath.Join(work, "next.blobs"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	err = WithOfflineRecords(dir, img, func(records OfflineRecords) error {
		base, err := records.InstalledHeadAt(parent.H)
		if err != nil {
			return err
		}
		if base != parent {
			return errors.New("offline checkpoint differs from the pre-rotation head")
		}
		load := func(_ context.Context, h uint64) ([]byte, error) { return records.InstalledRecord(h) }
		policy := da.CollectionPolicy{Opening: records.PublishedOpening, Anchor: records.PublicationAnchor, Through: want.Manifest.EndHeight, MaxWait: time.Minute, Compress: true, ReadInstalled: load}
		got, err := a.Collect(t.Context(), base, inputs.Target, img.Schedule, policy, load)
		if err != nil {
			return err
		}
		if got.Parent != want.Parent || got.Manifest != want.Manifest || got.ID != want.ID || !slices.Equal(got.BlobVersionedHashes, want.BlobVersionedHashes) {
			return fmt.Errorf("rotated batch %s differs from producer batch %s", got.ID, want.ID)
		}
		opening, err := a.PreparedOpening(got.ID)
		if err != nil || !reflect.DeepEqual(opening, inputs.PublishedOpenings[0]) {
			return errors.Join(err, errors.New("rotated Published opening differs from producer"))
		}
		for i := range got.BlobVersionedHashes {
			blob, err := a.Blob(got.ID, uint32(i))
			if err != nil {
				return err
			}
			if !bytes.HasPrefix(blobs, blob[:]) {
				return fmt.Errorf("rotated Blob %d differs from live collection", i)
			}
			blobs = blobs[len(blob):]
		}
		if len(blobs) != 0 {
			return errors.New("trailing live Blob bytes")
		}
		reused, err := a.Collect(t.Context(), base, inputs.Target, img.Schedule, policy, load)
		if err != nil {
			return err
		}
		if reused.ID != got.ID || !reused.PreparedAt.Equal(got.PreparedAt) {
			return errors.New("second collection replaced the frozen batch")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
