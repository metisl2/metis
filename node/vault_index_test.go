package node

import (
	"bytes"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

func TestTreasuryFlowCategories(t *testing.T) {
	t.Parallel()

	f := newRequestNodes(t, testgenesis.Approved(t))
	treasury, vault := f.n.frozen.Treasury, f.n.frozen.OperationsVault
	owner, err := crypto.ToECDSA(common.LeftPadBytes([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(owner.PublicKey), 50_000_000, ""), f.tx(3, treasury, 20, ""),
		f.tx(3, f.n.frozen.Hub, 0, "withdrawBond", uint64(0), vault, uint64(7)))
	f.normal(f.tx(3, f.n.frozen.Hub, 0, "configurePayout", uint64(0), treasury))
	fund := append(crypto.Keccak256([]byte("fundRewardPool(uint64)"))[:4], common.BigToHash(big.NewInt(3)).Bytes()...)
	withdraw := append(crypto.Keccak256([]byte("withdraw(address,uint256)"))[:4], common.BytesToHash(vault[:]).Bytes()...)
	withdraw = append(withdraw, common.BigToHash(big.NewInt(321)).Bytes()...)
	f.clock += 5
	f.block(consensus.Offer{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 1, Transactions: [][]byte{
		f.signedTx(5, treasury, 0, fund), f.signedTx(5, treasury, 0, withdraw), f.signedTx(3, treasury, 0, withdraw),
	}}})
	h := f.replica.CurrentHeader()
	flows, err := f.replica.InstalledView().VaultFlows(h)
	if err != nil {
		t.Fatal(err)
	}
	if flows.Treasury.RewardDeposits.Cmp(big.NewInt(3*params.GWei)) != 0 || flows.Treasury.Withdrawals.Cmp(big.NewInt(321)) != 0 || flows.OperationsVault.ExternalIn.Cmp(big.NewInt(321)) != 0 ||
		flows.Treasury.RolePayments.Cmp(big.NewInt(params.GWei)) != 0 || flows.Treasury.ExternalIn.Sign() != 0 || requestAt(t, f.replica.native, 3).Status != state.Accepted {
		t.Fatalf("wrong treasury gross flows: %+v", flows)
	}
	receipts, _, err := f.replica.ExecutionChain().BlockReceipts(h)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 3 || receipts[0].Status != 1 || receipts[1].Status != 1 || receipts[2].Status != 0 {
		t.Fatal("unexpected treasury call outcomes")
	}
	charged := receipts[2].CumulativeGasUsed
	if h.Coinbase != treasury || flows.Treasury.Tips.Cmp(new(big.Int).SetUint64(charged)) != 0 {
		t.Fatalf("1 wei tip per charged gas: %s vs %d", &flows.Treasury.Tips, charged)
	}
	f.normal()
	// Empty NORMALs have no historical transaction price row. Rebuild its withdrawal from EL.
	if err := f.replica.cl.Delete(storage.VaultFlowKey(f.replica.CurrentHeader().Hash())); err != nil {
		t.Fatal(err)
	}
	paid, err := f.replica.InstalledView().VaultFlows(f.replica.CurrentHeader())
	if err != nil {
		t.Fatal(err)
	}
	if has, err := f.replica.cl.Has(storage.VaultFlowKey(f.replica.CurrentHeader().Hash())); err != nil || has {
		t.Fatalf("vault query persisted a derived row: %t, %v", has, err)
	}
	if paid.OperationsVault.RolePayments.Cmp(big.NewInt(7*params.GWei)) != 0 || paid.OperationsVault.ExternalIn.Sign() != 0 || requestAt(t, f.replica.native, 1).Status != state.Paid {
		t.Fatal("principal payment into vault misclassified", paid)
	}
	// Read both authorities at each historical hash after the handover is complete.
	nominee := fixtureAddress(f.other)
	nominate := append(crypto.Keccak256([]byte("transferOwnership(address)"))[:4], common.BytesToHash(nominee[:]).Bytes()...)
	f.normal(f.signedTx(5, treasury, 0, nominate))
	proposed := f.n.head.ExecutionHash
	f.normal(f.signedTx(3, treasury, 0, crypto.Keccak256([]byte("acceptOwnership()"))[:4]))
	client := f.rpcClient()
	defer client.Close()
	for _, row := range []struct {
		hash           common.Hash
		owner, pending common.Address
	}{
		{h.Hash(), crypto.PubkeyToAddress(owner.PublicKey), common.Address{}},
		{proposed, crypto.PubkeyToAddress(owner.PublicKey), nominee},
		{f.n.head.ExecutionHash, nominee, common.Address{}},
	} {
		var v metisrpc.FeeVaults
		if err := client.Call(&v, "metis_getFeeVaults", gethrpc.BlockNumberOrHashWithHash(row.hash, true)); err != nil {
			t.Fatal(err)
		}
		if v.BlockHash != row.hash || v.TreasuryOwner != row.owner || v.TreasuryPendingOwner != row.pending || v.OperationsVaultOwner == row.owner || v.OperationsVaultPendingOwner != (common.Address{}) {
			t.Fatal("historical vault authorities", v)
		}
	}
	// An observed Accepted above local installation cannot authenticate this block.
	head := f.replica.Head()
	previous, err := f.replica.Records().InstalledHeadAt(head.H - 1)
	if err != nil {
		t.Fatal(err)
	}
	future := protocol.Head{H: head.H + 1}
	view := protocol.SettlementFacts{
		Genesis: f.replica.image.Commitments.GenesisBlockID, Network: f.replica.image.NetworkInstanceID(),
		Instance: common.Hash{1}, CanonicalView: common.Hash{2}, SafeView: common.Hash{3},
		Safe: new(previous.BlockAnchor()), SafeID: common.Hash{5}, Accepted: new(future.BlockAnchor()), AcceptedID: common.Hash{4},
	}
	if err := f.replica.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		tag  string
		hash common.Hash
		safe bool
	}{
		{"latest", head.ExecutionHash, false}, {"safe", previous.ExecutionHash, true},
	} {
		var v metisrpc.FeeVaults
		if err := client.Call(&v, "metis_getFeeVaults", tc.tag); err != nil {
			t.Fatal(err)
		}
		if v.BlockHash != tc.hash || v.Safe != tc.safe || v.Finalized || v.Accepted {
			t.Fatalf("vault coverage at %s: %+v", tc.tag, v)
		}
	}

}

func TestValidatorPenaltySettlement(t *testing.T) {
	t.Parallel()
	img, _ := auctionGenesis(t, 2)
	f := newRequestNodes(t, img)
	treasury := f.n.frozen.Treasury
	initial := f.el().GetBalance(treasury).ToBig()
	f.outcome(protocol.NoReveal, 0, f.seq)
	f.outcome(protocol.InvalidPayload, 1, f.other)
	if f.n.native.Custody.PendingPenaltyGwei != 3 || f.el().GetBalance(treasury).ToBig().Cmp(initial) != 0 {
		t.Fatal("wrong deferred penalty")
	}
	// Init code returns the observed Treasury balance as 32 bytes of runtime code.
	code := append([]byte{0x73}, treasury.Bytes()...)
	code = append(code, 0x31, 0x5f, 0x52, 0x60, 0x20, 0x5f, 0xf3)
	raw := f.resourceTx(0, 8_000_000, nil, code)
	f.selfBuild(raw)
	expected := new(big.Int).Add(initial, big.NewInt(3*params.GWei))
	h := f.replica.CurrentHeader()
	receipts, txs, err := f.replica.ExecutionChain().BlockReceipts(h)
	if err != nil || len(receipts) != 1 || receipts[0].Status != 1 {
		t.Fatal("expected one successful contract creation", err)
	}
	addr := receipts[0].ContractAddress
	got := new(big.Int).SetBytes(f.el().GetCode(addr))
	t.Log("before", initial, "expected", expected, "first transaction saw", got)
	if got.Cmp(expected) != 0 {
		t.Fatal("incorrect settlement before first transaction")
	}
	v := f.replica.InstalledView()
	row := storage.VaultFlowKey(h.Hash())
	if ok, err := f.replica.cl.Has(row); err != nil || !ok {
		t.Fatal("missing cache", err)
	}
	a, err := v.VaultFlows(h)
	if err != nil {
		t.Fatal(err)
	}
	if a.Treasury.Penalties.Cmp(big.NewInt(3*params.GWei)) != 0 {
		t.Fatal("classification", a)
	}
	if err := f.replica.cl.Delete(row); err != nil {
		t.Fatal(err)
	}
	b, err := v.VaultFlows(h)
	if err != nil {
		t.Fatal(err)
	}
	x, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	y, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(x, y) {
		t.Fatalf("cached=%s rebuilt=%s", x, y)
	}
	if ok, err := f.replica.cl.Has(row); err != nil || ok {
		t.Fatal("unexpected cache write", err)
	}
	var observed *big.Int
	err = v.TraceTransaction(t.Context(), txs[0].Hash(), &tracing.Hooks{OnTxStart: func(ctx *tracing.VMContext, _ *types.Transaction, _ common.Address) {
		observed = ctx.StateDB.GetBalance(treasury).ToBig()
	}})
	if err != nil || observed == nil || observed.Cmp(expected) != 0 {
		t.Fatal("trace differs", observed, err)
	}
	t.Log("cache and rebuild identical, penalty", a.Treasury.Penalties.String(), "trace", observed)
}
