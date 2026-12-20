package execution

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/gasestimator"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// FeeRevert preserves the return data from the prospective NORMAL, whose
// Coinbase and pre-user state may differ from the latest execution block.
type FeeRevert struct{ Data []byte }

func (FeeRevert) Error() string { return vm.ErrExecutionReverted.Error() }
func (FeeRevert) Unwrap() error { return vm.ErrExecutionReverted }

type FeeEstimate struct {
	ProductionSource string
	Coinbase         common.Address
	Gas              uint64
	ExecutionBudget  *big.Int
	DAGasUsed        uint64
	DAGasPrice       uint64
	DAFee            *big.Int
	Total            *big.Int
	Required         *big.Int
}

// EstimateFees simulates the pre-user stage of the prospective NORMAL before
// reserving DA and estimating the signed envelope's execution cost.
func (n Chain) EstimateFees(ctx context.Context, parent, header *types.Header, frozen NormalContext, from common.Address, tx *types.Transaction) (*FeeEstimate, error) {
	admission := min(parent.GasLimit, header.GasLimit, params.MaxTxTotalGas)
	if tx.Gas() > admission {
		return nil, core.ErrGasLimitReached
	}
	db, err := n.StateAt(parent.Root, parent.Number, parent.Time)
	if err != nil {
		return nil, err
	}
	// The estimate starts from the selected installed execution root.
	frozen.OriginStorageRoot = db.GetStorageRoot(frozen.Origin)
	if err := db.Error(); err != nil {
		return nil, err
	}
	evm := vm.NewEVM(core.NewEVMBlockContext(header, n, &header.Coinbase), db, n.Config(), vm.Config{})
	defer evm.Release()
	candidate, err := BeginNormal(ctx, n, parent, header, db, evm, frozen)
	if err != nil {
		return nil, err
	}
	units, err := MeterDA(tx, candidate.daEnvelopeUnits)
	if err != nil {
		return nil, err
	}
	price := frozen.Price.Uint64()
	fee := DAFee(units, price)
	charge := uint256.MustFromBig(fee)
	if db.GetBalance(from).Lt(charge) {
		return nil, core.ErrInsufficientFunds
	}
	db.SubBalance(from, charge, tracing.BalanceChangeTransfer)
	db.AddBalance(frozen.OperationsVault, charge, tracing.BalanceChangeTransfer)
	gasPrice := EffectiveGasPrice(header.BaseFee, tx.GasFeeCap(), tx.GasTipCap())
	if tx.Value().BitLen() > 256 || tx.GasFeeCap().BitLen() > 256 || tx.GasTipCap().BitLen() > 256 || tx.GasFeeCap().Cmp(header.BaseFee) < 0 || tx.GasFeeCap().Cmp(tx.GasTipCap()) < 0 {
		return nil, errors.New("invalid execution fee cap")
	}
	msg := &core.Message{From: from, To: tx.To(), Value: uint256.MustFromBig(tx.Value()), GasLimit: tx.Gas(), GasFeeCap: uint256.MustFromBig(tx.GasFeeCap()), GasTipCap: uint256.MustFromBig(tx.GasTipCap()), GasPrice: uint256.MustFromBig(gasPrice), Data: tx.Data(), AccessList: tx.AccessList(), SetCodeAuthorizations: tx.SetCodeAuthorizations()}
	gas, revert, err := gasestimator.Estimate(ctx, msg.SkipNonceCheck(), &gasestimator.Options{Config: n.Config(), Chain: n, Header: header, State: db}, admission)
	if errors.Is(err, vm.ErrExecutionReverted) {
		return nil, FeeRevert{Data: revert}
	}
	if err != nil {
		return nil, err
	}
	if gas > admission {
		return nil, core.ErrGasLimitReached
	}
	limit := max(tx.Gas(), gas)
	budget := new(big.Int).Mul(new(big.Int).SetUint64(limit), tx.GasFeeCap())
	total := networkFee(gas, gasPrice, fee)
	required := new(big.Int).Add(tx.Value(), budget)
	required.Add(required, fee)
	return &FeeEstimate{
		Gas: gas, ExecutionBudget: budget, DAGasUsed: units, DAGasPrice: price,
		DAFee: fee, Total: total, Required: required,
	}, nil
}

func DAFee(units, price uint64) *big.Int {
	return new(big.Int).Mul(new(big.Int).SetUint64(units), new(big.Int).SetUint64(price))
}
func networkFee(gas uint64, price, daFee *big.Int) *big.Int {
	total := new(big.Int).Mul(new(big.Int).SetUint64(gas), price)
	return total.Add(total, daFee)
}
func EffectiveGasPrice(baseFee, feeCap, tipCap *big.Int) *big.Int {
	price := new(big.Int).Add(baseFee, tipCap)
	if price.Cmp(feeCap) > 0 {
		price.Set(feeCap)
	}
	return price
}
