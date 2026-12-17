package executorrun

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txmanager"
)

type reserveRPC struct {
	head    common.Hash
	balance int64
	mint    common.Hash
}

func (r *reserveRPC) Call(_ context.Context, call struct{ Input hexutil.Bytes }, block rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if block.BlockHash == nil || *block.BlockHash != r.head || len(call.Input) != 4+6*common.HashLength {
		return nil, errors.New("unexpected route read")
	}
	_, token := genesis.AssetReserveAddresses()
	if common.BytesToHash(call.Input[4:36]) == r.mint {
		token = common.Address{7}
	}
	out := make([]byte, 7*common.HashLength)
	out[0] = 1
	copy(out[44:64], token[:])
	return out, nil
}

func (r *reserveRPC) GetStorageAt(_ context.Context, _ common.Address, key common.Hash, block rpc.BlockNumberOrHash) (common.Hash, error) {
	if block.BlockHash == nil || *block.BlockHash != r.head {
		return common.Hash{}, errors.New("unpinned cutoff")
	}
	for _, asset := range []common.Hash{{1}, {2}} {
		domain, version := common.Hash{}, common.BigToHash(big.NewInt(1))
		if key == crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ASSET_RECEIVE_PREPARED_V1")), domain[:], asset[:], version[:]) {
			return common.Hash{1}, nil
		}
	}
	return common.Hash{}, nil
}

func (r *reserveRPC) GetBalance(_ context.Context, target common.Address, block rpc.BlockNumberOrHash) (*hexutil.Big, error) {
	_, reserve := genesis.AssetReserveAddresses()
	if target != reserve || block.BlockHash == nil || *block.BlockHash != r.head {
		return nil, errors.New("wrong custody head")
	}
	return (*hexutil.Big)(big.NewInt(r.balance)), nil
}

func TestBatchReserveIsolation(t *testing.T) {
	view := txmanager.View{Block: &types.Header{Number: big.NewInt(2)}}
	mint := common.Hash{3}
	backend := &reserveRPC{view.Block.Hash(), 11, mint}
	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("eth", backend); err != nil {
		t.Fatal(err)
	}
	client := ethclient.NewClient(rpc.DialInProc(server))
	defer client.Close()
	w := worker{client: client, cfg: scheduler.Configuration{ReserveDirectory: t.TempDir(), Dispatcher: common.Address{5}}}
	message := func(id byte, asset common.Hash, amount int64) scheduler.Message {
		payload := make([]byte, 6*common.HashLength)
		copy(payload, asset[:])
		return scheduler.Message{Payload: payload, ID: common.Hash{id}, Asset: bridge.AssetTransfer{AssetId: asset, MappingVersion: 1, Amount: big.NewInt(amount)}}
	}
	first, second, other := message(1, common.Hash{1}, 6), message(2, common.Hash{2}, 6), message(3, mint, 100)
	w.preview = true
	if err := w.checkReserves(t.Context(), view, []scheduler.Message{first, second}); !errors.Is(err, errWaiting) {
		t.Fatal("preview did not report shortfall", err)
	}
	w.preview = false
	if err := w.checkReserves(t.Context(), view, []scheduler.Message{first, first, other}); err != nil {
		t.Fatal("duplicate or mint charged", err)
	}
	if err := w.checkReserves(t.Context(), view, []scheduler.Message{first, other, second}); !errors.Is(err, errWaiting) {
		t.Fatal("combined release must wait", err)
	}
	if err := w.checkReserves(t.Context(), view, []scheduler.Message{other}); err != nil {
		t.Fatal("unaffected mint blocked", err)
	}
	for _, msg := range []scheduler.Message{first, second} {
		if err := w.checkReserves(t.Context(), view, []scheduler.Message{msg}); !errors.Is(err, errWaiting) {
			t.Fatal("single release bypassed quarantine", err)
		}
	}
	w.preview = true
	if err := w.checkReserves(t.Context(), view, []scheduler.Message{first}); !errors.Is(err, errWaiting) {
		t.Fatal("preview ignored existing quarantine", err)
	}
}
