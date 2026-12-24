package bridgeview

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
)

// EstimatedDA checks the NORMAL estimate that applies to the exact typed transaction, including
// approval calls. The execution budget already includes the full gas cap.
func EstimatedDA(head protocol.Head, version protocol.ProtocolVersion, tx *types.Transaction, units uint64, q metisrpc.FeeEstimate) (*big.Int, error) {
	if q.Parent != head.BlockID || uint64(q.Height) != head.H+1 || uint64(q.ProtocolVersion) != uint64(version) {
		return nil, errors.New("fee simulation used a different parent or protocol version")
	}
	if q.ExecutionTime == 0 || uint64(q.Gas) > tx.Gas() || q.ExecutionBudget == nil || q.Required == nil || q.Total == nil || q.DAFee == nil {
		return nil, errors.New("incomplete NORMAL fee estimate")
	}
	if uint64(q.EstimatedOpenTime) < head.Time || q.ExecutionTime < q.EstimatedOpenTime || q.ExecutionTime-q.EstimatedOpenTime > 1 || q.Coinbase == (common.Address{}) || q.ProductionSource != "auction" && q.ProductionSource != "validator" {
		return nil, errors.New("invalid production context for fee simulation")
	}

	fee := execution.DAFee(units, uint64(q.DAGasPrice))
	required := new(big.Int).Add(tx.Cost(), fee)
	budget := new(big.Int).Sub(tx.Cost(), tx.Value())
	if uint64(q.DAGasUsed) != units || fee.Cmp(q.DAFee.ToInt()) != 0 || budget.Cmp(q.ExecutionBudget.ToInt()) != 0 || required.Cmp(q.Required.ToInt()) != 0 || q.Total.ToInt().Cmp(fee) < 0 || q.Total.ToInt().Cmp(new(big.Int).Add(budget, fee)) > 0 {
		return nil, errors.New("inconsistent execution or DA budget")
	}
	return fee, nil
}
