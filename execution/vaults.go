package execution

import (
	"encoding/json"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// VaultFlow records gross amounts in wei over one canonical execution block.
type VaultFlow struct {
	Opening, Closing, Fees, Tips, Penalties, RolePayments, ExternalIn, Withdrawals, RewardDeposits big.Int
	DAFeeWei, BridgeFees, KeyRevealFees, KeyRevealTips                                             big.Int
}
type VaultFlows struct{ Treasury, OperationsVault VaultFlow }

func (f *VaultFlow) quantities() map[string]*hexutil.Big {
	return map[string]*hexutil.Big{
		"Opening":        (*hexutil.Big)(&f.Opening),
		"Closing":        (*hexutil.Big)(&f.Closing),
		"Fees":           (*hexutil.Big)(&f.Fees),
		"Tips":           (*hexutil.Big)(&f.Tips),
		"Penalties":      (*hexutil.Big)(&f.Penalties),
		"RolePayments":   (*hexutil.Big)(&f.RolePayments),
		"ExternalIn":     (*hexutil.Big)(&f.ExternalIn),
		"Withdrawals":    (*hexutil.Big)(&f.Withdrawals),
		"RewardDeposits": (*hexutil.Big)(&f.RewardDeposits),
		"DAFeeWei":       (*hexutil.Big)(&f.DAFeeWei),
		"BridgeFees":     (*hexutil.Big)(&f.BridgeFees),
		"KeyRevealFees":  (*hexutil.Big)(&f.KeyRevealFees),
		"KeyRevealTips":  (*hexutil.Big)(&f.KeyRevealTips),
	}
}

// MarshalJSON uses lossless Ethereum quantities even for balances above 2^53 wei.
func (f VaultFlow) MarshalJSON() ([]byte, error) {
	return json.Marshal(f.quantities())
}

func (f *VaultFlow) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	var decoded VaultFlow
	for key, value := range decoded.quantities() {
		if err := value.UnmarshalJSON(fields[key]); err != nil {
			return fmt.Errorf("vault %s: %w", key, err)
		}
	}
	*f = decoded
	return nil
}
