package execution

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/rlp"
)

func TestVaultFlowQuantities(t *testing.T) {
	var source VaultFlow
	source.Fees.Lsh(big.NewInt(1), 180)
	source.DAFeeWei.Lsh(big.NewInt(1), 128)
	source.BridgeFees.Lsh(big.NewInt(1), 220)
	sameFees := func(f *VaultFlow) bool {
		return f.Fees.Cmp(&source.Fees) == 0 && f.DAFeeWei.Cmp(&source.DAFeeWei) == 0 && f.BridgeFees.Cmp(&source.BridgeFees) == 0
	}
	stored, err := rlp.EncodeToBytes(&VaultFlows{OperationsVault: source})
	if err != nil {
		t.Fatal(err)
	}
	var restored VaultFlows
	if err = rlp.DecodeBytes(stored, &restored); err != nil || !sameFees(&restored.OperationsVault) {
		t.Fatalf("stored fees: %+v %v", restored, err)
	}
	wire, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	var flow VaultFlow
	if err := json.Unmarshal(wire, &flow); err != nil || !sameFees(&flow) {
		t.Fatalf("fee round trip: %s %v", &flow.Fees, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(wire, &fields); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []json.RawMessage{nil, []byte("null"), []byte(`"0x00"`)} {
		if bad == nil {
			delete(fields, "Fees")
		} else {
			fields["Fees"] = bad
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &flow); err == nil || !sameFees(&flow) {
			t.Fatalf("invalid fees %s accepted or replaced prior value", bad)
		}
	}
}
