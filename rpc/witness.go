package rpc

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/execution"
)

// Hex payloads use two JSON bytes per raw byte. Reject those that alone
// exceed the response limit before allocating their encoded form.
func checkWitnessHexSize(remaining *int, values ...[]hexutil.Bytes) error {
	for _, group := range values {
		for _, value := range group {
			if len(value) > *remaining {
				return errTraceTooLarge
			}
			*remaining -= len(value)
		}
	}
	return nil
}

func (a *debugAPI) ExecutionWitness(ctx context.Context, ref rpc.BlockNumberOrHash) (json.RawMessage, error) {
	return a.witness(ctx, ref, func(ctx context.Context, view InstalledView, header *types.Header) (json.RawMessage, error) {
		result, err := view.ExecutionWitness(ctx, header)
		if err != nil {
			return nil, err
		}
		remaining := maxTraceResultBytes / 2
		if err := checkWitnessHexSize(&remaining, result.State, result.Codes, result.Keys); err != nil {
			return nil, err
		}
		return json.Marshal(result)
	})
}

func (a *debugAPI) TransactionPrefixWitness(ctx context.Context, ref rpc.BlockNumberOrHash, count hexutil.Uint64) (json.RawMessage, error) {
	return a.witness(ctx, ref, func(ctx context.Context, view InstalledView, header *types.Header) (json.RawMessage, error) {
		result, err := view.TransactionPrefixWitness(ctx, header, uint64(count))
		if errors.Is(err, execution.ErrInvalidTransactionPrefix) {
			return nil, invalidParams(err.Error())
		}
		if err != nil {
			return nil, err
		}
		remaining := maxTraceResultBytes / 2
		if err := checkWitnessHexSize(&remaining, result.Nodes, result.Codes, result.Headers, result.Transactions); err != nil {
			return nil, err
		}
		for _, audit := range result.Audit {
			if len(audit.Receipt) > remaining {
				return nil, errTraceTooLarge
			}
			remaining -= len(audit.Receipt)
		}
		return json.Marshal(result)
	})
}

func (a *debugAPI) witness(ctx context.Context, ref rpc.BlockNumberOrHash, read func(context.Context, InstalledView, *types.Header) (json.RawMessage, error)) (json.RawMessage, error) {
	ctx, _, release, err := a.slots.start(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer release()
	view, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	header, err := traceHeader(view.ExecutionChain(), ref)
	if err != nil {
		return nil, err
	}
	raw, err := read(ctx, view, header)
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if err != nil {
		return nil, err
	}
	if len(raw) > maxTraceResultBytes {
		return nil, errTraceTooLarge
	}
	return raw, nil
}
