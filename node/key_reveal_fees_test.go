package node

import (
	"bytes"
	"crypto/mldsa"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

func TestKeyRevealFeeLifecycle(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	client := f.rpcClient()
	charge := f.keyRevealCharge()
	admin, err := crypto.ToECDSA(common.Hash{31: 4}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	nextValidator := validatorSigner(t, t.TempDir(), 9)
	t.Cleanup(func() { _ = nextValidator.Close() })
	next := fixtureFor(nextValidator).key
	owner := crypto.PubkeyToAddress(admin.PublicKey)
	coinbase := common.Address(f.n.native.Members[1].Beneficiary)
	tip, added, rotationTip := big.NewInt(17), big.NewInt(31), big.NewInt(19)
	rotationCharge := new(big.Int).Add(charge, rotationTip)
	id := f.keyID(testkeys.PublicKey(next))
	f.normal(f.tx(3, owner, 40_000_000, ""),
		f.txWei(4, hub, new(big.Int).Add(charge, tip), "appointValidator", owner, id, owner, tip),
		f.txWei(3, hub, rotationCharge, "setSequencerKey", uint64(0), id, owner, rotationTip))
	for _, seq := range []uint64{1, 2} {
		if requestAt(t, f.replica.native, seq).Status != state.PendingKey {
			t.Fatalf("request %d did not enter PendingKey", seq)
		}
	}
	if db := f.el(); !db.GetBalance(coinbase).IsZero() ||
		db.GetBalance(escrow).ToBig().Cmp(new(big.Int).Add(rotationTip, tip)) != 0 {
		t.Fatal("submissions did not leave both tips escrowed")
	}
	for _, seq := range []uint64{1, 2} {
		if ok, err := f.admitKeyReveal(f.reveal(seq, next)); err != nil || !ok {
			t.Fatalf("queue reveal %d: %t, %v", seq, ok, err)
		}
	}
	var selected []uint64
	for _, sidecar := range f.n.preferredKeyReveals(protocol.V1Rules().Enrollment) {
		selected = append(selected, sidecar.Reveal.Sequence)
	}
	if !slices.Equal(selected, []uint64{2, 1}) {
		t.Fatalf("preferred reveal order does not match authenticated tips: %v", selected)
	}
	refs, sidecars := revealInputs(t, f.n.image.NetworkInstanceID(), []revealFixture{f.reveal(1, next)})
	f.block(consensus.Offer{Index: 1, Signer: f.other, KeyRevealWitnesses: sidecars, Input: protocol.Input{
		BidGwei: 1, KeyReveals: refs, Transactions: [][]byte{
			f.txWei(4, escrow, added, "increaseKeyRevealTip", uint64(1)),
			f.tx(3, hub, 0, "request", protocol.Exit, uint64(0), common.Address{}, uint64(0)),
		},
	}})
	for i, want := range []uint8{state.Accepted, state.Cancelled, state.Accepted} {
		if got := requestAt(t, f.replica.native, uint64(i+1)).Status; got != want {
			t.Fatalf("request %d status %d, want %d", i+1, got, want)
		}
	}
	db := f.el()
	record, err := execution.ReadKeyRevealFee(db, escrow, 1)
	paidTip := new(big.Int).Add(tip, added)
	if err != nil || record.Status != execution.KeyRevealFeeSettled || record.TipWei.ToBig().Cmp(paidTip) != 0 ||
		db.GetBalance(escrow).ToBig().Cmp(rotationTip) != 0 {
		t.Fatalf("settlement or retained refund mismatch: %+v, %v", record, err)
	}
	view := f.replica.InstalledView()
	flows, err := view.VaultFlows(f.replica.CurrentHeader())
	if err != nil || flows.OperationsVault.KeyRevealFees.Sign() != 0 || flows.OperationsVault.DAFeeWei.Sign() == 0 {
		t.Fatalf("vault gross fees: %+v, %v", flows, err)
	}
	receipts, _, err := view.ExecutionChain().BlockReceipts(f.replica.CurrentHeader())
	if err != nil {
		t.Fatal(err)
	}
	wantCoinbase := new(big.Int).Add(paidTip, big.NewInt(1_000_000_000))
	for _, receipt := range receipts {
		if receipt.Status != types.ReceiptStatusSuccessful {
			t.Fatal("valid ordinary transaction failed")
		}
		wantCoinbase.Add(wantCoinbase, new(big.Int).SetUint64(receipt.GasUsed)) // Ordinary tip is 1 Wei per gas.
	}
	if !db.GetBalance(coinbase).Eq(uint256.MustFromBig(wantCoinbase)) {
		t.Fatal("wrong reveal Coinbase gross tip")
	}
	var query metisrpc.Request
	if err := client.CallContext(t.Context(), &query, "metis_getRequest", "0x2"); err != nil ||
		query.Head != f.replica.Head() || query.KeyRevealFee == nil ||
		uint64(query.KeyRevealFee.Status) != uint64(execution.KeyRevealFeeRefundable) || query.KeyRevealFee.Refund != owner {
		t.Fatalf("pinned cancellation and fee query: %+v, %v", query, err)
	}
	if selected := f.n.preferredKeyReveals(protocol.V1Rules().Enrollment); len(selected) != 0 {
		t.Fatal("the pool retained terminal KeyReveal sidecars")
	}
	f.val = nextValidator
	want := new(uint256.Int).Add(db.GetBalance(owner), uint256.MustFromBig(rotationTip))
	want.AddUint64(want, 1_000_000_000) // The new Validator beneficiary also receives the H3 bid.
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Input{BidGwei: 1, Transactions: [][]byte{
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(2)),
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(2)),
	}}})
	db = f.el()
	record, err = execution.ReadKeyRevealFee(db, escrow, 2)
	if err != nil || record.Status != execution.KeyRevealFeeRefunded ||
		!db.GetBalance(owner).Eq(want) || !db.GetBalance(escrow).IsZero() {
		t.Fatalf("fixed-address pull refund mismatch: %+v, %v", record, err)
	}
	f.recordKeyRevealAuthRoots()
}

func TestKeyRevealDAFeeBeforeAdmission(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	charge, tip := f.keyRevealCharge(), big.NewInt(19)
	payment := new(big.Int).Add(charge, tip)
	admin, _ := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	txs := [][]byte{f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, "")}
	for range protocol.MaxRequestPrefix {
		txs = append(txs, f.tx(4, hub, 0, "setParameters", uint64(2), [5]uint64{1000, 200, 100, 10000, 2000}))
	}
	keyID := f.keyID(f.other.PublicKey())
	refund := fixtureAddress(f.other)
	txs = append(txs,
		f.txWei(3, hub, new(big.Int).Add(payment, big.NewInt(1)), "setSequencerKey", uint64(0), keyID, refund, tip),
		f.txWei(3, hub, payment, "setSequencerKey", uint64(0), keyID, refund, tip))
	f.normal(txs...)
	if f.replica.native.ConsumedSequence != protocol.MaxRequestPrefix {
		t.Fatal("the submission block did not exhaust its Hub prefix")
	}
	sequence := uint64(protocol.MaxRequestPrefix + 1)
	fee, err := execution.ReadKeyRevealFee(f.el(), escrow, sequence)
	if err != nil || fee.Status != execution.KeyRevealFeePendingAdmission ||
		f.el().GetBalance(escrow).ToBig().Cmp(tip) != 0 {
		t.Fatalf("queued request must escrow only the Tip: %+v, %v", fee, err)
	}
	view := f.replica.InstalledView()
	header := f.replica.CurrentHeader()
	receipts, _, err := view.ExecutionChain().BlockReceipts(header)
	if err != nil || len(receipts) != len(txs) ||
		receipts[len(txs)-2].Status != types.ReceiptStatusFailed || len(receipts[len(txs)-2].Logs) != 0 ||
		receipts[len(txs)-1].Status != types.ReceiptStatusSuccessful {
		t.Fatalf("unexpected receipts for the overpayment and exact payment: %v", err)
	}
	indexed, err := view.VaultFlows(header)
	if err != nil || indexed.OperationsVault.KeyRevealFees.Cmp(charge) != 0 || indexed.OperationsVault.DAFeeWei.Sign() <= 0 ||
		indexed.OperationsVault.ExternalIn.Sign() != 0 ||
		new(big.Int).Sub(&indexed.OperationsVault.Closing, &indexed.OperationsVault.Opening).Cmp(new(big.Int).Add(charge, &indexed.OperationsVault.DAFeeWei)) != 0 {
		t.Fatalf("submission must credit the fixed charge and ordinary transaction DA fees: %+v, %v", indexed, err)
	}
	if err := f.replica.cl.Delete(storage.VaultFlowKey(header.Hash())); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := view.VaultFlows(header)
	if err != nil {
		t.Fatal(err)
	}
	archived, err := rlp.EncodeToBytes(indexed)
	if err != nil {
		t.Fatal(err)
	}
	reconstructed, err := rlp.EncodeToBytes(rebuilt)
	if err != nil || !bytes.Equal(reconstructed, archived) {
		t.Fatalf("rebuilt submission flows differ from the index: %+v, %v", rebuilt, err)
	}
	f.normal()
	if requestAt(t, f.replica.native, sequence).Status != state.Rejected {
		t.Fatal("the occupied Sequencer key should be rejected by consensus")
	}
	fee, err = execution.ReadKeyRevealFee(f.el(), escrow, sequence)
	if err != nil || fee.Status != execution.KeyRevealFeeRefundable || fee.RefundableWei.ToBig().Cmp(tip) != 0 {
		t.Fatalf("rejection must refund only the Tip: %+v, %v", fee, err)
	}
	flows, err := f.replica.InstalledView().VaultFlows(f.replica.CurrentHeader())
	if err != nil || flows.OperationsVault.KeyRevealFees.Sign() != 0 {
		t.Fatalf("request consumption must leave fixed DA Fee inflow at zero: %+v, %v", flows, err)
	}
	f.recordKeyRevealAuthRoots()
}

func (f *requestHistory) recordKeyRevealAuthRoots() {
	f.t.Helper()
	for i := range f.steps {
		step := &f.steps[i]
		record, err := protocol.DecodeRecord(step.Record)
		if err != nil {
			f.t.Fatal(err)
		}
		inputs, err := record.ReplayInputs()
		if err != nil {
			f.t.Fatal(err)
		}
		step.AuthStatementRoots, err = inputs.AuthRoots()
		if err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestMaximumKeyRevealFeeWork(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	const revealCount = protocol.MaxKeyRevealsPerCandidate
	f.normal(f.creationTransactions(revealCount, f.n.native.MinBond)...)
	f.withReveals(f.creationReveals(1, revealCount), f.validatorFeeRefundTransactions()...)
	f.checkKeyRevealFeeCalls(1, revealCount, protocol.MaxRequestPrefix, state.KeyRevealFeeSettle, state.KeyRevealFeeReject)
	f.recordKeyRevealAuthRoots()
}

func TestAllKeyRevealFeeRefunds(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	admin, err := crypto.ToECDSA(common.Hash{31: 4}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	charge := f.keyRevealCharge()
	f.normal(append([][]byte{f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, "")},
		f.validatorFeeRefundTransactions()...)...)
	f.checkKeyRevealFeeCalls(1, 0, protocol.MaxRequestPrefix, 0, state.KeyRevealFeeReject)
	escrow := f.n.frozen.Escrow
	db := f.el()
	wantTip := big.NewInt(protocol.MaxRequestPrefix)
	if db.GetBalance(escrow).ToBig().Cmp(wantTip) != 0 {
		t.Fatal("beneficiary-only updates must retain only Tips in escrow")
	}
	for sequence := uint64(1); sequence <= protocol.MaxRequestPrefix; sequence++ {
		fee, err := execution.ReadKeyRevealFee(db, escrow, sequence)
		if err != nil || fee.Status != execution.KeyRevealFeeRefundable || fee.RefundableWei.CmpUint64(1) != 0 ||
			requestAt(t, f.replica.native, sequence).Status != state.Accepted {
			t.Fatalf("beneficiary-only update %d must refund its 1 Wei Tip: %+v, %v", sequence, fee, err)
		}
	}
	flows, err := f.replica.InstalledView().VaultFlows(f.replica.CurrentHeader())
	wantCharge := new(big.Int).Mul(charge, big.NewInt(protocol.MaxRequestPrefix))
	if err != nil || flows.OperationsVault.KeyRevealFees.Cmp(wantCharge) != 0 {
		t.Fatalf("beneficiary-only updates must pay the fixed DA Fee: %+v, %v", flows, err)
	}
	f.recordKeyRevealAuthRoots()
}

func (f *requestHistory) validatorFeeRefundTransactions() [][]byte {
	transactions := make([][]byte, protocol.MaxRequestPrefix)
	for i := range transactions {
		transactions[i] = f.txWei(4, f.n.frozen.Hub, new(big.Int).Add(f.keyRevealCharge(), big.NewInt(1)),
			"appointValidator", fixtureAddress(f.other), f.n.native.ValidatorKey.KeyID, fixtureAddress(f.other), big.NewInt(1))
	}
	return transactions
}

func (f *requestHistory) checkKeyRevealFeeCalls(firstSequence uint64, parentCount, prefixCount int, parentAction, prefixAction state.KeyRevealFeeAction) {
	f.t.Helper()
	head := f.replica.Head()
	calls, err := f.replica.InstalledView().SystemCalls(f.t.Context(), head.H)
	if err != nil {
		f.t.Fatal(err)
	}
	selector := [...]byte{0x4c, 0x4e, 0x95, 0xba} // spec/state/key-reveal.json
	var count int
	var gas uint64
	var stateGas int64
	for _, call := range calls.Calls {
		if call.To != f.n.frozen.Escrow || !bytes.HasPrefix(call.Input, selector[:]) {
			continue
		}
		sequence := firstSequence + uint64(count)
		action := parentAction
		if count >= parentCount {
			action = prefixAction
		}
		if len(call.Input) != 68 || binary.BigEndian.Uint64(call.Input[28:36]) != sequence ||
			call.Input[67] != byte(action) || len(call.Output) != 32 {
			f.t.Fatalf("noncanonical fee action %d: %+v", sequence, call)
		}
		count++
		gas += call.ExecutionGas
		stateGas += call.StateGas
	}
	if count != parentCount+prefixCount {
		f.t.Fatalf("resolved %d fees, want %d", count, parentCount+prefixCount)
	}
	f.t.Logf("H=%d: %d ordered fee calls used %d execution gas and %d state gas", head.H, count, gas, stateGas)
}

func TestKeyRevealPricingAfterConsensusOnly(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub := f.n.frozen.Hub
	priceBefore := f.keyRevealCharge()
	admin, err := crypto.ToECDSA(common.Hash{31: 4}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	const nextPrice = 41
	f.normal(f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, ""),
		f.tx(4, hub, 0, "setParameters", uint64(1), [5]uint64{1, 1, 1, nextPrice, nextPrice}))
	before := f.replica.Head()
	f.outcome(protocol.NoReveal, 1, f.other)
	if after := f.replica.Head(); after.H != before.H+1 || after.ExecutionRoot != before.ExecutionRoot {
		t.Fatal("CL-only result changed the execution state")
	}
	if f.keyRevealCharge().Cmp(priceBefore) != 0 || f.n.daPrice() != nextPrice {
		t.Fatal("ordinary DA governance changed the fixed Hub fee or failed to update ordinary pricing")
	}
	priceAfter := big.NewInt(57)
	operator, err := crypto.ToECDSA(common.Hash{31: 9}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	id := f.keyID(testkeys.PublicKey(operator))
	f.normal(f.tx(4, hub, 0, "setKeyRevealDAFee", priceAfter),
		f.txWei(3, hub, priceBefore, "setSequencerKey", uint64(0), id, common.HexToAddress("0xbeef"), new(big.Int)),
		f.txWei(3, hub, priceAfter, "setSequencerKey", uint64(0), id, common.HexToAddress("0xbeef"), new(big.Int)))
	receipts, _, err := f.replica.InstalledView().ExecutionChain().BlockReceipts(f.replica.CurrentHeader())
	if err != nil || len(receipts) != 3 || receipts[0].Status != types.ReceiptStatusSuccessful || receipts[1].Status != types.ReceiptStatusFailed ||
		receipts[2].Status != types.ReceiptStatusSuccessful || f.keyRevealCharge().Cmp(priceAfter) != 0 ||
		f.n.native.ConsumedSequence != 2 || requestAt(t, f.replica.native, 2).Status != state.PendingKey {
		t.Fatalf("wrong exact payment behavior after repricing: %v", err)
	}
	f.recordKeyRevealAuthRoots()
}

func TestKeyRevealEscrowCoinbase(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	operator, err := crypto.ToECDSA(common.Hash{31: 9}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	escrow := f.n.frozen.Escrow
	charge, tip := f.keyRevealCharge(), big.NewInt(99)
	id := f.keyID(testkeys.PublicKey(operator))
	f.normal(f.txWei(3, f.n.frozen.Hub, new(big.Int).Add(charge, tip), "setSequencerKey", uint64(0), id, fixtureAddress(f.seq), tip))
	if f.replica.CurrentHeader().Coinbase == escrow {
		t.Fatal("H1 Coinbase already matches Escrow")
	}
	f.normal(f.tx(3, f.n.frozen.Hub, 0, "configurePayout", uint64(0), escrow))
	if f.replica.CurrentHeader().Coinbase == escrow || requestAt(t, f.replica.native, 2).Status != state.Accepted {
		t.Fatal("H2 payout change must take effect at H3")
	}
	vault := f.n.frozen.OperationsVault
	before := new(uint256.Int).Set(f.el().GetBalance(vault))
	refs, sidecars := revealInputs(t, f.n.image.NetworkInstanceID(), []revealFixture{f.reveal(1, operator)})
	f.block(consensus.Offer{Index: 0, Signer: f.seq, KeyRevealWitnesses: sidecars, Input: protocol.Input{
		BidGwei: 1, KeyReveals: refs,
	}})
	db := f.el()
	if f.replica.CurrentHeader().Coinbase != escrow || !db.GetBalance(vault).Eq(before) || db.GetBalance(escrow).CmpUint64(1_000_000_099) != 0 {
		t.Fatal("incorrect net balances when the escrow is the reveal Coinbase")
	}
	fee, err := execution.ReadKeyRevealFee(db, escrow, 1)
	if err != nil || fee.Status != execution.KeyRevealFeeSettled || fee.TipWei.ToBig().Cmp(tip) != 0 {
		t.Fatalf("settled self-tip lost its gross fee record: %+v, %v", fee, err)
	}
	getter, err := f.escrow.Pack("escrowLiability")
	if err != nil {
		t.Fatal(err)
	}
	var liability hexutil.Bytes
	if err := f.rpcClient().CallContext(t.Context(), &liability, "eth_call", struct {
		To    common.Address `json:"to"`
		Input hexutil.Bytes  `json:"input"`
	}{escrow, getter}, "latest"); err != nil || len(liability) != common.HashLength || !new(uint256.Int).SetBytes(liability).IsZero() {
		t.Fatalf("the settled self-tip is still counted as a liability: %s, %v", liability, err)
	}
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Input{BidGwei: 1, Transactions: [][]byte{
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(1)),
	}}})
	receipts, _, err := f.replica.InstalledView().ExecutionChain().BlockReceipts(f.replica.CurrentHeader())
	if err != nil || len(receipts) != 1 || receipts[0].Status != types.ReceiptStatusFailed || f.el().GetBalance(escrow).CmpUint64(1_000_000_099) != 0 {
		t.Fatalf("the settled self-tip is incorrectly refundable: %v", err)
	}
	f.recordKeyRevealAuthRoots()
}

func TestKeyRevealPendingCapacity(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	escrow := f.n.frozen.Escrow
	assertFull := func() {
		t.Helper()
		if count, err := f.replica.native.PendingKeyCount(); err != nil || count != 16 {
			t.Fatalf("pending key count = %d, want 16: %v", count, err)
		}
	}
	f.normal(f.creationTransactions(16, f.n.native.MinBond)...)
	assertFull()

	f.normal(f.createSequencer(56, 26, f.n.native.MinBond)...)
	fee, err := execution.ReadKeyRevealFee(f.el(), escrow, 17)
	if requestAt(t, f.replica.native, 17).Status != state.Rejected || err != nil || fee.Status != execution.KeyRevealFeeRefundable {
		t.Fatalf("over-capacity request did not become refundable: %+v, %v", fee, err)
	}
	assertFull()

	f.withReveals(f.creationReveals(1, 1), f.createSequencer(58, 28, f.n.native.MinBond)...)
	if requestAt(t, f.replica.native, 1).Status != state.Accepted || requestAt(t, f.replica.native, 18).Status != state.PendingKey {
		t.Fatal("parent reveal did not free a slot before processing the new Hub prefix")
	}
	assertFull()
	f.recordKeyRevealAuthRoots()
}

func TestKeyRevealSidecarPoolCapacity(t *testing.T) {
	t.Parallel()
	f := newRequestNodes(t, testgenesis.Approved(t))
	f.normal(f.creationTransactions(16, f.n.native.MinBond)...)
	n := f.n
	network := protocol.NetworkInstanceID(n.image.NetworkInstanceID())
	newSidecar := func(sequence uint64, seed byte) protocol.KeyRevealSidecar {
		t.Helper()
		key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), common.Hash{31: seed}.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		pending, err := n.native.PendingKeyRequest(sequence)
		if err != nil {
			t.Fatal(err)
		}
		digest := pending.ProofDigest(n.frozen.Hub)
		proof, err := key.Sign(nil, digest[:], nil)
		if err != nil {
			t.Fatal(err)
		}
		sidecar, err := protocol.NewKeyRevealSidecar(network, sequence, protocol.MLDSA65Algorithm, key.PublicKey().Bytes(), proof)
		if err != nil {
			t.Fatal(err)
		}
		return sidecar
	}
	var kept protocol.KeyRevealSidecar
	for sequence := uint64(1); sequence <= 16; sequence++ {
		for range 4 {
			kept = newSidecar(sequence, byte(9+sequence))
			if added, err := n.AdmitKeyRevealSidecar(kept); err != nil || !added {
				t.Fatalf("cannot fill sidecar slots for sequence %d: added=%t, err=%v", sequence, added, err)
			}
		}
		if added, err := n.AdmitKeyRevealSidecar(newSidecar(sequence, byte(9+sequence))); err == nil || added {
			t.Fatalf("admitted a fifth variant for sequence %d", sequence)
		}
	}
	if got := n.KeyRevealInventory(protocol.KeyRevealCommitment{}, 65); len(got) != 64 {
		t.Fatalf("inventory contains %d sidecars, want 64", len(got))
	}
	if added, err := n.AdmitKeyRevealSidecar(kept); err != nil || added {
		t.Fatalf("duplicate at capacity returned added=%t, err=%v", added, err)
	}
	// A policy-invalid preferred reference can be pruned independently of the
	// other variants for its sequence. Exercise both insertion orders.
	var variants []protocol.KeyRevealCommitment
	for ref := range n.runtime.keyReveals {
		if ref.Sequence == 1 {
			variants = append(variants, ref)
		}
	}
	slices.SortFunc(variants, protocol.CompareKeyRevealCommitments)
	valid := n.runtime.keyReveals
	reverse := slices.Clone(variants)
	slices.Reverse(reverse)
	for _, order := range [][]protocol.KeyRevealCommitment{variants, reverse} {
		n.runtime.keyReveals = make(map[protocol.KeyRevealCommitment]QueuedKeyReveal, len(valid))
		for ref, entry := range valid {
			if ref.Sequence != 1 {
				n.runtime.keyReveals[ref] = entry
			}
		}
		for _, ref := range order {
			n.runtime.keyReveals[ref] = valid[ref]
		}
		preferred := variants[len(variants)-1]
		n.runtime.preferredKeyReveals[1] = preferred
		n.runtime.keyRevealsPrunedAt = 0
		if err := n.pruneKeyReveals(); err != nil || n.runtime.preferredKeyReveals[1] != preferred {
			t.Fatalf("pruned a valid preferred variant: %v", err)
		}
		invalid := preferred
		invalid.Algorithm = 0
		delete(n.runtime.keyReveals, preferred)
		n.runtime.keyReveals[invalid] = valid[preferred]
		n.runtime.preferredKeyReveals[1] = invalid
		n.runtime.keyRevealsPrunedAt = 0
		if err := n.pruneKeyReveals(); err != nil ||
			n.runtime.preferredKeyReveals[1] != variants[0] || n.runtime.keyRevealCounts[1] != 3 {
			t.Fatalf("pruning did not select the smallest surviving commitment: %v", err)
		}
		n.runtime.keyRevealCounts[1]++
	}
	n.runtime.keyReveals = valid
	n.runtime.preferredKeyReveals[1] = variants[0]
	f.withReveals(f.creationReveals(1, 16)[15:], f.createSequencer(56, 26, f.n.native.MinBond)...)
	for range 4 {
		if added, err := n.AdmitKeyRevealSidecar(newSidecar(17, 26)); err != nil || !added {
			t.Fatalf("activated sequence kept a slot: added=%t, err=%v", added, err)
		}
	}
	if _, ok := n.KeyRevealSidecar(kept.Reveal); ok {
		t.Fatal("activated sequence remained in the pool")
	}
}

func TestKeyRevealAutomaticCancellation(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	owner, nominee := fixtureAddress(f.other), fixtureAddress(f.seq)
	next, err := crypto.ToECDSA(common.Hash{31: 9}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	id := f.keyID(testkeys.PublicKey(next))
	tip := big.NewInt(13)
	payment := new(big.Int).Add(f.keyRevealCharge(), tip)
	f.normal(f.tx(3, nominee, 30_000_000, ""), f.txWei(3, hub, payment, "setSequencerKey", uint64(0), id, owner, tip))
	f.normal(f.tx(3, hub, 0, "nominateOwner", uint64(0), nominee))
	if requestAt(t, f.replica.native, 1).Status != state.PendingKey {
		t.Fatal("nomination cancelled the pending rotation")
	}
	f.normal(f.tx(2, hub, 0, "acceptOwner", uint64(0), uint64(2)))
	if requestAt(t, f.replica.native, 1).Status != state.Cancelled || f.replica.native.Members[0].Owner != state.Address(nominee) {
		t.Fatal("handoff did not cancel the old rotation")
	}
	f.normal(f.txWei(2, hub, payment, "setSequencerKey", uint64(0), id, nominee, tip))
	if requestAt(t, f.replica.native, 4).Status != state.PendingKey {
		t.Fatal("new owner could not stage a rotation at the following height")
	}
	f.normal(f.tx(3, hub, 0, "request", protocol.Exit, uint64(0), common.Address{}, uint64(0)),
		f.tx(2, hub, 0, "request", protocol.Exit, uint64(0), common.Address{}, uint64(0)))
	receipts, _, err := f.replica.InstalledView().ExecutionChain().BlockReceipts(f.replica.CurrentHeader())
	member, ok, readErr := f.replica.native.MemberAt(0)
	if err != nil || len(receipts) != 2 || receipts[0].Status != types.ReceiptStatusFailed || receipts[1].Status != types.ReceiptStatusSuccessful ||
		requestAt(t, f.replica.native, 4).Status != state.Cancelled || requestAt(t, f.replica.native, 5).Status != state.Accepted ||
		f.replica.native.ConsumedSequence != 5 || !ok || readErr != nil || !member.Exiting {
		t.Fatal("only the new owner's exit should cancel the pending rotation")
	}
	for _, tc := range []struct {
		sequence uint64
		refund   common.Address
	}{{1, owner}, {4, nominee}} {
		fee, err := execution.ReadKeyRevealFee(f.el(), escrow, tc.sequence)
		if err != nil || fee.Status != execution.KeyRevealFeeRefundable || fee.Refund != tc.refund ||
			fee.RefundableWei.ToBig().Cmp(tip) != 0 || fee.TipWei.ToBig().Cmp(tip) != 0 {
			t.Fatalf("wrong fee after automatic cancellation of %d: %+v, %v", tc.sequence, fee, err)
		}
	}
	before := f.el().GetBalance(nominee).ToBig()
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Input{BidGwei: 1, Transactions: [][]byte{
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(1)),
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(4)),
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(1)),
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(4)),
	}}})
	receipts, _, err = f.replica.InstalledView().ExecutionChain().BlockReceipts(f.replica.CurrentHeader())
	if err != nil || len(receipts) != 4 || receipts[0].Status != 1 || receipts[1].Status != 1 || receipts[2].Status != 0 || receipts[3].Status != 0 {
		t.Fatal("refunds must succeed exactly once", err)
	}
	db := f.el()
	if !db.GetBalance(escrow).IsZero() || db.GetBalance(nominee).ToBig().Cmp(new(big.Int).Add(before, tip)) != 0 {
		t.Fatal("automatic cancellation refunds failed to reach their fixed recipients")
	}
	f.recordKeyRevealAuthRoots()
}

func TestKeyRevealExpiry(t *testing.T) {
	t.Parallel()
	const (
		rotationSeq       uint64 = 2
		creationSeq       uint64 = 4
		refundRotationSeq uint64 = 6
		rotationTip       int64  = 19
	)
	m, err := jsonfile.Read[genesis.Manifest]("../spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	m.MinBondGwei, m.Economics.SlashGwei, m.Economics.KeyRevealTimeout = 100, 1, 8
	for i, bond := range []uint64{100, 200} {
		m.LiquidGwei += m.Sequencers[i].BondGwei - bond
		m.Sequencers[i].BondGwei = bond
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	f := newRequestHistory(t, testgenesis.FreshPackage(t, file))
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	ownerKey, err := crypto.ToECDSA(common.Hash{31: 4}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	rotationKey, err := crypto.ToECDSA(common.Hash{31: 9}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	charge := f.keyRevealCharge()
	f.normal(f.tx(3, crypto.PubkeyToAddress(ownerKey.PublicKey), 40_000_000, ""),
		f.tx(3, hub, 0, "setParameters", uint64(4), [5]uint64{1}), // Unauthorized EVM transaction.
		f.tx(4, hub, 0, "setParameters", uint64(4), [5]uint64{2}),
		f.txWei(3, hub, new(big.Int).Add(charge, big.NewInt(rotationTip)), "setSequencerKey", uint64(0), f.keyID(testkeys.PublicKey(rotationKey)), fixtureAddress(f.seq), big.NewInt(rotationTip)))
	if f.n.native.KeyRevealTimeout != 2 || f.n.native.ConsumedSequence != rotationSeq {
		t.Fatal("only the Hub owner must be able to queue a timeout change")
	}
	update := f.tx(4, hub, 0, "setParameters", uint64(4), [5]uint64{8})
	create := f.createSequencer(40, 10, 100)
	f.normal(append(append([][]byte{update}, create...), f.txWei(3, escrow, big.NewInt(31), "increaseKeyRevealTip", creationSeq), f.tx(3, common.Address(f.n.native.Members[1].Owner), 40000000, ""), f.tx(9, hub, 0, "configurePayout", uint64(1), f.n.frozen.OperationsVault))...)
	pending := f.replica.Head()
	if rec := requestAt(t, f.replica.native, creationSeq); rec.Status != state.PendingKey || rec.PendingSinceH != 2 || rec.ExpiresAtH != 4 ||
		f.n.native.KeyRevealTimeout != 8 {
		t.Fatalf("deadline did not freeze from the parent configuration: %+v", rec)
	}
	reveal := f.creationReveals(creationSeq, 1)[0]
	refs, _ := revealInputs(t, f.n.image.NetworkInstanceID(), []revealFixture{reveal})
	if ok, err := f.admitKeyReveal(reveal); !ok || err != nil || len(f.n.preferredKeyReveals(protocol.V1Rules().Enrollment)) != 1 {
		t.Fatalf("refused the last usable reveal height: %t, %v", ok, err)
	}
	f.outcome(protocol.NoReveal, 1, f.other)
	if ok, err := f.admitKeyReveal(reveal); ok || err == nil || len(f.n.preferredKeyReveals(protocol.V1Rules().Enrollment)) != 0 || f.n.WantsKeyReveal(refs[0]) {
		t.Fatalf("deadline did not reject and evict the sidecar: %t, %v", ok, err)
	}
	input, err := protocol.MarshalSSZ(&protocol.Input{BidGwei: 1, KeyReveals: refs})
	if err != nil {
		t.Fatal(err)
	}
	f.block(f.committedCandidate(0, f.seq, input, common.Hash{}))
	atDeadline := f.replica.Head()
	record, err := protocol.DecodeRecord(f.steps[3].Record)
	if err != nil {
		t.Fatal(err)
	}
	fault, err := record.Body.KeyRevealFault()
	if err != nil || fault == nil || fault.Stage != protocol.KeyRevealFaultStatus || fault.Index != 0 {
		t.Fatalf("wrong signed deadline fault: %+v, %v", fault, err)
	}
	if atDeadline.H != 4 || atDeadline.E != pending.E || atDeadline.ExecutionRoot != pending.ExecutionRoot {
		t.Fatal("consensus-only heights changed the execution anchor")
	}
	var query metisrpc.Request
	client := f.rpcClient()
	if err := client.CallContext(t.Context(), &query, "metis_getRequest", hexutil.EncodeUint64(creationSeq)); err != nil ||
		!query.AwaitingExpiryCleanup || query.ExpiresAtH != 4 || query.KeyRevealFee == nil ||
		query.KeyRevealFee.Status != hexutil.Uint64(execution.KeyRevealFeePendingReveal) {
		t.Fatalf("wrong consensus-only request state: %+v, %v", query, err)
	}
	var snap chainsnapshot.Snapshot
	snap.Header = record.Header
	if err := snap.CaptureNative(*f.replica.native); err != nil {
		t.Fatal(err)
	}
	for header := f.replica.CurrentHeader(); header != nil; header = f.replica.GetHeader(header.ParentHash, header.Number.Uint64()-1) {
		snap.Headers = append(snap.Headers, header)
		if header.Number.Uint64() == f.replica.image.Execution.Number {
			break
		}
	}
	snap.Body, err = rlp.EncodeToBytes(rawdb.ReadBody(f.replica.el, atDeadline.ExecutionHash, atDeadline.E))
	if err != nil {
		t.Fatal(err)
	}
	snap.Accounts, err = execution.ExportState(f.replica.el, f.replica.trie, atDeadline.ExecutionRoot)
	if err != nil {
		t.Fatal(err)
	}
	restored := installed(t, t.TempDir(), f.replica.image)
	t.Cleanup(func() { _ = restored.Close() })
	if err := restored.installExecutionSnapshot(atDeadline, &snap); err != nil {
		t.Fatal(err)
	}
	base, err := restored.authenticateSnapshot(&snap.Base, chainsnapshot.Trust{}, checkpoint.VerifiedAccepted{Head: atDeadline}, false)
	if err != nil {
		t.Fatal(err)
	}
	restored.useBase(base)
	restored.historyBase = base
	if err := restored.publishInstalledView(); err != nil {
		t.Fatal(err)
	}
	if rec := requestAt(t, restored.native, creationSeq); rec.Status != state.PendingKey || rec.ExpiresAtH != 4 {
		t.Fatalf("snapshot lost the authenticated due request: %+v", rec)
	}

	refs, sidecars := revealInputs(t, f.n.image.NetworkInstanceID(), []revealFixture{f.reveal(rotationSeq, rotationKey)})
	f.clock += testClock(f.n.native.JailSeconds)
	f.block(consensus.Offer{Index: 1, Signer: f.other, KeyRevealWitnesses: sidecars, Input: protocol.Input{
		BidGwei: 1, KeyReveals: refs, Transactions: [][]byte{
			// Admit and automatically cancel the rotation in the same FIFO prefix.
			f.txWei(3, hub, new(big.Int).Add(charge, big.NewInt(13)), "setSequencerKey", uint64(0), f.keyID(reveal.PublicKey), common.HexToAddress("0xbeef"), big.NewInt(13)),
			f.tx(4, hub, 0, "forceRemoveSequencer", uint64(0)),
		},
	}})
	member, ok, err := f.replica.native.MemberAt(0)
	if rec := requestAt(t, f.replica.native, rotationSeq); err != nil || !ok || rec.Status != state.Accepted || member.Key.KeyID != refs[0].KeyID || member.ActiveGwei != 99 || !member.Exiting {
		t.Fatalf("the eligible rotation did not activate alongside expiry: %+v", rec)
	}
	for i, want := range []uint8{state.Expired, state.Cancelled, state.Accepted} {
		seq := []uint64{creationSeq, refundRotationSeq, refundRotationSeq + 1}[i]
		if got := requestAt(t, f.replica.native, seq).Status; got != want {
			t.Fatalf("request %d status %d, want %d", seq, got, want)
		}
	}
	for _, tc := range []struct{ sequence, tip uint64 }{{creationSeq, 31}, {refundRotationSeq, 13}} {
		fee, err := execution.ReadKeyRevealFee(f.el(), escrow, tc.sequence)
		if err != nil || fee.Status != execution.KeyRevealFeeRefundable || fee.RefundableWei.CmpUint64(tc.tip) != 0 {
			t.Fatalf("wrong refundable fee for %d: %+v, %v", tc.sequence, fee, err)
		}
	}
	h := f.replica.CurrentHeader()
	if err := f.replica.cl.Delete(storage.VaultFlowKey(h.Hash())); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := f.replica.InstalledView().VaultFlows(h)
	if err != nil || rebuilt.OperationsVault.KeyRevealFees.Cmp(charge) != 0 || rebuilt.OperationsVault.KeyRevealTips.Cmp(big.NewInt(rotationTip)) != 0 {
		t.Fatalf("archive lost the same-block submission fee or reveal tip: %+v, %v", rebuilt, err)
	}
	view := f.replica.InstalledView()
	requests, err := view.ExecutionRequests(h.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.ArchiveRequests(f.replica.cl, h.Hash(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := view.VaultFlows(h); err == nil || err.Error() != "vault index execution requests differ from the authenticated header" {
		t.Fatalf("vault rebuild accepted substituted requests: %v", err)
	}
	if err := storage.ArchiveRequests(f.replica.cl, h.Hash(), requests); err != nil {
		t.Fatal(err)
	}
	var commonHead struct {
		protocol.Head
		Height hexutil.Uint64 `json:"height"`
	}
	if err := client.CallContext(t.Context(), &commonHead, "metis_getCommonHead"); err != nil ||
		commonHead.Head != f.replica.Head() || uint64(commonHead.Height) != commonHead.H {
		t.Fatalf("CommonHead height projection differs: %+v, %v", commonHead, err)
	}
	query = metisrpc.Request{}
	if err := client.CallContext(t.Context(), &query, "metis_getRequest", hexutil.EncodeUint64(creationSeq)); err != nil ||
		query.Status != hexutil.Uint64(state.Expired) || query.AwaitingExpiryCleanup || query.PendingKeyID != nil || query.ExpiresAtH != 4 {
		t.Fatalf("wrong RPC expiry record: %+v, %v", query, err)
	}
	// Exercise the governance boundary in the same independently replayed history.
	timeouts := []struct {
		value  uint64
		status uint8
	}{
		{0, state.Rejected},
		{1, state.Rejected},
		{2, state.Accepted},
		{256, state.Accepted},
		{state.MaxKeyRevealTimeout, state.Accepted},
		{state.MaxKeyRevealTimeout + 1, state.Rejected},
	}
	refunds := [][]byte{
		f.tx(3, escrow, 0, "claimRefund", creationSeq),
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", creationSeq),
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", refundRotationSeq),
	}
	for _, timeout := range timeouts {
		refunds = append(refunds, f.tx(4, hub, 0, "setParameters", uint64(4), [5]uint64{timeout.value}))
	}
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Input{BidGwei: 1, Transactions: refunds}})
	for i, timeout := range timeouts {
		if got := requestAt(t, f.replica.native, refundRotationSeq+2+uint64(i)).Status; got != timeout.status {
			t.Fatalf("timeout %d: status %d, want %d", timeout.value, got, timeout.status)
		}
	}
	if f.replica.native.KeyRevealTimeout != state.MaxKeyRevealTimeout {
		t.Fatal("last invalid timeout altered the accepted maximum")
	}
	if !f.el().GetBalance(escrow).IsZero() {
		t.Fatal("expiry and same-prefix cancellation did not release the independent refund liabilities")
	}
	for _, step := range f.steps[atDeadline.H:] {
		signed, err := protocol.DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := signed.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		if err := restored.ApplyAcceptedReplay(t.Context(), &inputs); err != nil {
			t.Fatalf("replay from snapshot at H%d: %v", signed.Header.Height, err)
		}
		var header types.Header
		if err := rlp.DecodeBytes(step.Header, &header); err != nil {
			t.Fatal(err)
		}
		head := restored.Head()
		if head.ConsensusRoot != signed.Header.ConsensusRoot || head.ExecutionRoot != header.Root || head.ExecutionHash != signed.Header.ExecutionHash {
			t.Fatalf("snapshot replay diverged at H%d", signed.Header.Height)
		}
	}
	if restored.Head() != f.replica.Head() {
		t.Fatal("snapshot replay produced a different common head")
	}
	f.recordKeyRevealAuthRoots()
}

func TestMaximumKeyRevealExpiryWork(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	ownerKey, err := crypto.ToECDSA(common.Hash{31: 4}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(ownerKey.PublicKey), 40_000_000, ""),
		f.tx(4, f.n.frozen.Hub, 0, "setParameters", uint64(4), [5]uint64{2}))
	for i, firstSequence := range []uint64{2, 2 + state.MaxPendingKeyRequests} {
		if i != 0 {
			f.normal() // H3 is the sole eligible reveal height. Leave all requests pending.
		}
		txs := f.creationTransactions(state.MaxPendingKeyRequests, f.n.native.MinBond)
		for i := range uint64(state.MaxPendingKeyRequests) {
			txs = append(txs, f.txWei(3, f.n.frozen.Escrow, big.NewInt(1), "increaseKeyRevealTip", firstSequence+i))
		}
		f.normal(txs...)
	}
	f.checkKeyRevealFeeCalls(2, state.MaxPendingKeyRequests, protocol.MaxRequestPrefix, state.KeyRevealFeeRefundTip, state.KeyRevealFeeAdmit)
	for i := range uint64(state.MaxPendingKeyRequests) {
		fee, err := execution.ReadKeyRevealFee(f.el(), f.n.frozen.Escrow, 2+i)
		if err != nil || fee.Status != execution.KeyRevealFeeRefundable || fee.RefundableWei.CmpUint64(1) != 0 ||
			requestAt(t, f.replica.native, 2+i).Status != state.Expired ||
			requestAt(t, f.replica.native, 2+state.MaxPendingKeyRequests+i).Status != state.PendingKey {
			t.Fatalf("same-block capacity reuse failed at position %d", i)
		}
	}
	step := f.steps[3]
	var witness consensus.Witness
	if err := rlp.DecodeBytes(step.Witness, &witness); err != nil {
		t.Fatal(err)
	}
	calls, err := f.replica.InstalledView().SystemCalls(t.Context(), 4)
	if err != nil {
		t.Fatal(err)
	}
	var gas uint64
	var stateGas int64
	for _, call := range calls.Calls {
		gas += call.ExecutionGas
		stateGas += call.StateGas
	}
	proofInputBytes := len(step.Witness) + len(step.Record) + len(step.Header)
	for _, request := range step.Requests {
		proofInputBytes += len(request)
	}
	t.Logf("H4: %d system calls, %d execution gas, %d state gas, %d native leaves, %d EL trie nodes, %d witness bytes and %d replay input bytes before framing",
		len(calls.Calls), gas, stateGas, len(witness.Proof.Leaves), len(witness.EL.State), len(step.Witness), proofInputBytes)
	f.recordKeyRevealAuthRoots()
}

// Active V1 keys still sign after enrollment of their algorithm closes.
// A cached valid PoP cannot authorize a new binding after activation.
func TestEnrollmentRetirement(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	start := img.Execution.Timestamp
	plan := upgradeSchedule(t, start, start+100, start+300)
	v2 := escrowForkRules(hubForkRules("V2", plan.Rules(2)))
	v3 := hubForkRules("V3", plan.Rules(3))
	v3.DepositEscrowCodeHash = v2.DepositEscrowCodeHash
	installTestFork(t, img, plan.Upgrades(), v2, v3)
	f := newRequestNodes(t, img)
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	admin, err := crypto.ToECDSA(common.Hash{31: 4}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, ""),
		f.tx(4, hub, 0, "setParameters", uint64(4), [5]uint64{2}))
	const seq = 2 // Timeout update, then creation. Authorization is local to the Hub.
	txs := f.createSequencer(40, 10, 1000)
	f.normal(append(txs, f.txWei(3, escrow, big.NewInt(31), "increaseKeyRevealTip", uint64(seq)))...)
	pending := requestAt(t, f.n.native, seq)
	if pending.PendingSinceH != 2 || pending.ExpiresAtH != 4 {
		t.Fatalf("wrong original deadline %+v", pending)
	}
	reveal := f.creationReveals(seq, 1)
	if ok, err := f.admitKeyReveal(reveal[0]); !ok || err != nil {
		t.Fatal("valid before activation", err)
	}
	if len(f.n.preferredKeyReveals(img.Schedule.Rules(1).Enrollment)) != 1 || len(f.n.preferredKeyReveals(img.Schedule.Rules(2).Enrollment)) != 0 {
		t.Fatal("cached Reveal bypassed enrollment policy")
	}
	refs, sidecars := revealInputs(t, f.n.image.NetworkInstanceID(), reveal)
	raw, err := protocol.MarshalSSZ(&protocol.Input{BidGwei: 1, KeyReveals: refs})
	if err != nil {
		t.Fatal(err)
	}
	f.clock = testClock(start + 100)
	before := f.n.Head()
	f.block(f.committedCandidate(1, f.other, raw, common.Hash{}, sidecars...))
	r, err := protocol.DecodeRecord(f.steps[2].Record)
	if err != nil {
		t.Fatal(err)
	}
	fault, err := r.Body.KeyRevealFault()
	if err != nil || r.Open.ProtocolVersion != 2 || fault == nil || fault.Stage != protocol.KeyRevealFaultAlgorithm || f.n.Head().ExecutionRoot != before.ExecutionRoot || requestAt(t, f.replica.native, seq).Status != state.PendingKey {
		t.Fatalf("retired enrollment fault %+v %v", fault, err)
	}
	key := f.n.native.ValidatorKey
	beneficiary := fixtureAddress(f.other)
	fee := f.keyRevealCharge()
	f.normal(f.txWei(4, hub, new(big.Int).Add(fee, big.NewInt(1)), "appointValidator", beneficiary, key.KeyID, beneficiary, big.NewInt(1)))
	if f.el().GetCodeHash(hub) != v2.HubCodeHash || f.el().GetCodeHash(escrow) != v2.DepositEscrowCodeHash || f.replica.native.ValidatorKey != key || common.Address(f.replica.native.Validator) != beneficiary || requestAt(t, f.replica.native, seq+1).Status != state.Accepted || requestAt(t, f.replica.native, seq).Status != state.Expired {
		t.Fatal("changed original key, blocked beneficiary or lost expiry")
	}
	for id, tip := range map[uint64]uint64{seq: 31, seq + 1: 1} {
		rec, err := execution.ReadKeyRevealFee(f.el(), escrow, id)
		if err != nil || rec.Status != execution.KeyRevealFeeRefundable || rec.RefundableWei.CmpUint64(tip) != 0 {
			t.Fatalf("wrong refundable tip %d: %+v %v", id, rec, err)
		}
	}
	flows, err := f.replica.InstalledView().VaultFlows(f.replica.CurrentHeader())
	if err != nil || flows.OperationsVault.KeyRevealFees.Cmp(fee) != 0 {
		t.Fatal("fixed fee lost", err)
	}
	f.normal(f.tx(3, escrow, 0, "claimRefund", uint64(seq)), f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(seq)), f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(seq+1)))
	if !f.el().GetBalance(escrow).IsZero() {
		t.Fatal("escrow did not release bond and both tips")
	}
}
