package node

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/storage"
)

type feeHistory struct {
	hash       common.Hash
	height     uint64
	price      uint64
	vaultFlow  string
	rawReceipt string
	receipts   []feeHistoryReceipt
}

type feeHistoryReceipt struct {
	tx   common.Hash
	json string
}

// Use the physical row when injecting faults or inspecting unpublished writes.
func archivedDAPriceKey(hash common.Hash) []byte {
	return append([]byte("metis/da-price/"), hash[:]...)
}

func encodeFeeReceipt(t *testing.T, receipt *execution.TransactionReceipt) string {
	t.Helper()
	normalized := *receipt
	standard := *receipt.Receipt
	if len(standard.Logs) == 0 {
		standard.Logs = []*types.Log{}
	}
	normalized.Receipt = &standard
	raw, err := json.Marshal(normalized)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func captureFeeHistory(t *testing.T, n *Node, header *types.Header) feeHistory {
	t.Helper()
	if header == nil {
		t.Fatal("fee history fixture has no canonical header")
	}
	hash, height := header.Hash(), header.Number.Uint64()
	receipts, err := n.ExecutionChain().BlockFeeReceipts(t.Context(), header)
	if err != nil || len(receipts) == 0 {
		t.Fatalf("E%d %s requires a transaction-bearing block: %v", height, hash, err)
	}
	price, err := storage.NewExecution(n.el, n.cl).BlockDAPrice(hash)
	if err != nil {
		t.Fatal(err)
	}
	rawFlow, err := n.cl.Get(storage.VaultFlowKey(hash))
	if err != nil {
		t.Fatal("missing persisted vault flow", err)
	}
	rawReceipt := rawdb.ReadReceiptsRLP(n.el, hash, height)
	if len(rawReceipt) == 0 {
		t.Fatal("missing persisted block receipts")
	}
	baseline := feeHistory{hash: hash, height: height, price: price, vaultFlow: string(rawFlow), rawReceipt: string(rawReceipt)}
	var fees big.Int
	for i, r := range receipts {
		if r.Receipt.BlockHash != hash || r.Receipt.BlockNumber.Uint64() != height || r.Receipt.TransactionIndex != uint(i) || r.DAGasPrice != price {
			t.Fatalf("E%d receipt %d has incorrect block, position, or DA price", height, i)
		}
		networkFee := new(big.Int).Mul(new(big.Int).SetUint64(r.Receipt.GasUsed), r.Receipt.EffectiveGasPrice)
		if networkFee.Add(networkFee, r.DAFee).Cmp(r.TotalNetworkFee) != 0 {
			t.Fatalf("E%d receipt %d has incorrect total network fee", height, i)
		}
		fees.Add(&fees, r.DAFee)
		baseline.receipts = append(baseline.receipts, feeHistoryReceipt{r.Receipt.TxHash, encodeFeeReceipt(t, r)})
	}
	if fees.Sign() <= 0 {
		t.Fatalf("E%d %s must charge a nonzero DA fee", height, hash)
	}
	flows := baseline.readVaultFlows(t, n, header)
	if flows.OperationsVault.DAFeeWei.Cmp(&fees) != 0 {
		t.Fatalf("E%d Operations Vault fees %s, want %s", height, &flows.OperationsVault.DAFeeWei, &fees)
	}
	for _, flow := range []*execution.VaultFlow{&flows.Treasury, &flows.OperationsVault} {
		closing := new(big.Int).Set(&flow.Opening)
		for _, in := range []*big.Int{&flow.Fees, &flow.DAFeeWei, &flow.KeyRevealFees, &flow.BridgeFees, &flow.KeyRevealTips, &flow.Tips, &flow.Penalties, &flow.RolePayments, &flow.ExternalIn} {
			closing.Add(closing, in)
		}
		closing.Sub(closing, &flow.Withdrawals).Sub(closing, &flow.RewardDeposits)
		if closing.Cmp(&flow.Closing) != 0 {
			t.Fatalf("E%d vault closing balance %s, want %s", height, &flow.Closing, closing)
		}
	}
	t.Logf("fee history E%d %s: %d receipts, DA price %d wei, DA fees %s wei", height, hash, len(receipts), price, &fees)
	return baseline
}

func (want feeHistory) assertIndexes(t *testing.T, cl ethdb.KeyValueReader) {
	t.Helper()
	price, err := storage.NewExecution(nil, cl).BlockDAPrice(want.hash)
	if err != nil || price != want.price {
		t.Fatalf("E%d persisted DA price %d, want %d: %v", want.height, price, want.price, err)
	}
	rawFlow, err := cl.Get(storage.VaultFlowKey(want.hash))
	if err != nil || string(rawFlow) != want.vaultFlow {
		t.Fatalf("E%d persisted vault flow changed: %v", want.height, err)
	}
}

func (want feeHistory) readVaultFlows(t *testing.T, n *Node, header *types.Header) *execution.VaultFlows {
	t.Helper()
	flows, err := n.InstalledView().VaultFlows(header)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := rlp.EncodeToBytes(flows)
	if err != nil || string(raw) != want.vaultFlow {
		t.Fatalf("E%d installed vault flow differs from baseline: %v", want.height, err)
	}
	return flows
}

func (want feeHistory) assertBlock(t *testing.T, n *Node) {
	t.Helper()
	header := n.GetHeaderByNumber(want.height)
	if header == nil || header.Hash() != want.hash {
		t.Fatalf("E%d lost canonical block %s", want.height, want.hash)
	}
	want.assertIndexes(t, n.cl)
	if string(rawdb.ReadReceiptsRLP(n.el, want.hash, want.height)) != want.rawReceipt {
		t.Fatalf("E%d persisted receipts changed", want.height)
	}
	receipts, err := n.ExecutionChain().BlockFeeReceipts(t.Context(), header)
	if err != nil || len(receipts) != len(want.receipts) {
		t.Fatalf("E%d has %d receipts, want %d: %v", want.height, len(receipts), len(want.receipts), err)
	}
	for i, receipt := range receipts {
		if got := encodeFeeReceipt(t, receipt); got != want.receipts[i].json {
			t.Fatalf("E%d receipt %d: got %s, want %s", want.height, i, got, want.receipts[i].json)
		}
	}
	want.readVaultFlows(t, n, header)
}

func (want feeHistory) assertTxLookup(t *testing.T, n *Node, indexed bool) {
	t.Helper()
	chain := n.ExecutionChain()
	for _, tx := range want.receipts {
		height := rawdb.ReadTxLookupEntry(n.el, tx.tx)
		if (height != nil) != indexed || indexed && *height != want.height {
			t.Fatalf("E%d transaction %s index entry, want present at this height %v: %v", want.height, tx.tx, indexed, height)
		}
		receipt, err := chain.TransactionReceipt(t.Context(), tx.tx)
		if err != nil || (receipt != nil) != indexed {
			t.Fatalf("E%d receipt %s, want lookup available %v: %v", want.height, tx.tx, indexed, err)
		}
		if indexed {
			if got := encodeFeeReceipt(t, receipt); got != tx.json {
				t.Fatalf("E%d receipt %s: got %s, want %s", want.height, tx.tx, got, tx.json)
			}
		}
	}
}
