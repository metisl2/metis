package rpc_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source/checkpoint"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

func TestHistoricalCallContext(t *testing.T) {
	_, n := walletNode(t)
	defer func() { _ = n.Close() }()
	p, err := txpool.New(n.InstalledView, common.Address{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	s, err := metisrpc.NewServer(n.InstalledView, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	client := rpc.DialInProc(s)
	defer client.Close()
	// This initcode returns the amount of execution gas available to the call.
	call := map[string]string{"input": "0x5a60005260206000f3", "chainId": hexutil.EncodeBig(n.Config().ChainID)}
	var out hexutil.Bytes
	if err = client.CallContext(t.Context(), &out, "eth_call", call, "earliest"); err != nil {
		t.Fatal(err)
	}
	if gas := new(big.Int).SetBytes(out); !gas.IsUint64() || gas.Uint64() <= params.MaxTxGas {
		t.Errorf("Amsterdam call received only %s execution gas", gas)
	}
	for _, tt := range []struct{ key, value, want string }{
		{"chainId", "0x1", "chainId"},
		{"maxFeePerBlobGas", "0x1", "blob"},
	} {
		bad := map[string]string{"input": call["input"], tt.key: tt.value}
		if err := client.CallContext(t.Context(), &out, "eth_call", bad, "latest"); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", tt.key, err)
		}
	}
	for _, tag := range []string{"safe", "finalized"} {
		if err := client.CallContext(t.Context(), &out, "eth_call", call, tag); err == nil || !strings.Contains(err.Error(), "not reached") {
			t.Errorf("%s: %v", tag, err)
		}
	}
}

func walletNode(t *testing.T) (*genesis.Image, *metisnode.Node) {
	t.Helper()
	image := testgenesis.Approved(t)
	dir := t.TempDir()
	if err := image.Install(dir); err != nil {
		t.Fatal(err)
	}
	n, err := metisnode.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	return image, n
}

func TestNonzeroGenesisRPC(t *testing.T) {
	const g = 41
	manifest, err := jsonfile.Read[genesis.Manifest]("../spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	manifest.ExecutionGenesisHeight = g
	path := filepath.Join(t.TempDir(), "manifest.json")
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	image, err := genesis.Build(path, "../spec/genesis/authority.json", "../spec/genesis/evidence.json", "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	checkNonzeroRPC(t, image)
}

func TestLegacyMigrationRPC(t *testing.T) {
	img, _ := testgenesis.Migrated(t)
	checkNonzeroRPC(t, img)
}

func checkNonzeroRPC(t *testing.T, image *genesis.Image) {
	const g = 41
	var err error
	dir := t.TempDir()
	if err = image.Install(dir); err != nil {
		t.Fatal(err)
	}
	n, err := metisnode.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	p, err := txpool.New(n.InstalledView, common.Address{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	s, err := metisrpc.NewServer(n.InstalledView, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	client := rpc.DialInProc(s)
	defer client.Close()
	if image.Commitments.MigrationManifestHash != (common.Hash{}) {
		holder := common.HexToAddress("0xf7edc8fa1ecc32967f827c9043fcae6ba73afa5c")
		spender := common.HexToAddress("0xe1ab8145f7e55dc933d51a18c793f901a3a0b276")
		for _, c := range []struct {
			method string
			args   []common.Address
			want   common.Hash
		}{
			{"balanceOf(address)", []common.Address{holder}, common.HexToHash("0x19")},
			{"allowance(address,address)", []common.Address{holder, spender}, common.HexToHash("0x09")},
			{"totalSupply()", nil, common.HexToHash("0x19")},
			{"l2Bridge()", nil, common.HexToHash("0x4200000000000000000000000000000000000010")},
		} {
			data := crypto.Keccak256([]byte(c.method))[:4:4]
			for _, arg := range c.args {
				data = append(data, common.LeftPadBytes(arg[:], 32)...)
			}
			var result common.Hash
			if err := client.CallContext(t.Context(), &result, "eth_call", map[string]string{"to": "0x420000000000000000000000000000000000000a", "data": hexutil.Encode(data)}, "earliest"); err != nil || result != c.want {
				t.Fatalf("%s = %s: %v", c.method, result, err)
			}
		}
	}
	wallet := ethclient.NewClient(client)
	for _, end := range []*big.Int{nil, big.NewInt(g)} {
		history, err := wallet.FeeHistory(t.Context(), 8, end, []float64{50})
		if err != nil {
			t.Fatal(err)
		}
		if history.OldestBlock.Uint64() != g || len(history.BaseFee) != 2 || len(history.GasUsedRatio) != 1 || len(history.Reward) != 1 {
			t.Fatalf("history extends past installed genesis: %+v", history)
		}
	}
	before, err := wallet.FeeHistory(t.Context(), 1, big.NewInt(g-1), []float64{})
	if err != nil || len(before.GasUsedRatio) != 0 {
		t.Fatalf("history before genesis = %+v, err = %v", before, err)
	}
	for _, tc := range []struct {
		method, ref string
		present     bool
	}{
		{"eth_getBlockByNumber", "earliest", true}, {"eth_getBlockByNumber", "latest", true},
		{"eth_getBlockByNumber", hexutil.EncodeUint64(g), true}, {"eth_getBlockByNumber", hexutil.EncodeUint64(g - 1), false},
		{"eth_getBlockByNumber", hexutil.EncodeUint64(g + 1), false}, {"eth_getBlockByHash", image.Commitments.ExecutionBlockHash.Hex(), true},
		{"eth_getBlockByHash", (common.Hash{}).Hex(), false},
	} {
		var head *types.Header
		if err := client.CallContext(t.Context(), &head, tc.method, tc.ref, false); err != nil {
			t.Fatal(err)
		}
		if (head != nil) != tc.present || (head != nil && (head.Number.Uint64() != g || head.Hash() != image.Commitments.ExecutionBlockHash)) {
			t.Fatalf("%s %s returned unexpected header", tc.method, tc.ref)
		}
	}
	for _, tc := range []struct{ method, ref string }{
		{"debug_traceBlockByNumber", "earliest"},
		{"debug_traceBlockByNumber", hexutil.EncodeUint64(g)},
		{"debug_traceBlockByHash", image.Commitments.ExecutionBlockHash.Hex()},
	} {
		var trace json.RawMessage
		if err := client.CallContext(t.Context(), &trace, tc.method, tc.ref); err == nil || err.Error() != "genesis is not traceable" {
			t.Fatalf("%s %s: %s (%v)", tc.method, tc.ref, trace, err)
		}
	}
	// The execution slot just below the fresh Genesis is outside this history.
	var trace struct{ Output common.Hash }
	data := hexutil.Bytes{0x60, g - 1, 0x40, 0x5f, 0x52, 0x60, 0x20, 0x5f, 0xf3}
	if err := client.CallContext(t.Context(), &trace, "debug_traceCall", map[string]hexutil.Bytes{"data": data},
		"earliest", map[string]string{"tracer": "callTracer"}); err != nil || trace.Output != (common.Hash{}) {
		t.Fatalf("pre-Genesis BLOCKHASH %s: %v", trace.Output, err)
	}
	for _, q := range []struct {
		method string
		params []any
	}{
		{"eth_getUncleCountByBlockNumber", []any{"earliest"}},
		{"eth_getUncleCountByBlockHash", []any{image.Commitments.ExecutionBlockHash.Hex()}},
		{"eth_getUncleByBlockNumberAndIndex", []any{"earliest", "0x0"}},
		{"eth_getUncleByBlockHashAndIndex", []any{image.Commitments.ExecutionBlockHash.Hex(), "0x0"}},
	} {
		var result json.RawMessage
		err := client.CallContext(t.Context(), &result, q.method, q.params...)
		if rpcErr, ok := errors.AsType[rpc.Error](err); !ok || rpcErr.ErrorCode() != -32601 {
			t.Fatalf("%s: expected method not found, got %s (%v)", q.method, result, err)
		}
	}
	var vaults metisrpc.FeeVaults
	if err := client.CallContext(t.Context(), &vaults, "metis_getFeeVaults", "earliest"); err != nil || vaults.InstalledAt != n.Head() || vaults.CommonHead != n.Head() || vaults.Safe || vaults.Accepted || vaults.Finalized {
		t.Fatalf("vault genesis commit: %+v, %v", vaults.InstalledAt, err)
	}
	var anchor *protocol.SourcePublication
	if err = client.CallContext(t.Context(), &anchor, "metis_getPublishedAnchor", "0x0", image.Anchor().Execution); err != nil || anchor == nil || anchor.Head.E != g || anchor.StateRoot != image.Anchor().State {
		t.Fatalf("genesis anchor %v, %v", anchor, err)
	}

	for _, args := range [][]string{nil, {"0x0"}, {"0x1"}} {
		var cfg *protocol.DAFeeConfig
		if len(args) == 0 {
			err = client.CallContext(t.Context(), &cfg, "metis_getDAFeeConfig")
		} else {
			err = client.CallContext(t.Context(), &cfg, "metis_getDAFeeConfig", args[0])
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(args) > 0 && args[0] == "0x1" {
			if cfg != nil {
				t.Fatal("unpublished price")
			}
			continue
		}
		if cfg == nil || cfg.Source.Head != n.Head() || cfg.Source.BaseFee.Cmp(image.Anchor().BaseFee) != 0 || cfg.Source.BlobBaseFee.Cmp(image.Anchor().BlobFee) != 0 || cfg.PriceWei != image.FrozenExecution().Price.Uint64() {
			t.Fatal("incorrect genesis DA fee config")
		}
	}
}

func TestRegisteredSourcePublication(t *testing.T) {
	const archive = "../spec/testvectors/checkpoint-history/window/"
	image, err := genesis.Build("../spec/genesis/manifest.json", archive+"source/authority.json", archive+"source/evidence.json", "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := image.Install(dir); err != nil {
		t.Fatal(err)
	}
	n, err := metisnode.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	pool, err := txpool.New(n.InstalledView, common.Address{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	server, err := metisrpc.NewServer(n.InstalledView, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	client := rpc.DialInProc(server)
	defer client.Close()
	result, err := jsonfile.Read[struct{ HistoricalID common.Hash }](archive + "result.json")
	if err != nil {
		t.Fatal(err)
	}
	registration, err := jsonfile.Read[checkpoint.Registration](archive + "historical-registration.json")
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := registration.Anchor(result.HistoricalID, 6, "mainnet")
	if err != nil {
		t.Fatal(err)
	}
	proof, err := jsonfile.Read[checkpoint.Opening](archive + "historical-opening.json")
	if err != nil {
		t.Fatal(err)
	}
	h, err := anchor.Verify(proof)
	if err != nil {
		t.Fatal(err)
	}
	var pub *protocol.SourcePublication
	if err := client.CallContext(t.Context(), &pub, "metis_getPublishedAnchor", "0x0", h.Hash()); err != nil {
		t.Fatal(err)
	}
	if pub == nil || pub.Head != n.Head() || pub.ExecutionHash != h.Hash() || pub.ExecutionNumber != h.Number.Uint64() || pub.StateRoot != h.Root || pub.ExecutionTime != h.Time || pub.BeaconSlot != uint64(proof.Block.Slot) {
		t.Fatalf("publication does not match recovered history: %+v", pub)
	}
}

func TestHistoricalAppliedOrigin(t *testing.T) {
	archive := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/source-history.tar.gz", archive)
	t.Setenv("METIS_GENESIS_SOURCE_DIR", archive)
	img := testgenesis.Approved(t)
	dir := t.TempDir()
	if err := img.Install(dir); err != nil {
		t.Fatal(err)
	}
	n, err := metisnode.OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.ReplayDirectory(t.Context(), archive, 5, nil); err != nil {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = metisnode.OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	pool, err := txpool.New(n.InstalledView, common.Address{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	s, err := metisrpc.NewServer(n.InstalledView, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	client := rpc.DialInProc(s)
	defer client.Close()
	for height, number := range []uint64{31, 31, 31, 31, 63, 63} {
		var applied *metisrpc.AppliedOrigin
		var head *protocol.Head
		arg := hexutil.EncodeUint64(uint64(height))
		if err := client.Call(&head, "metis_getCommonHead", arg); err != nil {
			t.Fatal(err)
		}
		if err := client.Call(&applied, "metis_getAppliedOrigin", arg); err != nil {
			t.Fatal(err)
		}
		if applied == nil || head == nil || head.H != uint64(height) || applied.Head != *head || uint64(applied.BlockNumber) != number {
			t.Fatalf("H%d: %+v", height, applied)
		}
		genesisProjection := img.ParentProjection(img.Anchor())
		if applied.EthereumNetworkIdentity != common.Hash(genesisProjection[128:160]) || applied.AuthenticationVersion != common.Hash(genesisProjection[160:192]) {
			t.Fatal("wrong projection domain", height)
		}
		var calls execution.SystemCalls
		if err := client.Call(&calls, "metis_getSystemCalls", arg); err != nil {
			t.Fatal(err)
		}
		if calls.Head != *head {
			t.Fatal("system result at different head")
		}
		switch height {
		case 0, 2, 3, 5:
			if calls.Calls == nil || len(calls.Calls) != 0 {
				t.Fatal("unexpected system execution", height)
			}
		case 4:
			frozen := img.FrozenExecution()
			if len(calls.Calls) != 3 || calls.Calls[0].To != frozen.Origin || calls.Calls[0].ExecutionGas != 99_352 ||
				calls.Calls[0].StateGas != 587520 || calls.Calls[1].To != frozen.Escrow || calls.Calls[2].To != frozen.Hub {
				t.Fatal("wrong parent projection, KeyReveal price update or Hub call", calls)
			}
			want := append([]byte{0xa9, 0x85, 0xce, 0x16}, // setKeyRevealDAFee(uint256)
				common.LeftPadBytes(big.NewInt(224*execution.KeyRevealDAGas).Bytes(), 32)...)
			if setFee := calls.Calls[1]; !bytes.Equal(setFee.Input, want) || len(setFee.Output) != 0 {
				t.Fatalf("wrong KeyReveal price setter at H%d: %+v", height, setFee)
			}
		}
		var published *protocol.SourcePublication
		pubH := 0
		if number == 63 {
			pubH = 1
		}
		if err := client.Call(&published, "metis_getPublishedAnchor", hexutil.EncodeUint64(uint64(pubH)), applied.BlockHash); err != nil {
			t.Fatal(err)
		}
		if published == nil || published.StateRoot != applied.StateRoot || published.ExecutionTime != uint64(applied.Timestamp) {
			t.Fatal("projection differs from authenticated source", height)
		}
	}
	for _, method := range []string{"metis_getCommonHead", "metis_getAppliedOrigin", "metis_getSystemCalls"} {
		var unknown json.RawMessage
		if err := client.Call(&unknown, method, "0x6"); err != nil || string(unknown) != "null" {
			t.Fatal(method, unknown, err)
		}
	}
}
