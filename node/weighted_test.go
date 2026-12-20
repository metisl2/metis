package node

import (
	"bytes"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/state"
)

func TestWeightedWinnerGovernance(t *testing.T) {
	t.Parallel()
	img, m := auctionGenesis(t, 50)
	f := newRequestHistory(t, img)
	f.Manifest = m
	hub := f.n.frozen.Hub
	f.normal(f.creationTransactions(16, 100)...)
	if len(f.n.native.Registered) != 50 {
		t.Fatal("pending creations reserved slots")
	}
	for seq := uint64(1); seq <= 16; seq++ {
		if requestAt(t, f.n.native, seq).Status != state.PendingKey {
			t.Fatal(seq)
		}
	}
	f.withReveals(f.creationReveals(1, 16))
	for seq := uint64(1); seq <= 16; seq++ {
		r := requestAt(t, f.n.native, seq)
		if seq <= 14 && (r.Status != state.Accepted || r.Entity != seq+49) || seq > 14 && r.Status != state.Rejected {
			t.Fatal(r)
		}
	}
	if len(f.n.native.Registered) != 64 || f.n.native.ValidateBid(50, 1) == nil {
		t.Fatal("capacity or new bid budget")
	}
	recipient := common.HexToAddress("0xbabe")
	f.normal(f.tx(40, hub, 0, "request", protocol.WithdrawPrincipal, uint64(50), recipient, uint64(1)),
		f.tx(41, hub, 0, "request", protocol.WithdrawPrincipal, uint64(51), recipient, uint64(1)),
		f.tx(3, m.Sequencers[2].Owner, 30000000, ""), f.tx(3, m.Sequencers[17].Owner, 30000000, ""))
	if len(f.n.native.Registered) != 64 || len(f.n.native.ActiveSequencerIndices(f.clock.Now())) != 62 {
		t.Fatal("bond reduction freed a slot")
	}
	txs := [][]byte{f.tx(4, hub, 0, "forceRemoveSequencer", uint64(50)), f.tx(40, hub, 11, "topUp", uint64(50)),
		f.tx(4, hub, 0, "forceRemoveSequencer", uint64(51)), f.tx(41, hub, 12, "topUpBid", uint64(51))}
	for i := range 2 {
		txs = append(txs, f.createSequencer(byte(80+i), byte(90+i), 10000)...)
	}
	f.clock += 5
	f.normal(txs...)
	f.captureRefundExecution()
	for i, want := range []uint8{state.Accepted, state.Rejected, state.Accepted, state.Rejected, state.PendingKey, state.PendingKey} {
		if r := requestAt(t, f.n.native, uint64(i+19)); r.Status != want {
			t.Fatal(i, r)
		}
	}
	if len(f.n.native.Registered) != 62 || f.el().GetBalance(f.n.frozen.Escrow).CmpUint64(20200*params.GWei) != 0 {
		t.Fatal("direct refund or occupancy")
	}
	var reveals []revealFixture
	for i := range 2 {
		key, err := crypto.ToECDSA(common.Hash{31: byte(90 + i)}.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		reveals = append(reveals, f.reveal(uint64(23+i), key))
	}
	group := func(cap, boost uint64) []byte {
		return f.tx(4, hub, 0, "setParameters", uint64(2), [5]uint64{1000, 200, 1, cap, boost})
	}
	f.withReveals(reveals, f.tx(40, f.n.frozen.Escrow, 0, "claimRefund", uint64(20)), f.tx(41, f.n.frozen.Escrow, 0, "claimRefund", uint64(22)),
		f.tx(3, hub, 800, "topUp", uint64(0)), f.tx(102, hub, 2800, "topUp", uint64(2)), f.tx(117, hub, 4800, "topUp", uint64(17)), group(10000, 2000))
	f.captureRefundExecution()
	h := f.replica.Head()
	receipts := rawdb.ReadReceipts(f.replica.el, h.ExecutionHash, h.E, f.replica.CurrentHeader().Time, f.replica.config)
	if len(receipts) != 6 || receipts[0].Status != 0 || receipts[1].Status != 0 || len(f.n.native.Registered) != 64 || f.n.native.LastSequencerIndex != 65 || f.n.native.ValidateBid(64, 1) == nil {
		t.Fatal("repeated refund, registration or bid budget")
	}
	f.normal(f.tx(80, hub, 200, "topUpBid", uint64(64)), f.tx(40, hub, 0, "request", protocol.WithdrawPrincipal, uint64(50), recipient, uint64(99)))
	var base chainsnapshot.Base
	if err := base.CaptureNative(*f.replica.native); err != nil {
		t.Fatal(err)
	}
	s, err := base.NativeState(img, f.replica.source.parentRoot, f.n.Head().ConsensusRoot, protocol.OutboxCheckpoint{})
	if err != nil || len(s.Members) != 64 || s.IsRegistered(50) {
		t.Fatal("sparse snapshot", err)
	}
	retired, ok, err := s.MemberAt(50)
	if err != nil || !ok || retired.PendingGwei != 99 || !retired.Exiting {
		t.Fatal("historical member", err)
	}
	offers := []consensus.Offer{{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 100}}}
	for i, index := range []uint64{2, 17, 64} {
		signer := sequencerSigner(t, t.TempDir(), []byte{102, 117, 90}[i])
		t.Cleanup(func() {
			if err := signer.Close(); err != nil {
				t.Error(err)
			}
		})
		offers = append(offers, consensus.Offer{Index: index, Signer: signer, Input: protocol.Quote{BidGwei: []uint64{98, 95, 90}[i]}})
	}
	for j, index := range []uint64{64, 2, 0} {
		if j < 2 {
			tx := group([]uint64{20000, 10000}[j], []uint64{2000, 0}[j])
			for k := range offers {
				offers[k].Input.Transactions = [][]byte{tx}
			}
		} else {
			for k := range offers {
				offers[k].Input.Transactions = nil
			}
		}
		old := f.el().GetBalance(m.Validator.Beneficiary).Clone()
		member := f.n.native.Members[index]
		f.clock += 5
		f.block(offers...)
		paid := []uint64{90, 98, 100}[j]
		after := f.n.native.Members[index]
		record, err := protocol.DecodeRecord(f.steps[len(f.steps)-1].Record)
		if err != nil || record.Winner.Bid.SequencerIndex != index || after.ActiveGwei != member.ActiveGwei || after.BidBalanceGwei+paid != member.BidBalanceGwei || !old.AddUint64(old, paid*params.GWei).Eq(f.el().GetBalance(m.Validator.Beneficiary)) {
			t.Fatal("weighted winner settlement", j, err)
		}
	}
}

func TestEmptyRegistration(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub := f.n.frozen.Hub
	f.normal(f.tx(3, common.Address(f.n.native.Members[1].Owner), 30000000, ""),
		f.tx(3, hub, 0, "request", protocol.Exit, uint64(0), common.Address{}, uint64(0)),
		f.tx(9, hub, 0, "request", protocol.Exit, uint64(1), common.Address{}, uint64(0)))
	f.selfBuild()
	f.selfBuild()
	parent := f.n.Head()
	if len(f.n.native.Registered) != 0 || !f.n.native.HasSequencerIndex || f.n.native.LastSequencerIndex != 1 {
		t.Fatal("lost exited members")
	}
	checkEmptyQualification(t, f, "empty.qualification.json")
	var base chainsnapshot.Base
	if err := base.CaptureNative(*f.n.native); err != nil {
		t.Fatal(err)
	}
	restored, err := base.NativeState(f.n.image, f.n.source.parentRoot, parent.ConsensusRoot, protocol.OutboxCheckpoint{})
	if err != nil || len(restored.Registered) != 0 || len(restored.Members) != 0 {
		t.Fatal(err)
	}
}

func TestJailExpiryOpen(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	key, err := crypto.ToECDSA(common.Hash{31: 4}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	hub := f.n.frozen.Hub
	f.normal(f.tx(3, crypto.PubkeyToAddress(key.PublicKey), 40000000, ""), f.tx(4, hub, 0, "setParameters", uint64(3), [5]uint64{1, 600, 5}))
	f.outcome(protocol.NoReveal, 1, f.other)
	deadline := f.n.native.Members[1].JailUntil
	f.normal(f.tx(3, hub, 0, "request", protocol.Exit, uint64(0), common.Address{}, uint64(0)), f.tx(4, hub, 0, "authorizeSequencer", uint64(1), false), f.tx(4, hub, 0, "setParameters", uint64(3), [5]uint64{1, 1, 5}))
	parent := f.n.Head()
	if requestAt(t, f.n.native, 3).Status != state.Rejected || len(f.n.native.ActiveSequencerIndices(deadline-1)) != 0 || f.n.native.Members[1].JailUntil != deadline || f.clock.Now() >= deadline {
		t.Fatal("revoked or changed jail of last recoverable member")
	}
	f.clock = testClock(deadline - 1)
	if built := f.selfBuild(); built.BuildContext().OpenTime != deadline-1 || built.BuildContext().Parent != parent {
		t.Fatal("incorrect jailed production")
	}
	parent = f.n.Head()
	f.clock = testClock(deadline)
	f.outcome(protocol.Normal, 1, f.other)
	record, err := protocol.DecodeRecord(f.steps[4].Record)
	if err != nil || record.Open.OpenTime != deadline || record.Open.Parent != parent || record.Open.Attempt != 1 || f.n.native.Members[1].JailUntil != deadline {
		t.Fatal("signed auction at jail expiry", err)
	}
}

func TestCreationMinBond(t *testing.T) {
	t.Parallel()
	img, manifest := auctionGenesis(t, 2)
	f := newRequestHistory(t, img)
	f.Manifest = manifest
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	tip := big.NewInt(17)
	txs := [][]byte{f.tx(3, manifest.HubOwner, 40000000, "")}
	for i, bond := range []uint64{99, 100, 101, 101} {
		payer, err := crypto.ToECDSA(common.Hash{31: byte(40 + i)}.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		operator, err := crypto.ToECDSA(common.Hash{31: byte(9 + i)}.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		owner := crypto.PubkeyToAddress(payer.PublicKey)
		value := new(big.Int).Add(f.keyRevealCharge(), tip)
		value.Add(value, new(big.Int).SetUint64(bond*params.GWei))
		txs = append(txs, f.tx(3, owner, 20000000+bond, ""),
			f.tx(4, hub, 0, "authorizeSequencerCreation", owner),
			f.txWei(byte(40+i), hub, value, "createSequencer", owner, owner, f.keyID(testkeys.PublicKey(operator)), bond, tip))
	}
	f.normal(txs...)
	for i, want := range []uint8{state.Rejected, state.PendingKey, state.PendingKey, state.PendingKey} {
		if got := requestAt(t, f.replica.native, uint64(i+1)); got.Status != want {
			t.Fatal(i, got)
		}
	}
	reveals := f.creationReveals(2, 3)
	f.withReveals(reveals[:2], f.tx(4, hub, 0, "setParameters", uint64(2), [5]uint64{102, 200, 1, 1000, 2000}))
	for _, i := range []uint64{2, 3} {
		m := f.n.native.Members[i]
		if m.ActiveGwei != 98+i || m.BidBalanceGwei != 0 || f.n.native.ValidateBid(i, 0) == nil || !f.n.native.IsRegistered(i) {
			t.Fatal("creation or new threshold", i, m)
		}
	}
	f.withReveals(reveals[2:])
	if f.n.native.LastSequencerIndex != 3 || f.n.native.MinBond != 102 || requestAt(t, f.replica.native, 4).Status != state.Rejected {
		t.Fatal("creation ignored higher threshold")
	}
	db := f.el()
	for _, seq := range []uint64{1, 4} {
		deposit, err := execution.ReadDeposit(db, escrow, seq)
		if err != nil || deposit.Status != execution.DepositRefundable {
			t.Fatal(seq, deposit, err)
		}
		want := uint8(execution.KeyRevealFeeRefundable)
		if seq == 4 {
			want = execution.KeyRevealFeeSettled
		}
		fee, err := execution.ReadKeyRevealFee(db, escrow, seq)
		if err != nil || fee.Status != want || fee.TipWei.Uint64() != 17 {
			t.Fatal(seq, fee, err)
		}
	}
	if db.GetBalance(escrow).CmpUint64(200*params.GWei+17) != 0 {
		t.Fatal("creation liability")
	}
}

func checkEmptyQualification(t *testing.T, f *requestHistory, name string) {
	t.Helper()
	q, err := f.n.native.QualificationInterval(f.clock.Now())
	if err != nil || len(q.Public.Active) != 0 || q.Public.PreRoot != q.Public.PostRoot {
		t.Fatal(err)
	}
	data := mustResourceJSON(t, q)
	if dir := os.Getenv("METIS_COMBINED_EXPORT"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	} else if want, err := os.ReadFile(filepath.Join("../spec/testvectors/origin-queue-minbond", name)); err != nil || !bytes.Equal(want, data) {
		t.Fatal("empty registration proof", err)
	}
}
