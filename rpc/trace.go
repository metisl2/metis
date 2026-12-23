package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native" // registers the geth call tracer
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/storage"
)

const (
	defaultTraceTimeout = 5 * time.Second // geth's default per-transaction trace timeout
	maxTraceTimeout     = 15 * time.Second
	maxTraceResultBytes = 16 << 20
	maxConcurrentTraces = 2
)

var (
	errTraceTooLarge = errors.New("trace result exceeds 16 MiB")
	errTraceTimeout  = errors.New("execution timeout")
)

type invalidParams string

func (e invalidParams) Error() string { return string(e) }
func (invalidParams) ErrorCode() int  { return -32602 }

type traceSlots chan struct{}

func (slots traceSlots) start(ctx context.Context, cfg *tracers.TraceConfig) (context.Context, context.CancelCauseFunc, func(), error) {
	timeout := defaultTraceTimeout
	if cfg != nil {
		if cfg.Config != nil && cfg.Overrides != nil {
			return nil, nil, nil, invalidParams("chain overrides are unsupported")
		}
		if cfg.Config != nil && cfg.Limit < 0 {
			return nil, nil, nil, invalidParams("invalid trace log limit")
		}
		if cfg.Tracer != nil && *cfg.Tracer != "callTracer" {
			return nil, nil, nil, invalidParams("unsupported transaction tracer")
		}
		if cfg.Timeout != nil {
			value, err := time.ParseDuration(*cfg.Timeout)
			if err != nil || value <= 0 || value > maxTraceTimeout {
				return nil, nil, nil, invalidParams("trace timeout must be positive and at most " + maxTraceTimeout.String())
			}
			timeout = value
		}
	}
	if err := context.Cause(ctx); err != nil {
		return nil, nil, nil, err
	}
	select {
	case slots <- struct{}{}:
	default:
		return nil, nil, nil, errors.New("trace or access list service busy")
	}
	deadline, cancel := context.WithTimeoutCause(ctx, timeout, errTraceTimeout)
	work, stop := context.WithCancelCause(deadline)
	return work, stop, func() {
		stop(nil)
		cancel()
		<-slots
	}, nil
}

type debugAPI struct {
	openState OpenState
	slots     traceSlots
}

type tracerFactory func(*tracers.Context, int) (*tracers.Tracer, error)

func newTracerFactory(ctx context.Context, cfg *tracers.TraceConfig, chain *params.ChainConfig, stop context.CancelCauseFunc) (tracerFactory, error) {
	if cfg == nil || cfg.Tracer == nil {
		conf := logger.Config{}
		if cfg != nil && cfg.Config != nil {
			conf = *cfg.Config
		}
		return func(_ *tracers.Context, remaining int) (*tracers.Tracer, error) {
			if remaining <= 0 {
				return nil, errTraceTooLarge
			}
			return newOpcodeTracer(ctx, conf, remaining, stop), nil
		}, nil
	}

	var options callTracerOptions
	if len(cfg.TracerConfig) != 0 {
		if err := json.Unmarshal(cfg.TracerConfig, &options); err != nil {
			return nil, invalidParams(err.Error())
		}
	}
	return func(tx *tracers.Context, remaining int) (*tracers.Tracer, error) {
		if remaining <= 0 {
			return nil, errTraceTooLarge
		}
		t, err := tracers.DefaultDirectory.New(*cfg.Tracer, tx, cfg.TracerConfig, chain)
		if err != nil {
			return nil, invalidParams(err.Error())
		}
		limitCallTracer(ctx, t, options, remaining, stop)
		return t, nil
	}, nil
}

func newOpcodeTracer(ctx context.Context, conf logger.Config, remaining int, stop context.CancelCauseFunc) *tracers.Tracer {
	serviceLimit := conf.Limit == 0 || conf.Limit >= remaining
	if serviceLimit {
		conf.Limit = remaining
	}
	l := logger.NewStructLogger(&conf)
	capturedMin := 0
	hooks := l.Hooks()
	hooks.OnOpcodeV2 = func(pc uint64, op byte, gas tracing.Gas, cost tracing.OpCost, scope tracing.OpContext, data []byte, depth int, err error) {
		if ctx.Err() != nil || !serviceLimit && capturedMin > conf.Limit {
			return
		}
		// Geth checks its cumulative limit before each step, then formats
		// the complete step. Preflight the two variable-sized byte fields.
		size := opcodeBytes(conf, scope, data)
		capturedMin += size
		if size > remaining || serviceLimit && capturedMin > remaining {
			stop(errTraceTooLarge)
			return
		}
		l.OnOpcode(pc, op, gas, cost, scope, data, depth, err)
	}
	hooks.OnExitV2 = func(depth int, output []byte, gasLeft tracing.Gas, usage tracing.FrameGasUsage, err error, reverted bool) {
		if depth != 0 || ctx.Err() != nil {
			return
		}
		if (err == nil || errors.Is(err, vm.ErrExecutionReverted)) && (len(output) > remaining/2 ||
			serviceLimit && capturedMin+2*len(output) > remaining) {
			stop(errTraceTooLarge)
			return
		}
		l.OnExit(depth, output, gasLeft, usage, err, reverted)
	}
	return &tracers.Tracer{Hooks: hooks, GetResult: l.GetResult}
}

// opcodeBytes is a lower bound on the legacy JSON size. Geth accounts for
// variable storage maps and value widths, while this check can stop capture
// before allocating a large memory or return-data snapshot.
func opcodeBytes(conf logger.Config, scope tracing.OpContext, data []byte) int {
	size := len(`{"pc":0,"op":"","gas":0,"gasCost":0,"depth":0}`)
	if conf.EnableMemory {
		const wordBytes = common.HashLength
		const jsonWordBytes = 2 + 2*wordBytes + len(`"",`)
		words := (len(scope.MemoryData()) + wordBytes - 1) / wordBytes
		size += words*jsonWordBytes - min(words, 1) // no trailing comma
	}
	if conf.EnableReturnData {
		size += 2 * len(data)
	}
	return size
}

type callTracerOptions struct{ OnlyTopCall, WithLog bool }

// limitCallTracer bounds copying in the native tracer before serialization.
func limitCallTracer(ctx context.Context, t *tracers.Tracer, options callTracerOptions, remaining int, stop context.CancelCauseFunc) {
	spend := func(size int) bool {
		if ctx.Err() != nil {
			return false
		}
		remaining -= size
		if remaining < 0 {
			stop(errTraceTooLarge)
			return false
		}
		return true
	}
	// These are the fixed JSON fields of a frame or log, excluding hex data.
	const addressBytes = 2 + 2*common.AddressLength
	const frameFields = len(`{"type":"","from":"","gas":"0x0","gasUsed":"0x0","input":"0x"}`) + addressBytes
	const logFields = len(`{"address":"","topics":[],"data":"0x","index":"0x0","position":"0x0"}`) + addressBytes
	enter, exit, log := t.OnEnterV2, t.OnExitV2, t.OnLog
	depth := 0
	t.OnEnterV2 = func(d int, op byte, from, to common.Address, input []byte, gas tracing.Gas, value *big.Int) {
		depth = d
		size := frameFields + 2*len(input)
		if options.OnlyTopCall && d > 0 {
			size = 0
		}
		if spend(size) {
			enter(d, op, from, to, input, gas, value)
		}
	}
	t.OnExitV2 = func(d int, output []byte, gasLeft tracing.Gas, usage tracing.FrameGasUsage, err error, reverted bool) {
		depth = max(0, d-1)
		size := 2 * len(output)
		if options.OnlyTopCall && d > 0 {
			size = 0
		}
		if spend(size) {
			exit(d, output, gasLeft, usage, err, reverted)
		}
	}
	t.OnLog = func(entry *types.Log) {
		if options.WithLog && (!options.OnlyTopCall || depth == 0) && spend(logFields+2*(len(entry.Data)+len(entry.Topics)*common.HashLength)) {
			log(entry)
		}
	}
}

func traceResult(ctx context.Context, tracer *tracers.Tracer, remaining int) (json.RawMessage, error) {
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	data, err := tracer.GetResult()
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if len(data) > remaining {
		return nil, errTraceTooLarge
	}
	return data, err
}

func (a *debugAPI) TraceTransaction(ctx context.Context, hash common.Hash, cfg *tracers.TraceConfig) (json.RawMessage, error) {
	ctx, stop, release, err := a.slots.start(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer release()
	node, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	factory, err := newTracerFactory(ctx, cfg, node.ExecutionChain().Config(), stop)
	if err != nil {
		return nil, err
	}
	trace, err := factory(&tracers.Context{TxHash: hash}, maxTraceResultBytes)
	if err != nil {
		return nil, err
	}
	if err := node.TraceTransaction(ctx, hash, trace.Hooks); err != nil {
		return nil, err
	}
	return traceResult(ctx, trace, maxTraceResultBytes)
}

type blockTraceResult struct {
	TxHash common.Hash     `json:"txHash"`
	Result json.RawMessage `json:"result"`
}

func (a *debugAPI) TraceBlockByNumber(ctx context.Context, num rpc.BlockNumber, cfg *tracers.TraceConfig) ([]blockTraceResult, error) {
	return a.traceBlock(ctx, rpc.BlockNumberOrHashWithNumber(num), cfg)
}

func (a *debugAPI) TraceBlockByHash(ctx context.Context, hash common.Hash, cfg *tracers.TraceConfig) ([]blockTraceResult, error) {
	return a.traceBlock(ctx, rpc.BlockNumberOrHashWithHash(hash, true), cfg)
}

func (a *debugAPI) traceBlock(ctx context.Context, ref rpc.BlockNumberOrHash, cfg *tracers.TraceConfig) ([]blockTraceResult, error) {
	ctx, stop, release, err := a.slots.start(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer release()
	node, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	chain := node.ExecutionChain()
	h, err := traceHeader(chain, ref)
	if err != nil {
		return nil, err
	}
	factory, err := newTracerFactory(ctx, cfg, chain.Config(), stop)
	if err != nil {
		return nil, err
	}
	rows := []blockTraceResult{}
	hash := h.Hash()
	remaining := maxTraceResultBytes - len("[]")
	_, err = node.ReplayTransactions(ctx, h, nil, func(index int, tx *types.Transaction) (*tracing.Hooks, func() error, error) {
		txHash := tx.Hash()
		// Separate rows with a comma and account for the JSON envelope.
		overhead := len(`{"txHash":"","result":}`) + len(txHash.Hex())
		if index != 0 {
			overhead++
		}
		remaining -= overhead
		trace, err := factory(&tracers.Context{BlockHash: hash, BlockNumber: h.Number, TxIndex: index, TxHash: txHash}, remaining)
		if err != nil {
			return nil, nil, err
		}
		return trace.Hooks, func() error {
			data, err := traceResult(ctx, trace, remaining)
			if err != nil {
				return err
			}
			remaining -= len(data)
			rows = append(rows, blockTraceResult{TxHash: txHash, Result: data})
			return nil
		}, nil
	})
	if err != nil {
		return nil, err
	}
	return rows, context.Cause(ctx)
}

type traceCallConfig struct {
	tracers.TraceConfig
	TxIndex        *hexutil.Uint64  `json:"txIndex"`
	StateOverrides *json.RawMessage `json:"stateOverrides"`
	BlockOverrides *json.RawMessage `json:"blockOverrides"`
}

func (a *debugAPI) TraceCall(ctx context.Context, args callArgs, ref *rpc.BlockNumberOrHash, cfg *traceCallConfig) (json.RawMessage, error) {
	if cfg == nil {
		cfg = new(traceCallConfig)
	}
	if cfg.StateOverrides != nil || cfg.BlockOverrides != nil {
		return nil, invalidParams("state and block overrides are unsupported")
	}
	ctx, stop, release, err := a.slots.start(ctx, &cfg.TraceConfig)
	if err != nil {
		return nil, err
	}
	defer release()
	node, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	chain := node.ExecutionChain()
	h, err := traceHeader(chain, blockOrLatest(ref))
	if err != nil {
		return nil, err
	}
	msg, err := args.message(h, chain.Config().ChainID)
	if err != nil {
		return nil, err
	}
	factory, err := newTracerFactory(ctx, &cfg.TraceConfig, chain.Config(), stop)
	if err != nil {
		return nil, err
	}
	trace, err := factory(new(tracers.Context), maxTraceResultBytes)
	if err != nil {
		return nil, err
	}
	var db *state.StateDB
	if cfg.TxIndex == nil {
		db, err = chain.StateAt(h.Root, h.Number, h.Time)
	} else {
		block := chain.GetBlock(h.Hash(), h.Number.Uint64())
		if block == nil {
			return nil, storage.ErrBodyUnavailable
		}
		index, length := uint64(*cfg.TxIndex), len(block.Transactions())
		if index != 0 && index >= uint64(length) {
			return nil, invalidParams("trace transaction index out of range")
		}
		db, err = node.ReplayTransactions(ctx, h, &index, nil)
	}
	if err != nil {
		return nil, err
	}
	if err = chain.TraceCall(ctx, h, db, msg, trace.Hooks); err != nil {
		return nil, err
	}
	return traceResult(ctx, trace, maxTraceResultBytes)
}

func traceHeader(chain execution.Chain, ref rpc.BlockNumberOrHash) (*types.Header, error) {
	if num, ok := ref.Number(); ok && num == rpc.PendingBlockNumber {
		return nil, invalidParams("tracing on top of pending is not supported")
	}
	h, err := rpcHeader(chain.History, ref)
	if err == nil && h == nil {
		err = errors.New("unknown execution block")
	}
	return h, err
}
