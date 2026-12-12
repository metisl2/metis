package chainview

import (
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestOperationsVaultReceipts(t *testing.T) {
	hash := func(n int64) common.Hash { return common.BigToHash(big.NewInt(n)) }
	d := bridge.SourceDomain{SourceChainId: big.NewInt(1), TargetChainId: big.NewInt(3), SourceNetworkInstanceId: hash(2), TargetNetworkInstanceId: hash(4), OutboxInstanceId: hash(5), MessageVersion: 1, CommitmentVersion: 1, Direction: bridge.MetisToEthereum}
	outbox := genesis.OutboxAddress()
	dataType, err := abi.NewType("bytes", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var logs []*types.Log
	for _, kind := range []string{"generic", "asset"} {
		raw, err := os.ReadFile("../spec/testvectors/bridge/" + kind + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var vectors []struct {
			Canonical               hexutil.Bytes
			MessageID, SourceDomain common.Hash
		}
		if err = json.Unmarshal(raw, &vectors); err != nil {
			t.Fatal(err)
		}
		v := vectors[1]
		nonce, amount := hash(7), hash(10)
		if kind == "asset" {
			// A second append at the next nonce, with a new fee version and zero price.
			nonce, amount = hash(8), hash(0)
			copy(v.Canonical[64:96], nonce[:])
			copy(v.Canonical[160:192], hash(10).Bytes())
			copy(v.Canonical[192:224], amount[:])
			_, ids, err := bridge.DecodeAppended(d, v.Canonical)
			if err != nil {
				t.Fatal(err)
			}
			v.MessageID = ids.MessageID
		}
		data, err := (abi.Arguments{{Type: dataType}}).Pack([]byte(v.Canonical))
		if err != nil {
			t.Fatal(err)
		}
		logs = append(logs, &types.Log{Address: outbox, Topics: []common.Hash{bridgeFeeCollected, v.MessageID}, Data: amount.Bytes()}, &types.Log{Address: outbox, Topics: []common.Hash{bridge.MessageAppendedID, v.MessageID, v.SourceDomain, nonce}, Data: data})
	}
	wrongID := *logs[0]
	wrongID.Topics = []common.Hash{bridgeFeeCollected, logs[2].Topics[1]}
	wrongAmount := *logs[0]
	wrongAmount.Data = hash(9).Bytes()
	forged := *logs[0]
	forged.Address = common.Address{1}
	_, vault := genesis.FeeVaultAddresses()
	for _, tc := range []struct {
		name            string
		events          []*types.Log
		failed, invalid bool
		want            int64
	}{
		{"generic and zero fee asset", logs, false, false, 10},
		{"reverted", logs, true, false, 0},
		{"other emitter", []*types.Log{&forged}, false, false, 0},
		{"wrong price", []*types.Log{&wrongAmount, logs[1]}, false, true, 0},
		{"wrong id", []*types.Log{&wrongID, logs[1]}, false, true, 0},
		{"missing fee", logs[1:2], false, true, 0},
		{"missing append", logs[:1], false, true, 0},
		{"duplicate fee", append([]*types.Log{logs[0]}, logs...), false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &types.Receipt{Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: 21000, Logs: tc.events}
			if tc.failed {
				r.Status = types.ReceiptStatusFailed
			}
			h := &types.Header{BaseFee: big.NewInt(2), Coinbase: vault}
			tx := types.NewTx(&types.LegacyTx{GasPrice: big.NewInt(5)})
			var flows execution.VaultFlows
			err := classifyVaultReceipts(d, true, &flows, h, types.Transactions{tx}, types.Receipts{r}, 7)
			if (err != nil) != tc.invalid {
				t.Fatalf("classification: %v", err)
			}
			f := &flows.OperationsVault
			if !tc.invalid && (f.BridgeFees.Cmp(big.NewInt(tc.want)) != 0 || f.DAFeeWei.Cmp(big.NewInt(896)) != 0 || f.Tips.Cmp(big.NewInt(63000)) != 0) {
				t.Fatalf("unexpected payments %+v", f)
			}
		})
	}
}
