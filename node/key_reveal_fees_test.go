package node

import (
	"bytes"
	"crypto/mldsa"
	"encoding/binary"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/state"
)

func TestKeyRevealFeeLifecycle(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	client := f.rpcClient()
	var quote metisrpc.KeyRevealQuote
	if err := client.CallContext(t.Context(), &quote, "metis_getKeyRevealQuote"); err != nil {
		t.Fatal(err)
	}
	charge := f.keyRevealCharge()
	if quote.ParentBlockID != f.n.Head().BlockID || quote.Height != 1 ||
		quote.KeyRevealDAGas != execution.KeyRevealDAGas || quote.KeyRevealDAFeeWei.ToInt().Cmp(charge) != 0 {
		t.Fatalf("wrong next-NORMAL quote: %+v", quote)
	}
	admin, err := crypto.ToECDSA(common.Hash{31: 4}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	next, err := crypto.ToECDSA(common.Hash{31: 9}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	owner := crypto.PubkeyToAddress(admin.PublicKey)
	coinbase := common.HexToAddress("0xbeef")
	tip, added, validatorTip := big.NewInt(17), big.NewInt(31), big.NewInt(19)
	validatorCharge := new(big.Int).Add(charge, validatorTip)
	id := f.keyID(testkeys.PublicKey(next))
	f.normal(f.tx(3, owner, 40_000_000, ""),
		f.txWei(3, hub, new(big.Int).Add(charge, tip), "setSequencerKey", uint64(1), id, tip),
		f.txWei(4, hub, validatorCharge, "appointValidator", owner, id, validatorTip))
	for _, seq := range []uint64{1, 2} {
		if requestAt(t, f.replica.native, seq).Status != state.PendingKey {
			t.Fatalf("request %d did not enter PendingKey", seq)
		}
	}
	if db := f.el(); !db.GetBalance(coinbase).IsZero() ||
		db.GetBalance(escrow).ToBig().Cmp(new(big.Int).Add(new(big.Int).Add(charge, validatorCharge), tip)) != 0 {
		t.Fatal("admission did not leave both fees escrowed")
	}
	for _, seq := range []uint64{1, 2} {
		if ok, err := f.admitKeyReveal(f.reveal(seq, next)); err != nil || !ok {
			t.Fatalf("queue reveal %d: %t, %v", seq, ok, err)
		}
	}
	var selected []uint64
	for _, sidecar := range f.n.preferredKeyReveals() {
		selected = append(selected, sidecar.Reveal.Sequence)
	}
	if !slices.Equal(selected, []uint64{2, 1}) {
		t.Fatalf("preferred reveal order does not match authenticated tips: %v", selected)
	}
	refs, sidecars := revealInputs(t, f.n.profile.Instance, []revealFixture{f.reveal(1, next)})
	f.block(consensus.Offer{Index: 2, Signer: f.other, KeyRevealWitnesses: sidecars, Input: protocol.Input{
		BidGwei: 1, Coinbase: coinbase, KeyReveals: refs, Transactions: [][]byte{
			f.txWei(4, escrow, added, "increaseKeyRevealTip", uint64(1)),
			f.tx(4, hub, 0, "cancelKeyRequest", uint64(2)),
			f.tx(3, hub, 0, "cancelKeyRequest", uint64(1)),
		},
	}})
	for i, want := range []uint8{state.Accepted, state.Cancelled, state.Accepted, state.Rejected} {
		if got := requestAt(t, f.replica.native, uint64(i+1)).Status; got != want {
			t.Fatalf("request %d status %d, want %d", i+1, got, want)
		}
	}
	db := f.el()
	record, err := execution.ReadKeyRevealFee(db, escrow, 1)
	paidTip := new(big.Int).Add(tip, added)
	if err != nil || record.Status != execution.KeyRevealFeeSettled || record.TipWei.ToBig().Cmp(paidTip) != 0 ||
		db.GetBalance(escrow).ToBig().Cmp(validatorCharge) != 0 {
		t.Fatalf("settlement or retained refund mismatch: %+v, %v", record, err)
	}
	view := f.replica.InstalledView()
	flows, err := view.VaultFlows(f.replica.CurrentHeader())
	if err != nil || flows.DAVault.KeyRevealFees.Cmp(charge) != 0 || flows.DAVault.Fees.Sign() == 0 {
		t.Fatalf("vault gross fees: %+v, %v", flows, err)
	}
	receipts, _, err := view.ExecutionChain().BlockReceipts(f.replica.CurrentHeader())
	if err != nil {
		t.Fatal(err)
	}
	wantCoinbase := new(big.Int).Set(paidTip)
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
	if selected := f.n.preferredKeyReveals(); len(selected) != 0 {
		t.Fatal("the pool retained terminal KeyReveal sidecars")
	}
	want := new(uint256.Int).Add(db.GetBalance(owner), uint256.MustFromBig(validatorCharge))
	f.block(consensus.Offer{Index: 2, Signer: f.other, Input: protocol.Input{BidGwei: 1, Transactions: [][]byte{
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
		step.AuthStatementRoots, err = inputs.AuthRoots(protocol.BlockIDDomain(f.n.profile.BlockDomain))
		if err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestMaximumKeyRevealFeeWork(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	const revealCount = protocol.MaxKeyRevealsPerCandidate
	f.normal(f.creationTransactions(revealCount, 1)...)
	f.withReveals(f.creationReveals(1, revealCount), f.validatorFeeRefundTransactions()...)
	f.checkKeyRevealFeeCalls(revealCount, protocol.MaxRequestPrefix)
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
	f.checkKeyRevealFeeCalls(0, protocol.MaxRequestPrefix)
	escrow := f.n.frozen.Escrow
	db := f.el()
	want := new(big.Int).Mul(charge, big.NewInt(protocol.MaxRequestPrefix))
	if db.GetBalance(escrow).ToBig().Cmp(want) != 0 {
		t.Fatal("refund actions moved the fees out of escrow")
	}
	f.recordKeyRevealAuthRoots()
}

func (f *requestHistory) validatorFeeRefundTransactions() [][]byte {
	transactions := make([][]byte, protocol.MaxRequestPrefix)
	for i := range transactions {
		transactions[i] = f.tx(4, f.n.frozen.Hub, 0, "appointValidator", f.other.Address(), f.n.native.ValidatorKey.KeyID)
	}
	return transactions
}

func (f *requestHistory) checkKeyRevealFeeCalls(settled, refundable int) {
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
		sequence := uint64(count) + 1
		action := state.KeyRevealFeeSettle
		if count >= settled {
			action = state.KeyRevealFeeRefund
		}
		if len(call.Input) != 68 || binary.BigEndian.Uint64(call.Input[28:36]) != sequence ||
			call.Input[67] != byte(action) || len(call.Output) != 64 {
			f.t.Fatalf("noncanonical fee action %d: %+v", sequence, call)
		}
		count++
		gas += call.ExecutionGas
		stateGas += call.StateGas
	}
	if count != settled+refundable {
		f.t.Fatalf("resolved %d fees, want %d", count, settled+refundable)
	}
	f.t.Logf("H=%d: %d ordered fee calls used %d execution gas and %d state gas", head.H, count, gas, stateGas)
}

func TestKeyRevealPricingAfterConsensusOnly(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	priceBefore := f.keyRevealCharge()
	admin, err := crypto.ToECDSA(common.Hash{31: 4}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	const nextPrice = 41
	f.normal(f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, ""),
		f.tx(4, hub, 0, "setParameters", uint64(1), [5]uint64{1, 1, 1, nextPrice, nextPrice}))
	before := f.replica.Head()
	f.outcome(protocol.NoReveal, 2, f.other)
	if after := f.replica.Head(); after.H != before.H+1 || after.ExecutionRoot != before.ExecutionRoot {
		t.Fatal("CL-only result changed the execution state")
	}
	readPrice := func() *big.Int {
		word := f.el().GetState(escrow, execution.KeyRevealDAFeeSlot)
		return new(big.Int).SetBytes(word[:])
	}
	var quote metisrpc.KeyRevealQuote
	priceAfter := big.NewInt(nextPrice * execution.KeyRevealDAGas)
	if err := f.rpcClient().CallContext(t.Context(), &quote, "metis_getKeyRevealQuote"); err != nil ||
		quote.ParentBlockID != f.n.Head().BlockID || quote.Height != 3 || quote.DAGasPrice != nextPrice ||
		quote.KeyRevealDAFeeWei.ToInt().Cmp(priceAfter) != 0 || readPrice().Cmp(priceBefore) != 0 {
		t.Fatalf("wrong quote on CL-only parent: %+v, %v", quote, err)
	}
	operator, err := crypto.ToECDSA(common.Hash{31: 9}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	id := f.keyID(testkeys.PublicKey(operator))
	f.normal(f.txWei(3, hub, priceBefore, "setSequencerKey", uint64(1), id, new(big.Int)),
		f.txWei(3, hub, priceAfter, "setSequencerKey", uint64(1), id, new(big.Int)))
	receipts, _, err := f.replica.InstalledView().ExecutionChain().BlockReceipts(f.replica.CurrentHeader())
	if err != nil || len(receipts) != 2 || receipts[0].Status != types.ReceiptStatusFailed ||
		receipts[1].Status != types.ReceiptStatusSuccessful || readPrice().Cmp(priceAfter) != 0 ||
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
	f.normal(f.txWei(3, f.n.frozen.Hub, new(big.Int).Add(charge, tip), "setSequencerKey", uint64(1), id, tip))
	vault := f.n.frozen.DAVault
	before := new(uint256.Int).Set(f.el().GetBalance(vault))
	refs, sidecars := revealInputs(t, f.n.profile.Instance, []revealFixture{f.reveal(1, operator)})
	f.block(consensus.Offer{Index: 2, Signer: f.other, KeyRevealWitnesses: sidecars, Input: protocol.Input{
		BidGwei: 1, Coinbase: escrow, KeyReveals: refs,
	}})
	db := f.el()
	wantVault := new(uint256.Int).Add(before, uint256.MustFromBig(charge))
	if !db.GetBalance(vault).Eq(wantVault) || db.GetBalance(escrow).ToBig().Cmp(tip) != 0 {
		t.Fatal("incorrect net balances when the escrow is the reveal Coinbase")
	}
	fee, err := execution.ReadKeyRevealFee(db, escrow, 1)
	if err != nil || fee.Status != execution.KeyRevealFeeSettled || fee.TipWei.ToBig().Cmp(tip) != 0 || fee.DAFeeWei.ToBig().Cmp(charge) != 0 {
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
	f.block(consensus.Offer{Index: 2, Signer: f.other, Input: protocol.Input{BidGwei: 1, Transactions: [][]byte{
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(1)),
	}}})
	receipts, _, err := f.replica.InstalledView().ExecutionChain().BlockReceipts(f.replica.CurrentHeader())
	if err != nil || len(receipts) != 1 || receipts[0].Status != types.ReceiptStatusFailed || f.el().GetBalance(escrow).ToBig().Cmp(tip) != 0 {
		t.Fatalf("the settled self-tip is incorrectly refundable: %v", err)
	}
	f.recordKeyRevealAuthRoots()
}

func TestKeyRevealPendingCapacity(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	assertFull := func() {
		t.Helper()
		if count, err := f.replica.native.PendingKeyCount(); err != nil || count != 16 {
			t.Fatalf("pending key count = %d, want 16: %v", count, err)
		}
	}
	f.normal(f.creationTransactions(16, 1)...)
	assertFull()

	txs := f.createSequencer(56, 26, 1)
	txs = append(txs, f.tx(4, hub, 0, "cancelKeyRequest", uint64(16)))
	txs = append(txs, f.createSequencer(57, 27, 1)...)
	f.normal(txs...)
	for _, tc := range []struct {
		sequence uint64
		status   uint8
	}{{17, state.Rejected}, {16, state.Cancelled}} {
		fee, err := execution.ReadKeyRevealFee(f.el(), escrow, tc.sequence)
		if requestAt(t, f.replica.native, tc.sequence).Status != tc.status || err != nil || fee.Status != execution.KeyRevealFeeRefundable {
			t.Fatalf("request %d did not become refundable with status %d: %v", tc.sequence, tc.status, err)
		}
	}
	if requestAt(t, f.replica.native, 19).Status != state.PendingKey {
		t.Fatal("cancellation did not free a slot for the later request in the same prefix")
	}
	assertFull()

	f.withReveals(f.creationReveals(1, 1), f.createSequencer(58, 28, 1)...)
	if requestAt(t, f.replica.native, 1).Status != state.Accepted || requestAt(t, f.replica.native, 20).Status != state.PendingKey {
		t.Fatal("parent reveal did not free a slot before processing the new Hub prefix")
	}
	assertFull()
	f.recordKeyRevealAuthRoots()
}

func TestKeyRevealSidecarPoolCapacity(t *testing.T) {
	t.Parallel()
	f := newRequestNodes(t, testgenesis.Approved(t))
	f.normal(f.creationTransactions(16, 1)...)
	n := f.n
	network := protocol.NetworkInstanceID(n.profile.Instance)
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
	f.normal(append([][]byte{f.tx(4, n.frozen.Hub, 0, "cancelKeyRequest", uint64(16))}, f.createSequencer(56, 26, 1)...)...)
	for range 4 {
		if added, err := n.AdmitKeyRevealSidecar(newSidecar(18, 26)); err != nil || !added {
			t.Fatalf("cancelled sequence kept a slot: added=%t, err=%v", added, err)
		}
	}
	if _, ok := n.KeyRevealSidecar(kept.Reveal); ok {
		t.Fatal("cancelled sequence remained in the pool")
	}
}

func TestKeyRevealAutomaticCancellation(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	owner, nominee := f.other.Address(), f.seq.Address()
	next, err := crypto.ToECDSA(common.Hash{31: 9}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	id := f.keyID(testkeys.PublicKey(next))
	tip := big.NewInt(13)
	payment := new(big.Int).Add(f.keyRevealCharge(), tip)
	f.normal(f.tx(3, nominee, 30_000_000, ""), f.txWei(3, hub, payment, "setSequencerKey", uint64(1), id, tip),
		f.tx(3, hub, 0, "nominateOwner", uint64(1), nominee))
	if requestAt(t, f.replica.native, 1).Status != state.PendingKey {
		t.Fatal("nomination cancelled the pending rotation")
	}
	f.normal(f.tx(2, hub, 0, "acceptOwner", uint64(1), uint64(2)))
	if requestAt(t, f.replica.native, 1).Status != state.Cancelled || f.replica.native.Members[1].Owner != state.Address(nominee) {
		t.Fatal("handoff did not cancel the old rotation")
	}
	f.normal(f.txWei(2, hub, payment, "setSequencerKey", uint64(1), id, tip))
	if requestAt(t, f.replica.native, 4).Status != state.PendingKey {
		t.Fatal("new owner could not stage a rotation at the following height")
	}
	f.normal(f.tx(3, hub, 0, "request", protocol.Exit, uint64(1), common.Address{}, uint64(0)),
		f.tx(2, hub, 0, "request", protocol.Exit, uint64(1), common.Address{}, uint64(0)))
	if requestAt(t, f.replica.native, 4).Status != state.Cancelled || requestAt(t, f.replica.native, 5).Status != state.Rejected ||
		requestAt(t, f.replica.native, 6).Status != state.Accepted || !f.replica.native.Members[1].Exiting {
		t.Fatal("only the new owner's exit should cancel the pending rotation")
	}
	for _, tc := range []struct {
		sequence uint64
		refund   common.Address
	}{{1, owner}, {4, nominee}} {
		fee, err := execution.ReadKeyRevealFee(f.el(), escrow, tc.sequence)
		if err != nil || fee.Status != execution.KeyRevealFeeRefundable || fee.Refund != tc.refund ||
			fee.TipWei.ToBig().Cmp(tip) != 0 || fee.DAFeeWei.ToBig().Cmp(f.keyRevealCharge()) != 0 {
			t.Fatalf("wrong fee after automatic cancellation of %d: %+v, %v", tc.sequence, fee, err)
		}
	}
	before := f.el().GetBalance(nominee).ToBig()
	f.block(consensus.Offer{Index: 2, Signer: f.other, Input: protocol.Input{BidGwei: 1, Transactions: [][]byte{
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(1)),
		f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", uint64(4)),
	}}})
	db := f.el()
	if !db.GetBalance(escrow).IsZero() || db.GetBalance(nominee).ToBig().Cmp(new(big.Int).Add(before, payment)) != 0 {
		t.Fatal("automatic cancellation refunds failed to reach their fixed recipients")
	}
	f.recordKeyRevealAuthRoots()
}
