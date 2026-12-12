package rpc

import (
	"context"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

type feeHistoryView struct {
	InstalledView
	chain execution.Chain
}

func (v feeHistoryView) ExecutionChain() execution.Chain { return v.chain }
func (feeHistoryView) InstalledHeadAt(uint64) (protocol.Head, error) {
	return protocol.Head{H: 1, E: 1}, nil
}

func TestKeyRevealFeeCancelsStateRead(t *testing.T) {
	t.Parallel()
	view := feeHistoryView{chain: execution.NewChain(&logHistory{head: 2}, storage.Execution{},
		func(context.Context, common.Hash) (*state.StateDB, error) {
			t.Error("cancelled historical query entered execution state acquisition")
			return nil, errors.New("unexpected execution state read")
		}, 0)}
	api := nativeAPI{openState: func() (InstalledView, func()) { return view, func() {} }}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	height := hexutil.Uint64(1)
	if _, err := api.GetKeyRevealFee(ctx, 1, &height); !errors.Is(err, context.Canceled) {
		t.Fatalf("fee query returned %v, want context.Canceled", err)
	}
}
