package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/ethereum/go-ethereum/params"
)

type traceMemory struct {
	tracing.OpContext
	memory []byte
}

func (m traceMemory) MemoryData() []byte { return m.memory }

func TestTraceCaptureLimit(t *testing.T) {
	t.Run("opcode snapshot", func(t *testing.T) {
		ctx, stop := context.WithCancelCause(t.Context())
		defer stop(nil)
		const limit = 140
		trace := newOpcodeTracer(ctx, logger.Config{EnableMemory: true, EnableReturnData: true}, limit, stop)
		// Each field fits separately. The combined snapshot is over the cap.
		scope := traceMemory{memory: make([]byte, common.HashLength)}
		trace.EmitOpcode(0, 0, tracing.Gas{}, tracing.OpCost{}, scope, make([]byte, 20), 1, nil)
		if !errors.Is(context.Cause(ctx), errTraceTooLarge) {
			t.Fatal("oversized snapshot reached the logger")
		}
	})
	t.Run("opcode return data", func(t *testing.T) {
		ctx, stop := context.WithCancelCause(t.Context())
		defer stop(nil)
		trace := newOpcodeTracer(ctx, logger.Config{}, 100, stop)
		trace.EmitExit(0, make([]byte, 51), tracing.Gas{}, tracing.Gas{}, tracing.FrameGasUsage{}, nil, false)
		if !errors.Is(context.Cause(ctx), errTraceTooLarge) {
			t.Fatal("oversized return data reached the logger")
		}
	})
	for _, tc := range []struct {
		name                  string
		inputSize, outputSize int
	}{
		{"call input", 256, 0},
		{"call output", 0, 256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			factory, err := newTracerFactory(ctx, &tracers.TraceConfig{Tracer: new("callTracer")}, params.AllDevChainProtocolChanges, stop)
			if err != nil {
				t.Fatal(err)
			}
			trace, err := factory(new(tracers.Context), 256)
			if err != nil {
				t.Fatal(err)
			}
			trace.EmitEnter(0, byte(vm.CALL), common.Address{}, common.Address{}, make([]byte, tc.inputSize), tracing.Gas{}, nil)
			if tc.inputSize == 0 && context.Cause(ctx) != nil {
				t.Fatal("empty call input exhausted the budget")
			}
			trace.EmitExit(0, make([]byte, tc.outputSize), tracing.Gas{}, tracing.Gas{}, tracing.FrameGasUsage{}, nil, false)
			if !errors.Is(context.Cause(ctx), errTraceTooLarge) {
				t.Fatal("oversized call frame reached the tracer")
			}
		})
	}
	t.Run("native cancellation", func(t *testing.T) {
		calls := 0
		trace := &tracers.Tracer{Hooks: &tracing.Hooks{OnLog: func(*types.Log) { calls++ }}}
		ctx, stop := context.WithCancelCause(t.Context())
		defer stop(nil)
		limitCallTracer(ctx, trace, callTracerOptions{WithLog: true}, 4096, stop)
		// Collection stops at cancellation even if the interpreter is still finishing.
		trace.OnLog(new(types.Log))
		stop(context.Canceled)
		trace.OnLog(new(types.Log))
		if calls != 1 {
			t.Fatalf("captured %d logs across cancellation, want 1", calls)
		}
	})
	t.Run("tracer options", func(t *testing.T) {
		cfg := &tracers.TraceConfig{Tracer: new("callTracer"), TracerConfig: json.RawMessage(`{"withLog":1}`)}
		_, err := newTracerFactory(t.Context(), cfg, nil, nil)
		if _, ok := errors.AsType[invalidParams](err); !ok {
			t.Fatalf("invalid tracer options accepted: %v", err)
		}
	})
}
