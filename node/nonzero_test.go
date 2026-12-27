package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

func TestNonzeroExecutionGenesis(t *testing.T) {
	t.Parallel()

	const g = 41
	manifest, err := jsonfile.Read[genesis.Manifest]("../spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	manifest.ExecutionGenesisHeight = g
	input, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, input, 0600); err != nil {
		t.Fatal(err)
	}
	img := testgenesis.FreshPackage(t, path)
	checkNonzeroLifecycle(t, img, "")
	checkNormalEnvironment(t, newRequestNodes(t, img))
}

func TestLegacyMigrationLifecycle(t *testing.T) {
	t.Parallel()

	img, network := testgenesis.Migrated(t)
	checkNonzeroLifecycle(t, img, network)
}

func checkNonzeroLifecycle(t *testing.T, img *genesis.Image, network string) {
	g := img.Execution.Number
	dir := t.TempDir()
	n := installed(t, dir, img)
	defer func() {
		if n != nil {
			if err := n.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	replica := installed(t, t.TempDir(), img)
	defer func() {
		if err := replica.Close(); err != nil {
			t.Error(err)
		}
	}()
	v, s := validatorSigner(t, t.TempDir(), 1), sequencerSigner(t, t.TempDir(), 2)
	t.Cleanup(func() {
		if err := errors.Join(v.Close(), s.Close()); err != nil {
			t.Error(err)
		}
	})
	clock := testClock(n.Head().Time)
	origin := n.CurrentHeader()
	if n.Head().H != 0 || n.Head().E != g || origin.Hash() != img.Commitments.ExecutionBlockHash || origin.MixDigest != (common.Hash{}) || n.GetHeaderByNumber(0) != nil || n.GetHeaderByNumber(g-1) != nil {
		t.Fatal("nonzero origin boundary")
	}
	n.StartLogIndex()
	for _, kind := range []protocol.CommitResult{protocol.Normal, protocol.NoReveal} {
		o := consensus.Offer{Index: 0, Signer: s, Input: workload(t, n)}
		if network != "" {
			o.Input.BidGwei = 0
		}
		if kind == protocol.NoReveal {
			o.Deliver = func(ctx context.Context, sel protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
				return consensus.Delivery{WindowClosed: true}, clock.WaitUntil(ctx, sel.Selection.RevealDeadline)
			}
		}
		raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{o}})
		if err != nil {
			t.Fatal(err)
		}
		if err = n.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		raw, wit, err := n.Export(n.Head().H)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = replica.VerifyWitness(t.Context(), raw, wit); err != nil {
			t.Fatal(err)
		}
		if err = replica.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil || r.Header.Kind != uint8(kind) || n.Head() != replica.Head() || n.Head().E != g+1 {
			t.Fatalf("replay %v: %v", kind, err)
		}
	}
	requireLogIndex(t, n, g+1)
	head := n.Head()
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	if network != "" {
		if err := os.RemoveAll(filepath.Join(network, "target-state")); err != nil {
			t.Fatal(err)
		}
		var err error
		img, err = genesis.BuildInstalled(network, "../contracts/out")
		if err != nil {
			t.Fatal(err)
		}
	}
	var err error
	n, err = OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	header := n.CurrentHeader()
	hashAt := core.GetHashFn(header, n)
	if n.Head() != head || header.MixDigest != (common.Hash{}) || header.ParentHash != origin.Hash() || hashAt(g) != origin.Hash() || hashAt(g-1) != (common.Hash{}) || n.GetHeaderByHash(origin.Hash()).Number.Uint64() != g {
		t.Fatal("restarted history boundary")
	}
	db, err := n.ExecutionChain().StateAt(header.Root, header.Number, header.Time)
	if err != nil {
		t.Fatal(err)
	}
	if network != "" {
		recipient := common.HexToAddress("0xe1AB8145F7E55DC933d51a18c793F901A3A0b276")
		withdrawals := n.ExecutionChain().GetBlock(header.Hash(), g+1).Withdrawals()
		r, ok := n.native.Request(1)
		if len(withdrawals) != 1 || withdrawals[0].Index != 0 || withdrawals[0].Validator != 0 || n.native.Ledger.Meta.NextIndex != 1 || n.native.Ledger.Meta.Head != 1 || withdrawals[0].Address != recipient || withdrawals[0].Amount != 9 || !ok || r.Status != state.Paid || n.native.Custody.UnpaidPrincipalGwei != 4 {
			t.Fatal("frozen historical principal payment differs")
		}
		payer := common.HexToAddress("0x6813Eb9362372EEF6200f3b1dbC3f819671cBA69")
		if db.GetNonce(payer) != 4 {
			t.Fatal("reopened current payer state differs")
		}
		file := filepath.Join(network, "state-delta.json")
		if err := os.WriteFile(file, []byte("[]"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := genesis.BuildInstalled(network, "../contracts/out"); err == nil {
			t.Fatal("accepted corrupt migration receipt on restart")
		}
	}
	if db.GetState(params.HistoryStorageAddress, common.BigToHash(origin.Number)) != origin.Hash() || db.Error() != nil {
		t.Fatal("EIP-2935 origin is unavailable")
	}
}

func TestLegacyValidatorRecovery(t *testing.T) {
	t.Parallel()
	img, network := testgenesis.MigrationFrom(t, "..", "all-exiting")
	f := newRequestNodes(t, img)
	if f.n.head.E != 41 || f.n.head.H != 0 || len(f.n.native.Registered) != 0 || !f.n.native.HasSequencerIndex || f.n.native.LastSequencerIndex != 1 || f.n.native.Custody.UnpaidPrincipalGwei != 26 ||
		f.n.native.Members[0].PendingGwei != 22 || f.n.native.Members[1].PendingGwei != 4 {
		t.Fatal("migration lost historical registry or principal")
	}
	last := requestAt(t, f.replica.native, 6)
	firstPayment := f.selfBuild()
	if f.n.head.E != 42 || f.n.native.Custody.UnpaidPrincipalGwei != 16 || f.n.native.Members[0].PendingGwei != 12 {
		t.Fatal("first Validator payment")
	}
	restored, snapshot := restoreSnapshotAtHead(t, f.replica, firstPayment.Header)
	owner, ok, err := restored.native.MemberAt(0)
	if err != nil || !ok || owner.PendingGwei != 12 {
		t.Fatal("snapshot lost the first member's remaining 12 Gwei", owner.PendingGwei, err)
	}
	if len(snapshot.Members) != 2 || len(restored.native.Registered) != 0 || restored.native.Custody.UnpaidPrincipalGwei != 16 ||
		requestAt(t, restored.native, 1).Status != state.Paid ||
		requestAt(t, restored.native, 4).Status != state.Paid || requestAt(t, restored.native, 6) != last {
		t.Fatal("snapshot lost retired members or outstanding principal")
	}
	f.clock = testClock(last.MatureAt)
	// H2 matures the remaining four requests. H3 pays all 16 Gwei.
	for i, unpaid := range []uint64{16, 0, 0} {
		f.selfBuild()
		if err := restored.Import(t.Context(), f.steps[i+1].Record); err != nil {
			t.Fatal(err)
		}
		if restored.Head() != f.n.Head() {
			t.Fatalf("H%d diverged after snapshot", i+2)
		}
		if got := restored.native.Custody.UnpaidPrincipalGwei; got != unpaid {
			t.Fatalf("H%d restored unpaid principal = %d Gwei, want %d", i+2, got, unpaid)
		}
	}
	// Payment order is FIFO for already due items, then maturity and
	// sequence for requests moved from the heap on the previous block.
	treasury := common.HexToAddress("0xe1ab8145f7e55dc933d51a18c793f901a3a0b276")
	fees := common.HexToAddress("0xf1f6619b38a98d6de0800f1defc0a6399eb6d30c")
	want := [][]struct {
		seq, entity, amount uint64
		recipient           common.Address
	}{
		{{1, 0, 9, treasury}, {4, 0, 1, treasury}},
		nil,
		{{3, 0, 6, treasury}, {5, 0, 2, treasury}, {2, 0, 4, treasury}, {6, 1, 4, fees}},
		nil,
	}
	var index uint64
	for i, step := range f.steps {
		if len(step.Withdrawals) != len(want[i]) {
			t.Fatalf("H%d payments: got %d, want %d", i+1, len(step.Withdrawals), len(want[i]))
		}
		for j, item := range want[i] {
			payment := step.Withdrawals[j]
			if payment.Index != index || payment.Validator != item.entity || payment.Amount != item.amount || payment.Address != item.recipient ||
				requestAt(t, restored.native, item.seq).QueuePosition != index {
				t.Fatalf("H%d request %d: incorrect payment %+v", i+1, item.seq, payment)
			}
			index++
		}
	}
	dir := t.TempDir()
	n := installed(t, dir, img)
	for _, step := range f.steps {
		if err := n.Import(t.Context(), step.Record); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := genesis.BuildInstalled(network, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(dir, restarted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	if n.head != f.n.head || n.native.Custody.UnpaidPrincipalGwei != 0 || n.native.Ledger.Meta.NextIndex != 6 || n.native.LastSequencerIndex != 1 {
		t.Fatal("reopened migration diverged")
	}
	for seq := uint64(1); seq <= 6; seq++ {
		if requestAt(t, n.native, seq).Status != state.Paid {
			t.Fatal("lost payment", seq)
		}
	}

	// The first live registration after the restart and the Validator
	// appointment activate together. Both retired keys remain occupied.
	f.n = n
	next := signerWithSource(t, t.TempDir(), 9, true, img.Schedule)
	first := signerWithSource(t, t.TempDir(), 10, false, img.Schedule)
	defer func() {
		if err := next.Close(); err != nil {
			t.Error(err)
		}
		if err := first.Close(); err != nil {
			t.Error(err)
		}
	}()
	beneficiary := fixtureAddress(next)
	txs := f.creationTransactions(1, f.n.native.MinBond)
	nextKey := fixtureFor(next).key
	f.selfBuild(append(txs, f.tx(4, n.frozen.Hub, 0, "appointValidator", beneficiary, f.revealPayment(4, f.keyID(testkeys.PublicKey(nextKey)))))...)
	for _, proof := range []revealFixture{f.reveal(7, fixtureFor(first).key), f.reveal(8, nextKey)} {
		if ok, err := f.admitKeyReveal(proof); err != nil || !ok {
			t.Fatal("joint activation", err)
		}
	}
	outgoing := f.selfBuild()
	created := requestAt(t, n.native, 7)
	if created.Status != state.Accepted || created.Entity != 2 || n.native.LastSequencerIndex != 2 || len(n.native.Registered) != 1 || n.native.Registered[0] != 2 || requestAt(t, n.native, 8).Status != state.Accepted || outgoing.BuildContext().ValidatorKeyID != f.val.Key().ID(protocol.NetworkInstanceID(img.NetworkInstanceID())) {
		t.Fatal("incorrect re-registration or Validator handover")
	}
	client := f.rpcClient()
	for index := range uint64(3) {
		member, ok, err := n.native.MemberAt(index)
		if err != nil || !ok {
			t.Fatal("lost permanent member", index, err)
		}
		var usage metisrpc.KeyUsage
		if err := client.CallContext(t.Context(), &usage, "metis_getKeyUsage", common.Hash(member.Key.KeyID), "0x6"); err != nil || !usage.InUse || usage.SequencerIndex == nil || uint64(*usage.SequencerIndex) != index {
			t.Fatal("wrong permanent binding", index, usage, err)
		}
	}
	f.val = next
	f.block(consensus.Offer{Index: 2, Signer: first})
	auction, err := protocol.DecodeRecord(f.steps[6].Record)
	if err != nil || auction.Validator != nil || auction.Open.ValidatorKeyID != next.Key().ID(protocol.NetworkInstanceID(img.NetworkInstanceID())) || auction.Winner.Bid.SequencerIndex != 2 || auction.Winner.Bid.Amount != 0 || f.n.head.E != 48 {
		t.Fatal("first auction after joint activation", err)
	}
}

// Exercise the same H1 payments through the signed WAL and a two-height
// evidence range. Only the producing Validator has a signing duty.
func TestInterruptedPrincipalPayments(t *testing.T) {
	const crashExit = 73
	if dir := os.Getenv("METIS_PAYMENT_CRASH_DIR"); dir != "" {
		img, err := genesis.BuildInstalled(os.Getenv("METIS_PAYMENT_NETWORK"), "../contracts/out")
		if err != nil {
			t.Fatal(err)
		}
		n, err := OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		stage := os.Getenv("METIS_PAYMENT_STAGE")
		if path := os.Getenv("METIS_PAYMENT_RANGE"); path != "" {
			source, err := OpenNode(path, img)
			if err != nil {
				t.Fatal(err)
			}
			verifier, proof, load := installedTestRange(t, source, 1, 2)
			parent := n.Head()
			var heights, notifications int
			n.OnExecutionHead = func(uint64, uint64) { notifications++ }
			n.afterSync = func(point string) {
				if n.History().Head() != parent || notifications != 0 {
					t.Fatal("exposed a partial range")
				}
				if point == "signature-height" {
					heights++
					point += "-" + strconv.Itoa(heights)
				}
				if stage == point || stage == "range-trie" && point == "trie" {
					os.Exit(crashExit)
				}
			}
			t.Fatal("missed range interruption", n.InstallSignatureRange(t.Context(), verifier, &proof, load))
		}
		validator := signerWithSource(t, filepath.Join(dir, "validator"), 1, true, img.Schedule)
		signatures := 0
		validator.OnSigningStage = func(p protocol.SigningPurpose, event string) {
			if p == protocol.ResultSigning && event == "signed" {
				signatures++
			}
		}
		tx, err := os.ReadFile(filepath.Join(dir, "payment.tx"))
		if err != nil {
			t.Fatal(err)
		}
		clock := testClock(n.Head().Time)
		raw, err := n.ProduceBlock(t.Context(), &clock, validator, Production{Pool: fixedSelection{transactions: [][]byte{tx}}})
		if err != nil || signatures != 1 {
			t.Fatal("result signatures", signatures, err)
		}
		recovered, err := n.ResumeSignedResult(t.Context(), validator)
		if err != nil || signatures != 1 || !bytes.Equal(raw, recovered) {
			t.Fatal("signed result changed on retry", signatures, err)
		}
		n.afterSync = func(point string) {
			if point == stage {
				os.Exit(crashExit)
			}
		}
		t.Fatal("missed payment interruption", n.Import(t.Context(), raw))
	}
	img, network := testgenesis.MigrationFrom(t, "..", "all-exiting")
	f := newRequestNodes(t, img)
	tx := f.signedTx(3, common.HexToAddress("0xcafe"), 1, nil)
	f.selfBuild(tx)
	first := f.n.Head()
	block := rawdb.ReadBlock(f.n.el, first.ExecutionHash, first.E)
	receipts := rawdb.ReadReceiptsRLP(f.n.el, first.ExecutionHash, first.E)
	if len(block.Transactions()) != 1 || len(receipts) == 0 || len(block.Withdrawals()) != 2 {
		t.Fatalf("H1 transactions=%d receipt bytes=%d payments=%d", len(block.Transactions()), len(receipts), len(block.Withdrawals()))
	}
	if p := block.Withdrawals(); p[0].Amount != 9 || p[1].Amount != 1 {
		t.Fatal("incorrect principal amounts", p)
	}
	f.selfBuild()
	if f.n.Records().GenesisHead().E != 41 || first.H != 1 || first.E != 42 || f.n.Head().H != 2 || f.n.Head().E != 43 {
		t.Fatal("expected migration at E41 and two NORMAL successors")
	}
	verifier, proof, load := installedTestRange(t, f.n, 1, 2)
	t.Run("independent previews", func(t *testing.T) {
		n := installed(t, t.TempDir(), img)
		defer func() { _ = n.Close() }()
		parent := n.Head()
		cursor := n.native.Ledger.Meta.NextIndex
		n.OnExecutionHead = func(uint64, uint64) { t.Error("preview published execution") }
		bad, good := n.fork(), n.fork()
		input, err := load(1)
		if err != nil {
			t.Fatal(err)
		}
		broken := input
		broken.Witness = nil
		var box protocol.OutboxCheckpoint
		if _, err := bad.preflightReplay(t.Context(), &broken, &box, n.HaltL1Source); err == nil {
			t.Fatal("accepted missing witness")
		}
		step, err := good.preflightReplay(t.Context(), &input, &box, n.HaltL1Source)
		if err != nil || step.Head != first || good.Head() != first {
			t.Fatal("sibling preview did not recover the exact successor", err)
		}
		if bad.Head() != parent || n.Head() != parent || n.History().Head() != parent || n.native.Ledger.Meta.NextIndex != cursor {
			t.Fatal("preview changed its sibling or the installed payment cursor")
		}
		if _, err := n.Records().InstalledHeadAt(1); err == nil {
			t.Fatal("preview left a canonical height")
		}
	})
	check := func(t *testing.T, n *Node, want protocol.Head) {
		t.Helper()
		if n.Head() != want || n.History().Head() != want || n.native.Ledger.Meta.NextIndex != 2 || n.native.Custody.UnpaidPrincipalGwei != 16 {
			t.Fatalf("recovered H%d with different head or payment cursor", want.H)
		}
		for _, h := range []protocol.Head{first, want} {
			got, err := n.Records().InstalledHeadAt(h.H)
			if err != nil || got != h || !bytes.Equal(rawdb.ReadReceiptsRLP(n.el, h.ExecutionHash, h.E), rawdb.ReadReceiptsRLP(f.n.el, h.ExecutionHash, h.E)) {
				t.Fatalf("head or receipt changed at H%d: %v", h.H, err)
			}
			if h == want {
				break
			}
		}
		payments := rawdb.ReadBlock(n.el, first.ExecutionHash, first.E).Withdrawals()
		if len(payments) != 2 {
			t.Fatal("missing or repeated payment", payments)
		}
		for i, seq := range []uint64{1, 4} {
			r := requestAt(t, n.native, seq)
			if r.Status != state.Paid || r.QueuePosition != uint64(i) || payments[i].Index != uint64(i) || *payments[i] != *block.Withdrawals()[i] {
				t.Fatalf("request %d and withdrawal %d diverged", seq, i)
			}
		}
	}
	crash := func(t *testing.T, stage string, isRange bool) string {
		t.Helper()
		dir := t.TempDir()
		if err := img.Install(dir); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInterruptedPrincipalPayments$")
		cmd.Env = append(os.Environ(), "METIS_PAYMENT_CRASH_DIR="+dir, "METIS_PAYMENT_NETWORK="+network, "METIS_PAYMENT_STAGE="+stage)
		if isRange {
			path := t.TempDir()
			source := installed(t, path, img)
			for _, step := range f.steps {
				if err := source.Import(t.Context(), step.Record); err != nil {
					t.Fatal(err)
				}
			}
			if err := source.Close(); err != nil {
				t.Fatal(err)
			}
			cmd.Env = append(cmd.Env, "METIS_PAYMENT_RANGE="+path)
		} else if err := os.WriteFile(filepath.Join(dir, "payment.tx"), tx, 0600); err != nil {
			t.Fatal(err)
		}
		t.Parallel()
		if out, err := cmd.CombinedOutput(); err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != crashExit {
			t.Fatalf("payment crash %v: %s", err, out)
		}
		return dir
	}
	for _, stage := range []string{"prepare", "trie", "execution", "consensus", "published"} {
		t.Run(stage, func(t *testing.T) {
			dir := crash(t, stage, false)
			if stage == "trie" {
				checkUnmatchedPaymentRoot(t, dir, img)
			}
			n, err := OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = n.Close() }()
			check(t, n, first)
			if raw, err := n.Records().InstalledRecord(1); err != nil || !bytes.Equal(raw, f.steps[0].Record) {
				t.Fatal("different signed input", err)
			}
			validator := signerWithSource(t, filepath.Join(dir, "validator"), 1, true, img.Schedule)
			defer func() { _ = validator.Close() }()
			validator.OnSigningStage = func(p protocol.SigningPurpose, event string) {
				if event == "signed" {
					t.Fatalf("re-signed %s", p)
				}
			}
			if raw, err := n.ResumeSignedResult(t.Context(), validator); err != nil || raw != nil {
				t.Fatal("unexpected pending signature after recovery", err)
			}
			if err := n.Import(t.Context(), f.steps[0].Record); err != nil {
				t.Fatal(err)
			}
			check(t, n, first)
			if err := n.Import(t.Context(), f.steps[1].Record); err != nil {
				t.Fatal(err)
			}
			check(t, n, f.n.Head())
		})
	}
	for _, stage := range []string{"signature-intent", "range-trie", "signature-height-1", "signature-height-2"} {
		t.Run(stage, func(t *testing.T) {
			dir := crash(t, stage, true)
			n, err := OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = n.Close() }()
			check(t, n, f.n.Head())
			if err := n.InstallSignatureRange(t.Context(), verifier, &proof, nil); err != nil {
				t.Fatal(err)
			}
			check(t, n, f.n.Head())
		})
	}
}

// Only the pending record's verified successor may already be durable.
func checkUnmatchedPaymentRoot(t *testing.T, dir string, img *genesis.Image) {
	t.Helper()
	other := t.TempDir()
	if err := os.CopyFS(other, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	cl, err := pebble.New(filepath.Join(other, "genesis", "cl"), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(cl.Put([]byte(storage.PendingExecutionRootKey), common.Hash{}.Bytes()), cl.Close()); err != nil {
		t.Fatal(err)
	}
	if n, err := OpenNode(other, img); err == nil {
		_ = n.Close()
		t.Fatal("accepted an unmatched durable payment state")
	} else if !strings.Contains(err.Error(), "path state ahead of recoverable common head") {
		t.Fatalf("unexpected recovery error: %v", err)
	}
}
