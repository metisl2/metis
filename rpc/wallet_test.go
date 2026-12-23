package rpc_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethclient/gethclient"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/testgenesis"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

func TestWalletEstimateAgainstGeth(t *testing.T) {
	image, n := walletNode(t)
	defer func() { _ = n.Close() }()
	p, err := txpool.New(n.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	server, err := metisrpc.NewServer(n.InstalledView, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	wallet := ethclient.NewClient(rpc.DialInProc(server))
	defer wallet.Close()

	// Run the unmodified geth RPC against the same approved execution genesis.
	stack, err := node.New(&node.Config{DataDir: t.TempDir(), P2P: p2p.Config{NoDiscovery: true, NoDial: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stack.Close() }()
	cfg := ethconfig.Defaults
	refDB, err := stack.OpenDatabaseWithOptions("chaindata", node.DatabaseOptions{Cache: 16, Handles: 16})
	if err != nil {
		t.Fatal(err)
	}
	testgenesis.InstallGeth(t, image, refDB)
	if err = refDB.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.StateScheme = rawdb.PathScheme
	cfg.RPCGasCap, cfg.SyncMode = n.CurrentHeader().GasLimit, ethconfig.FullSync
	refBackend, err := eth.New(stack, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	stack.RegisterAPIs(tracers.APIs(refBackend.APIBackend))
	if err := stack.Start(); err != nil {
		t.Fatal(err)
	}
	ref := ethclient.NewClient(stack.Attach())
	defer ref.Close()
	ctx := t.Context()
	h, err := ref.HeaderByNumber(ctx, nil)
	if err != nil || h.Hash() != n.Head().ExecutionHash {
		t.Fatalf("geth differential parent: %v, %v", h, err)
	}
	t.Run("proof parameters", func(t *testing.T) {
		keys := make([]string, 1025)
		for i := range keys {
			keys[i] = "0x0"
		}
		for _, tc := range []struct {
			name  string
			keys  []string
			valid bool
		}{
			{"invalid hex", []string{"0xgg"}, false}, {"overlong slot", []string{strings.Repeat("ab", 33)}, false},
			{"key limit", keys[:1024], true}, {"above limit", keys, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				result, err := gethclient.New(wallet.Client()).GetProof(t.Context(), common.Address{}, tc.keys, nil)
				want, refErr := gethclient.New(ref.Client()).GetProof(t.Context(), common.Address{}, tc.keys, nil)
				if tc.valid {
					if err != nil || refErr != nil || len(result.StorageProof) != len(tc.keys) || !reflect.DeepEqual(result, want) {
						t.Fatal("key limit", err)
					}
					return
				}
				var e, reference rpc.Error
				if !errors.As(err, &e) || e.ErrorCode() != -32602 || !errors.As(refErr, &reference) || reference.ErrorCode() != e.ErrorCode() {
					t.Fatal("expected invalid params", err)
				}
			})
		}
	})
	to := common.HexToAddress("0x10001")
	from := common.HexToAddress("0x6813Eb9362372EEF6200f3b1dbC3f819671cBA69")
	native, err := image.BidState()
	if err != nil {
		t.Fatal(err)
	}
	anchor := image.Anchor()
	balance, err := ref.BalanceAt(ctx, from, nil)
	if err != nil || balance.Sign() <= 0 || native.DA.Price(anchor.BaseFee, anchor.BlobFee) == 0 {
		t.Fatalf("funded sender and nonzero DA price required: %v, %v", balance, err)
	}
	for _, tc := range []struct {
		name  string
		msg   ethereum.CallMsg
		fails bool
	}{
		{"transfer", ethereum.CallMsg{To: &to}, false},
		{"transfer without remaining DA budget", ethereum.CallMsg{From: from, To: &to, Value: balance}, false},
		{"creation", ethereum.CallMsg{Data: common.FromHex("0x602a5f555f5ff3")}, false},
		{"revert", ethereum.CallMsg{Data: common.FromHex("0x602a5f5260205ffd")}, true},
		{"Solidity panic", ethereum.CallMsg{Data: common.FromHex("0x634e487b7160e01b5f52601160045260245ffd")}, true},
		{"gas allowance", ethereum.CallMsg{Gas: 54000, Data: common.FromHex("0x602a5f555f5ff3")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, refErr := ref.EstimateGas(ctx, tc.msg)
			got, err := wallet.EstimateGasAtBlockHash(ctx, tc.msg, h.Hash())
			if (refErr != nil) != tc.fails || (err != nil) != tc.fails || got != want {
				t.Fatalf("geth %d (%v), metis %d (%v)", want, refErr, got, err)
			}
			if tc.fails {
				var a, b rpc.Error
				if !errors.As(err, &a) || !errors.As(refErr, &b) || a.ErrorCode() != b.ErrorCode() {
					t.Fatalf("error codes: %v, %v", err, refErr)
				}
				if a.ErrorCode() == 3 {
					var x, y rpc.DataError
					if !errors.As(err, &x) || !errors.As(refErr, &y) || x.ErrorData() != y.ErrorData() || err.Error() != refErr.Error() {
						t.Fatalf("revert payload: %v, %v", err, refErr)
					}
				}
			}
		})
	}
	for _, tc := range []struct {
		method  string
		suggest func(context.Context) (*big.Int, error)
	}{{"eth_gasPrice", ref.SuggestGasPrice}, {"eth_maxPriorityFeePerGas", ref.SuggestGasTipCap}} {
		var got hexutil.Big
		err := wallet.Client().CallContext(ctx, &got, tc.method)
		if err != nil {
			t.Fatal(err)
		}
		want, err := tc.suggest(ctx)
		if err != nil || got.ToInt().Cmp(want) != 0 {
			t.Fatalf("%s: %v, want %v (%v)", tc.method, &got, want, err)
		}
	}
	for _, percentiles := range [][]float64{{}, {10, 90}} {
		want, err := ref.FeeHistory(ctx, 3, nil, percentiles)
		if err != nil {
			t.Fatal(err)
		}
		got, err := wallet.FeeHistory(ctx, 3, nil, percentiles)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("geth fee history %+v, metis %+v: %v", want, got, err)
		}
	}
	// The simulated backend and the Metis RPC share the authenticated Genesis,
	// allowing comparison of both wire formats without any Metis block replay.
	referenceRPC := ref.Client()
	// The access list excludes the contract-creation target selected by the explicit nonce.
	const nonce = 42
	created := crypto.CreateAddress(from, nonce)
	init := append([]byte{0x73}, created[:]...) // PUSH20 <address>
	init = append(init, 0x31, 0x50, 0x00)       // BALANCE, POP, STOP
	tip, err := ref.SuggestGasTipCap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	feeCap := new(big.Int).Add(new(big.Int).Lsh(h.BaseFee, 1), tip)
	price := common.BigToHash(new(big.Int).Add(h.BaseFee, tip))
	checkPrice := append([]byte{0x3a, 0x7f}, price[:]...) // GASPRICE, PUSH32 <price>
	// Stop on equality and revert otherwise. JUMPDEST follows REVERT.
	checkPrice = append(checkPrice, 0x14, 0x60, byte(len(checkPrice)+7), 0x57, 0x5f, 0x5f, 0xfd, 0x5b, 0x00)
	for _, tc := range []struct {
		method string
		args   []any
	}{
		{"debug_traceCall", []any{map[string]any{"to": to}, h.Hash(), map[string]string{"tracer": "callTracer"}}},
		// CREATE a child that writes a slot, exercising both gas dimensions on nested exit.
		{"debug_traceCall", []any{map[string]any{"data": "0x66602a5f555f5ff35f52600760195ff05000"}, "latest", map[string]string{"tracer": "callTracer"}}},
		{"debug_traceCall", []any{map[string]any{"data": "0x602a5f5260205ffd"}, "latest", nil}},
		{"debug_traceCall", []any{map[string]any{"data": "0x602a5f555f5ff3"}, "latest", nil}},
		{"debug_traceCall", []any{map[string]any{"data": "0x602a5f555f5f555f5ff3"}, "latest", nil}}, // Create and reset a storage slot in one call.
		{"debug_traceCall", []any{map[string]any{"gas": "0xd2f0", "data": "0x602a5f555f5ff3"}, "latest", nil}},
		{"eth_createAccessList", []any{map[string]any{"from": from, "data": "0x602a5f555f5ff3"}, "latest"}},
		{"eth_createAccessList", []any{map[string]any{"from": from, "data": "0x602a5f5260205ffd"}, "latest"}},
		{"eth_createAccessList", []any{map[string]any{"from": from, "to": to, "maxPriorityFeePerGas": "0x3"}, "latest"}},
		{"eth_createAccessList", []any{map[string]any{"from": from, "data": hexutil.Bytes(checkPrice), "maxFeePerGas": (*hexutil.Big)(feeCap)}, "latest"}},
		{"eth_createAccessList", []any{map[string]any{"from": from, "nonce": hexutil.Uint64(nonce), "data": hexutil.Bytes(init)}, "latest"}},
	} {
		var want, got map[string]json.RawMessage
		if err := referenceRPC.CallContext(ctx, &want, tc.method, tc.args...); err != nil {
			t.Fatalf("geth %s %v: %v", tc.method, tc.args[0], err)
		}
		if err := wallet.Client().CallContext(ctx, &got, tc.method, tc.args...); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s %v: got %v, want %v (%v)", tc.method, tc.args[0], got, want, err)
		}
	}
	for _, tc := range []struct {
		block   string
		options map[string]any
		want    string
	}{
		{"pending", nil, "tracing on top of pending is not supported"},
		{"latest", map[string]any{"stateOverrides": map[string]any{}}, "state and block overrides are unsupported"},
		{"latest", map[string]any{"blockOverrides": map[string]any{}}, "state and block overrides are unsupported"},
		{"latest", map[string]any{"overrides": map[string]any{}}, "chain overrides are unsupported"},
		{"latest", map[string]any{"timeout": "16s"}, "trace timeout must be positive and at most 15s"},
	} {
		var result json.RawMessage
		err := wallet.Client().CallContext(ctx, &result, "debug_traceCall", map[string]any{"to": to}, tc.block, tc.options)
		var rpcErr rpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != -32602 || rpcErr.Error() != tc.want {
			t.Fatalf("trace params %q %v: %s, %v", tc.block, tc.options, result, err)
		}
	}
	// Repeated snapshots of 16 KiB of EVM memory exceed the server's result cap.
	// JUMPDEST is at offset six; the VM otherwise loops until it runs out of gas.
	var tooLarge json.RawMessage
	err = wallet.Client().CallContext(ctx, &tooLarge, "debug_traceCall",
		map[string]string{"data": "0x6000614000525b600656", "gas": "0x100000"}, "latest", map[string]bool{"enableMemory": true})
	if err == nil || err.Error() != "trace result exceeds 16 MiB" {
		t.Fatalf("trace exceeded output budget with %d result bytes: %v", len(tooLarge), err)
	}
	var timedOut json.RawMessage
	err = wallet.Client().CallContext(ctx, &timedOut, "debug_traceCall",
		map[string]string{"data": "0x5b5f56"}, "latest", map[string]string{"timeout": "1ns"})
	if err == nil || err.Error() != "execution timeout" {
		t.Fatalf("trace exceeded time budget: %s (%v)", timedOut, err)
	}
	for _, slot := range []string{"0x0", to.Hex(), "0x" + strings.Repeat("0", 64)} {
		var word common.Hash
		if err := wallet.Client().CallContext(ctx, &word, "eth_getStorageAt", to, slot); err != nil || word != (common.Hash{}) {
			t.Fatalf("empty storage at %q: %s, %v", slot, word, err)
		}
	}
	for _, slot := range []string{"0x" + strings.Repeat("0", 65), "0x0X1", "0xz"} {
		var word common.Hash
		err := wallet.Client().CallContext(ctx, &word, "eth_getStorageAt", to, slot)
		var rpcErr rpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != -32602 {
			t.Fatalf("storage key %q: %v", slot, err)
		}
	}
}
