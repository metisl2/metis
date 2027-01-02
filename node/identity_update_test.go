package node

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

func identityPaymentParent(t *testing.T) *requestHistory {
	t.Helper()
	image, manifest := auctionGenesis(t, protocol.MaxSequencers)
	f := newRequestHistory(t, image)
	f.Manifest = manifest
	hub := f.n.frozen.Hub
	// The first group retires after its last payment. The second group
	// creates nominations. All of their fees are funded from liquid METIS.
	var exits, principal, bids [][]byte
	for i := uint64(2); i < 18; i++ {
		owner := manifest.Sequencers[i].Owner
		payer := byte(100 + i)
		exits = append(exits, f.tx(3, owner, 20_000_000, ""), f.tx(payer, hub, 0, "exitSequencer", i))
		principal = append(principal, f.tx(payer, hub, 0, "withdrawBond", i, owner, uint64(200)))
		bids = append(bids, f.tx(payer, hub, 0, "withdrawBidBalance", i, owner, uint64(200)))
	}
	f.normal(exits...)
	if len(f.replica.native.Registered) != 48 {
		t.Fatal("expected 16 exits")
	}
	f.normal(principal...)
	f.clock += 5
	f.normal(bids...)
	f.clock += 5
	f.normal(f.creationTransactions(16, 200)...)
	meta := f.replica.native.Ledger.Meta
	if len(f.replica.native.Registered) != 48 || meta.Head != 16 || meta.Tail != 32 || len(f.steps[3].Withdrawals) != 16 {
		t.Fatal("final payments absent from parent FIFO", meta)
	}
	return f
}

func TestIdentityUpdateLimit(t *testing.T) {
	t.Parallel()
	f := identityPaymentParent(t)
	manifest, hub := f.Manifest, f.n.frozen.Hub
	var nominations [][]byte
	for i := uint64(18); i < 34; i++ {
		nominations = append(nominations, f.tx(3, manifest.Sequencers[i].Owner, 17_000_000, ""), f.tx(byte(100+i), hub, 0, "nominateOwner", i, manifest.LiquidRecipient))
	}
	f.withReveals(f.creationReveals(49, 16), nominations...)
	f.captureAccessList()
	ledger := f.replica.native
	if len(ledger.Registered) != 64 || ledger.LastSequencerIndex != 79 || ledger.ConsumedSequence != 80 || len(f.steps[4].Withdrawals) != 16 || ledger.Custody.UnpaidPrincipalGwei != 0 {
		t.Fatal("unexpected activation or payment result")
	}
	calls, err := f.replica.InstalledView().SystemCalls(t.Context(), 5)
	if err != nil {
		t.Fatal(err)
	}
	var syncs int
	for _, call := range calls.Calls {
		if call.To != hub || !bytes.HasPrefix(call.Input, []byte{0x96, 0xf3, 0x8f, 0x05}) {
			continue
		}
		syncs++
		if len(call.Input) != 7748 || binary.BigEndian.Uint64(call.Input[60:68]) != 48 || len(call.Output) != 0 {
			t.Fatal("invalid identity ABI")
		}
		for j := range uint64(48) {
			index := j + 2
			if j >= 32 {
				index = j + 32
			}
			word := call.Input[68+160*j:][:160]
			m, ok, err := ledger.MemberAt(index)
			if !ok || err != nil || binary.BigEndian.Uint64(word[24:32]) != index {
				t.Fatal("wrong order or member", index, err)
			}
			switch {
			case j < 16:
				if !m.Exited || !bytes.Equal(word[32:], make([]byte, 128)) {
					t.Fatal("missing identity deletion", index)
				}
			case j < 32:
				if common.BytesToAddress(word[108:128]) != manifest.LiquidRecipient || binary.BigEndian.Uint64(word[152:]) != 65+j-16 {
					t.Fatal("missing nomination", index)
				}
			default:
				if m.CreationHeight != 5 || common.BytesToAddress(word[44:64]) != common.Address(m.Owner) || m.ActiveGwei != 200 || m.BidBalanceGwei != 0 {
					t.Fatal("missing new member", index)
				}
			}
		}
		// Amsterdam spends the state reservoir first. State work above the
		// reservoir is charged to the independent execution budget.
		reservoir := int64(params.SystemMaxSStoresPerCall * params.StorageCreationSize * params.CostPerStateByte)
		spill := max(call.StateGas-reservoir, 0)
		remaining := 5_000_000 - int64(call.ExecutionGas) - spill
		if remaining <= 0 || call.StateGas != 2*reservoir {
			t.Fatal("wrong synchronization gas", call.ExecutionGas, call.StateGas)
		}
		t.Logf("sync execution=%d remaining=%d state=%d remaining=%d spill=%d witness=%d BAL=%d", call.ExecutionGas, remaining, call.StateGas, max(reservoir-call.StateGas, 0), spill, len(f.steps[4].Witness), len(f.steps[4].AccessList))
	}
	if syncs != 1 {
		t.Fatal("expected one synchronization", syncs)
	}
	if err := execution.AuditHub(f.el(), f.replica.frozen, ledger, 5, f.replica.CurrentHeader().Time); err != nil {
		t.Fatal(err)
	}
}

func TestRemovalWithQueuedTail(t *testing.T) {
	t.Parallel()
	f := newRequestNodes(t, testgenesis.Approved(t))
	normal := func(txs ...[]byte) {
		f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1, Transactions: txs}})
	}
	hub := f.n.frozen.Hub
	owner := common.Address(f.n.native.Members[0].Owner)
	normal(f.tx(3, hub, 0, "withdrawBond", uint64(0), owner, uint64(21000)))
	f.clock += 5
	normal(f.tx(3, hub, 0, "withdrawBidBalance", uint64(0), owner, uint64(20000)))
	f.clock += 5
	normal()
	normal()
	member := f.n.native.Members[0]
	if member.ActiveGwei != 0 || member.PendingGwei != 0 || member.BidBalanceGwei != 0 {
		t.Fatal("member still funded")
	}
	admin := common.BytesToAddress(f.el().GetState(hub, common.Hash{31: execution.HubOwnerSlot}).Bytes())
	txs := [][]byte{f.tx(3, admin, 80_000_000, "")}
	for range protocol.MaxRequestPrefix - 1 {
		txs = append(txs, f.tx(4, hub, 0, "proposeAuctionParameters", hubAuctionParameters{1000, 200, 100, 10000, 2000}))
	}
	txs = append(txs, f.tx(4, hub, 0, "forceRemoveSequencer", uint64(0)), f.tx(3, hub, 3, "topUp", uint64(0)))
	normal(txs...)
	db := f.el()
	member, ok, err := f.replica.native.MemberAt(0)
	if err != nil || !ok || !member.Exited || f.replica.native.ConsumedSequence != 18 {
		t.Fatal("exit did not settle in prefix", member, err)
	}
	if err := execution.AuditHub(db, f.replica.frozen, f.replica.native, 5, f.replica.CurrentHeader().Time); err != nil {
		t.Fatal(err)
	}
	if identity, last, err := execution.ReadHubIdentity(db, hub, 0); err != nil || identity.Owner != (common.Address{}) || last != 0 {
		t.Fatal("retired identity retained", err)
	}
	if held, err := execution.ReadDeposit(db, f.n.frozen.Escrow, 19); err != nil || held.Status != execution.DepositMemberPending {
		t.Fatal("missing queued lock", held, err)
	}
	before := db.GetBalance(owner).Uint64()
	normal()
	if f.el().GetBalance(owner).Uint64() != before+3*params.GWei || requestAt(t, f.replica.native, 19).Status != state.Rejected {
		t.Fatal("retired payer did not receive direct refund")
	}
	if err := execution.AuditHub(f.el(), f.replica.frozen, f.replica.native, 6, f.replica.CurrentHeader().Time); err != nil {
		t.Fatal(err)
	}
	normal(f.tx(3, f.n.frozen.Escrow, 0, "claimRefund", uint64(19)))
	receipts, _, err := f.replica.ExecutionChain().BlockReceipts(f.replica.CurrentHeader())
	if err != nil || len(receipts) != 1 || receipts[0].Status != 0 {
		t.Fatal("member deposit claimed after direct payment", err)
	}
}
