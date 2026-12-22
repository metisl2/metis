package rpc

import (
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

type missingHeaders struct{ execution.PublishedHeaders }

func (missingHeaders) ExecutionHeight() uint64                { return 300 }
func (missingHeaders) GetHeaderByNumber(uint64) *types.Header { return nil }

func (m missingHeaders) ExecutionAnchors() (protocol.ExecutionAnchors, error) {
	v, err := m.SettlementView()
	return v.ExecutionAnchors(), err
}

func (missingHeaders) SettlementView() (protocol.SettlementView, error) {
	return protocol.SettlementView{Finalized: &protocol.Head{H: 45, E: 44}}, nil
}
func TestUnavailableHistoricalHeader(t *testing.T) {
	chain := execution.NewChain(missingHeaders{}, storage.Execution{}, nil, 0, testkeys.Schedule)
	for _, tc := range []struct {
		height      gethrpc.BlockNumber
		unavailable bool
	}{{44, true}, {301, false}, {gethrpc.EarliestBlockNumber, true}, {gethrpc.FinalizedBlockNumber, true}, {gethrpc.SafeBlockNumber, true}} {
		header, err := rpcHeader(chain.History, gethrpc.BlockNumberOrHashWithNumber(tc.height))
		if header != nil || (err != nil) != tc.unavailable {
			t.Fatalf("height %d: header %v, error %v", tc.height, header, err)
		}
		if tc.unavailable {
			e, ok := errors.AsType[gethrpc.Error](err)
			if !ok || e.ErrorCode() != -32001 {
				t.Fatalf("height %d: missing historical header returned %v", tc.height, err)
			}
		}
	}
}
