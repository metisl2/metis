package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/state"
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
	img, network := testgenesis.MigrationFrom(t, "../spec/testvectors/migration/all-exiting")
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
	for i := 1; i < 4; i++ {
		f.selfBuild()
		if err := restored.Import(t.Context(), f.steps[i].Record); err != nil {
			t.Fatal(err)
		}
		if restored.Head() != f.n.Head() {
			t.Fatalf("H%d diverged after snapshot", i+1)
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
