package chainview

import (
	"bytes"
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestOperationsVaultReceipts(t *testing.T) {
	hash := func(n int64) common.Hash { return common.BigToHash(big.NewInt(n)) }
	d := bridge.SourceDomain{SourceChainId: big.NewInt(3), SourceNetworkInstanceId: hash(4), TargetChainId: big.NewInt(1), TargetNetworkInstanceId: hash(2), OutboxInstanceId: hash(6), BridgeVersion: 1, Direction: bridge.MetisToEthereum}
	outbox := genesis.OutboxAddress()

	var logs []*types.Log
	for _, kind := range []string{"generic", "asset"} {
		raw, err := os.ReadFile("../spec/testvectors/bridge/" + kind + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var vectors []struct {
			Canonical hexutil.Bytes
			Event     struct {
				Topics []common.Hash
				Data   hexutil.Bytes
			}
		}
		if err = json.Unmarshal(raw, &vectors); err != nil {
			t.Fatal(err)
		}
		v := vectors[1]
		if kind == "asset" {
			e := &v.Event
			_, c, err := bridge.DecodeAppended(d, 8, v.Canonical)
			if err != nil {
				t.Fatal(err)
			}
			e.Topics[1], e.Topics[2] = c.MessageID, hash(8)
			copy(e.Data[64:96], hash(10).Bytes())
			clear(e.Data[96:128])
		}
		logs = append(logs, &types.Log{Address: outbox, Topics: v.Event.Topics, Data: v.Event.Data})
	}
	wrongID := *logs[0]
	wrongID.Topics = append([]common.Hash(nil), logs[0].Topics...)
	wrongID.Topics[1] = logs[1].Topics[1]
	wrongVersion := *logs[0]
	wrongVersion.Data = bytes.Clone(logs[0].Data)
	clear(wrongVersion.Data[64:96])
	missingAmount := *logs[0]
	missingAmount.Data = logs[0].Data[:96]
	extra := *logs[0]
	extra.Data = append(bytes.Clone(logs[0].Data), make([]byte, 32)...)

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
		{"zero fee version", []*types.Log{&wrongVersion, logs[1]}, false, true, 0},
		{"wrong id", []*types.Log{&wrongID, logs[1]}, false, true, 0},
		{"missing amount", []*types.Log{&missingAmount}, false, true, 0},
		{"trailing data", []*types.Log{&extra}, false, true, 0},
		{"duplicate append", append([]*types.Log{logs[0]}, logs...), false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &types.Receipt{Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: 21000, Logs: tc.events}
			if tc.failed {
				r.Status = types.ReceiptStatusFailed
			}
			h := &types.Header{BaseFee: big.NewInt(2), Coinbase: vault}
			tx := types.NewTx(&types.LegacyTx{GasPrice: big.NewInt(5)})
			var flows execution.VaultFlows
			err := classifyVaultReceipts(d, true, &flows, h, types.Transactions{tx}, types.Receipts{r}, 7, 128)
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
