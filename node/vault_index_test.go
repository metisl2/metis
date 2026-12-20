package node

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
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
		f.tx(3, f.n.frozen.Hub, 0, "request", protocol.WithdrawPrincipal, uint64(0), vault, uint64(7)))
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
	view := protocol.SettlementView{
		Genesis: f.replica.image.Commitments.GenesisBlockID, Network: f.replica.image.NetworkInstanceID(),
		Instance: common.Hash{1}, CanonicalView: common.Hash{2}, SafeView: common.Hash{3},
		Safe: &previous, SafeID: common.Hash{5}, Accepted: &future, AcceptedID: common.Hash{4},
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
