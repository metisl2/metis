package execution

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/gasestimator"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/ethereum/go-ethereum/params"
)

// Call simulates a read against a disposable state at the selected header.
func (n Chain) Call(ctx context.Context, h *types.Header, db *state.StateDB, msg *core.Message) (*core.ExecutionResult, error) {
	return n.simulate(ctx, h, db, msg.SkipExecutionGasCapCheck(), nil)
}

// TraceCall simulates a message using the same execution rules as Call.
func (n Chain) TraceCall(ctx context.Context, h *types.Header, db *state.StateDB, msg *core.Message, hooks *tracing.Hooks) error {
	_, err := n.simulate(ctx, h, db, msg.SkipExecutionGasCapCheck(), hooks)
	return err
}

func (n Chain) simulate(ctx context.Context, h *types.Header, db *state.StateDB, msg *core.Message, hooks *tracing.Hooks) (*core.ExecutionResult, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if err := validateBlockEnvironment(h); err != nil {
		return nil, err
	}
	block := core.NewEVMBlockContext(h, n, &h.Coinbase)
	missingBlockHash := trackMissingBlockHash(&block, n.GenesisHeight())
	if msg.GasPrice.IsZero() {
		block.BaseFee = new(big.Int)
	}
	var vmState vm.StateDB = db
	if hooks != nil {
		vmState = state.NewHookedState(db, hooks)
	}
	evm := vm.NewEVM(block, vmState, n.Config(), vm.Config{NoBaseFee: true, Tracer: hooks})
	defer evm.Release()
	defer context.AfterFunc(ctx, evm.Cancel)()
	if hooks != nil && hooks.OnTxStart != nil {
		db.SetTxContext(common.Hash{}, 0, 1)
		// The built-in call tracer needs the gas limit of the simulated envelope.
		hooks.OnTxStart(evm.GetVMContext(), types.NewTx(&types.LegacyTx{Gas: msg.GasLimit}), msg.From)
	}
	res, err := core.ApplyMessage(evm, msg.SkipNonceCheck().SkipEOACheck().SkipGasLimitCapCheck(), core.NewGasPool(h.GasLimit))
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if db.Error() != nil {
		return nil, db.Error()
	}
	if lookupErr := missingBlockHash(); lookupErr != nil {
		return nil, lookupErr
	}
	if err == nil && hooks.HasTxEndHook() {
		hooks.EmitTxEnd(&types.Receipt{GasUsed: res.UsedGas}, res.GasUsage, nil)
	}
	return res, err
}

// CreateAccessList accumulates accessed addresses and slots until warming the
// previous set no longer changes the accesses made by the simulated message.
func (n Chain) CreateAccessList(ctx context.Context, h *types.Header, db *state.StateDB, msg *core.Message, nonce *uint64) (types.AccessList, *core.ExecutionResult, error) {
	excluded := n.accessListExclusions(h, db, msg, nonce)
	if err := db.Error(); err != nil {
		return nil, nil, err
	}
	previous := logger.NewAccessListTracer(msg.AccessList, excluded)
	for {
		if err := context.Cause(ctx); err != nil {
			return nil, nil, err
		}
		msg.AccessList = previous.AccessList()
		current := logger.NewAccessListTracer(msg.AccessList, excluded)
		hooks := current.Hooks()
		hooks.OnOpcodeV2 = func(pc uint64, op byte, gas tracing.Gas, cost tracing.OpCost, scope tracing.OpContext, data []byte, depth int, err error) {
			if ctx.Err() == nil {
				current.OnOpcode(pc, op, gas, cost, scope, data, depth, err)
			}
		}
		res, err := n.simulate(ctx, h, db.Copy(), msg, hooks)
		if err != nil {
			return nil, nil, err
		}
		if current.Equal(previous) {
			return msg.AccessList, res, nil
		}
		previous = current
	}
}

func (n Chain) accessListExclusions(h *types.Header, db *state.StateDB, msg *core.Message, nonce *uint64) map[common.Address]struct{} {
	var to common.Address
	if msg.To != nil {
		to = *msg.To
	} else {
		if nonce == nil {
			nonce = new(db.GetNonce(msg.From))
		}
		to = crypto.CreateAddress(msg.From, *nonce)
	}
	excluded := map[common.Address]struct{}{msg.From: {}, to: {}}
	config := n.Config()
	rules := config.Rules(h.Number, h.Difficulty.Sign() == 0, h.Time)
	for _, address := range vm.ActivePrecompiles(rules) {
		excluded[address] = struct{}{}
	}
	for _, auth := range msg.SetCodeAuthorizations {
		if (!auth.ChainID.IsZero() && auth.ChainID.CmpBig(config.ChainID) != 0) || auth.Nonce+1 < auth.Nonce {
			continue
		}
		if authority, err := auth.Authority(); err == nil {
			excluded[authority] = struct{}{}
		}
	}
	return excluded
}

func (n Chain) EstimateGas(ctx context.Context, h *types.Header, db *state.StateDB, msg *core.Message, admission uint64) (uint64, []byte, error) {
	if err := validateBlockEnvironment(h); err != nil {
		return 0, nil, err
	}
	// Match geth's standard eth_estimateGas search tolerance.
	const estimateGasErrorRatio = 0.015
	opts := gasestimator.Options{Config: n.Config(), Chain: n, Header: h, State: db, ErrorRatio: estimateGasErrorRatio}
	limit := min(h.GasLimit, admission, params.MaxTxTotalGas)
	gas, revert, err := gasestimator.Estimate(ctx, msg.SkipNonceCheck().SkipEOACheck(), &opts, limit)
	if err == nil && gas > limit {
		return 0, nil, core.ErrGasLimitReached
	}
	return gas, revert, err
}
