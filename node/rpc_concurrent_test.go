package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

const (
	getBlockAccessListRPC    = "eth_getBlockAccessList"
	getBlockAccessListRawRPC = "eth_getBlockAccessListRaw"
)

func receiveRPCResult[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return *new(T)
	}
}

func TestConcurrentCommonHeadRPC(t *testing.T) {
	img := testgenesis.Approved(t)
	dir := t.TempDir()
	n := installed(t, dir, img)
	t.Cleanup(func() {
		if n != nil {
			_ = n.Close()
		}
	})
	validator := validatorSigner(t, t.TempDir(), 1)
	sequencer := sequencerSigner(t, t.TempDir(), 2)
	t.Cleanup(func() { _ = errors.Join(validator.Close(), sequencer.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	t.Cleanup(cancel)
	n.StartLogIndex()

	conflict := make(chan struct{}, 1)
	n.settlement.onConflict = func(raw []byte) error {
		conflict <- struct{}{}
		return n.persistSettlementConflict(raw)
	}

	p, err := txpool.New(n.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if p != nil {
			_ = p.Close()
		}
	})
	var pauseView atomic.Bool
	entered := make(chan protocol.Head)
	resume := make(chan struct{})
	server, err := metisrpc.NewServer(func() *chainview.View {
		view := n.InstalledView()
		if pauseView.Load() {
			select {
			case entered <- view.Head():
				select {
				case <-resume:
				case <-ctx.Done():
				}
			case <-ctx.Done():
			}
		}
		return view
	}, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	client := rpc.DialInProc(server)
	t.Cleanup(client.Close)

	type stateProof struct {
		AccountProof []hexutil.Bytes
		StorageProof []struct {
			Value hexutil.Big
			Proof []hexutil.Bytes
		}
	}
	type reply struct {
		data json.RawMessage
		err  error
	}
	call := func(method string, args ...any) reply {
		var out reply
		out.err = client.CallContext(ctx, &out.data, method, args...)
		return out
	}
	require := func(got reply) json.RawMessage {
		t.Helper()
		if got.err != nil {
			t.Fatal(got.err)
		}
		return got.data
	}
	async := func(method string, args ...any) <-chan reply {
		ch := make(chan reply, 1)
		go func() { ch <- call(method, args...) }()
		return ch
	}
	checkHead := func(want protocol.Head) {
		t.Helper()
		var got protocol.Head
		if err := json.Unmarshal(require(call("metis_getCommonHead")), &got); err != nil || got != want {
			t.Fatalf("common head %+v, want %+v (%v)", got, want, err)
		}
	}

	pauseImport := func(raw []byte, stages ...string) (<-chan string, chan<- struct{}, <-chan error) {
		t.Helper()
		reached := make(chan string)
		release := make(chan struct{})
		result := make(chan error, 1)
		done := make(chan struct{})
		installCtx, stop := context.WithCancel(ctx)
		go func() {
			defer close(done)
			n.runtime.coordinator.Lock()
			n.afterSync = func(stage string) {
				if slices.Contains(stages, stage) {
					select {
					case reached <- stage:
						select {
						case <-release:
						case <-installCtx.Done():
						}
					case <-installCtx.Done():
					}
				}
			}
			err := n.Import(installCtx, raw)
			n.afterSync = nil
			n.runtime.coordinator.Unlock()
			result <- err
		}()
		t.Cleanup(func() { stop(); <-done })
		return reached, release, result
	}
	unblock := func(release chan<- struct{}) {
		t.Helper()
		select {
		case release <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}

	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	from := crypto.PubkeyToAddress(key.PublicKey)
	contract := crypto.CreateAddress(from, 0)
	sign := func(nonce uint64, to *common.Address, data []byte) []byte {
		t.Helper()
		tx, err := types.SignNewTx(key, types.LatestSigner(img.Execution.Config), &types.DynamicFeeTx{
			ChainID: img.Execution.Config.ChainID, Nonce: nonce, To: to, Data: data, Gas: 5_000_000,
			GasTipCap: big.NewInt(3), GasFeeCap: big.NewInt(2_000_000_000),
		})
		if err != nil {
			t.Fatal(err)
		}
		enc, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return enc
	}
	// Read slot 1, then store, log, and return NUMBER.
	runtime := common.FromHex("0x6001545043805f555f5260205fa060205ff3")
	init := append([]byte{0x60, byte(len(runtime)), 0x60, 10, 0x5f, 0x39, 0x60, byte(len(runtime)), 0x5f, 0xf3}, runtime...)
	deployment, firstCall := sign(0, nil, init), sign(1, &contract, nil)
	firstHash := crypto.Keccak256Hash(firstCall)
	clock := testClock(n.Head().Time)
	produce := func(txs ...[]byte) ([]byte, protocol.Head) {
		t.Helper()
		raw, err := n.Produce(ctx, &clock, validator, sequencer, protocol.Quote{BidGwei: 10, Transactions: txs})
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeSignedRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		next, _, err := n.verify(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		return raw, next.head
	}

	verify := func(root common.Hash, key []byte, path []hexutil.Bytes) []byte {
		t.Helper()
		var nodes trienode.ProofList
		for _, node := range path {
			nodes = append(nodes, rlp.RawValue(node))
		}
		value, err := trie.VerifyProof(root, crypto.Keccak256(key), nodes.Set())
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	var installedEvents []uint64
	n.OnExecutionHead = func(_ uint64, height uint64) { installedEvents = append(installedEvents, height) }
	genesis := n.Head()
	raw, first := produce(deployment, firstCall)
	reached, release, installed := pauseImport(raw, "execution", "consensus")
	for _, stage := range []string{"execution", "consensus"} {
		if got := receiveRPCResult(t, ctx, reached); got != stage {
			t.Fatalf("paused at %q, want %q", got, stage)
		}
		head := async("metis_getCommonHead")
		block := async("eth_getBlockByHash", first.ExecutionHash, false)
		receipt := async("eth_getTransactionReceipt", firstHash)
		logs := async("eth_getLogs", map[string]any{"blockHash": first.ExecutionHash})
		proof := async("eth_getProof", contract, []string{"0x0"}, "latest")
		for _, q := range []struct {
			method string
			arg    common.Hash
			want   string
		}{
			{"debug_traceBlockByHash", first.ExecutionHash, "unknown execution block"},
			{"debug_traceTransaction", firstHash, "unknown installed transaction"},
		} {
			if got := call(q.method, q.arg); got.err == nil || !strings.Contains(got.err.Error(), q.want) {
				t.Fatalf("%s exposed staged trace: %+v", stage, got)
			}
		}
		var seen protocol.Head
		if err := json.Unmarshal(require(receiveRPCResult(t, ctx, head)), &seen); err != nil || seen != genesis {
			t.Fatalf("%s saw uninstalled head %+v (%v)", stage, seen, err)
		}
		for _, result := range []<-chan reply{block, receipt} {
			if got := require(receiveRPCResult(t, ctx, result)); string(got) != "null" {
				t.Fatalf("%s exposed staged block or receipt: %s", stage, got)
			}
		}
		for _, method := range []string{getBlockAccessListRPC, getBlockAccessListRawRPC} {
			for _, ref := range []string{first.ExecutionHash.Hex(), hexutil.EncodeUint64(first.E), "latest"} {
				if got := require(call(method, ref)); string(got) != "null" {
					t.Fatalf("%s exposed staged BAL through %s %s: %s", stage, method, ref, got)
				}
			}
		}
		if got := receiveRPCResult(t, ctx, logs); got.err == nil || !strings.Contains(got.err.Error(), "unknown execution block") {
			t.Fatalf("%s exposed staged logs: %+v", stage, got)
		}
		var account stateProof
		if err := json.Unmarshal(require(receiveRPCResult(t, ctx, proof)), &account); err != nil || len(account.StorageProof) != 1 || account.StorageProof[0].Value.ToInt().Sign() != 0 {
			t.Fatalf("%s exposed staged storage: %+v (%v)", stage, account, err)
		}
		if opening := verify(genesis.ExecutionRoot, contract[:], account.AccountProof); opening != nil {
			t.Fatalf("%s returned an account outside Genesis: %x", stage, opening)
		}
		unblock(release)
	}
	if err := receiveRPCResult(t, ctx, installed); err != nil {
		t.Fatal(err)
	}
	checkHead(first)
	requireLogIndex(t, n, genesis.E)
	wantBAL := rawdb.ReadAccessListRLP(n.el, first.ExecutionHash, first.E)
	for _, ref := range []any{"latest", first.ExecutionHash, hexutil.EncodeUint64(first.E), rpc.BlockNumberOrHashWithHash(first.ExecutionHash, true)} {
		var got hexutil.Bytes
		if err := json.Unmarshal(require(call(getBlockAccessListRawRPC, ref)), &got); err != nil || !bytes.Equal(got, wantBAL) || crypto.Keccak256Hash(got) != *n.CurrentHeader().BlockAccessListHash {
			t.Fatalf("raw BAL at %v does not match stored bytes and header (%v)", ref, err)
		}
	}
	type accountAccess struct {
		Address        common.Address
		StorageChanges []struct {
			Key     common.Hash
			Changes []struct {
				Index string
				Value common.Hash
			}
		}
		StorageReads []common.Hash
		NonceChanges []struct{ Index, Value string }
		CodeChanges  []struct{ Index, Code string }
	}
	var accounts []accountAccess
	if err := json.Unmarshal(require(call(getBlockAccessListRPC, first.ExecutionHash)), &accounts); err != nil {
		t.Fatal(err)
	}
	contractIndex := slices.IndexFunc(accounts, func(a accountAccess) bool { return a.Address == contract })
	if contractIndex < 0 {
		t.Fatal("missing contract in JSON BAL")
	}
	access := accounts[contractIndex]
	if !slices.Equal(access.StorageReads, []common.Hash{{31: 1}}) || len(access.StorageChanges) != 1 || access.StorageChanges[0].Key != (common.Hash{}) ||
		len(access.StorageChanges[0].Changes) != 1 || access.StorageChanges[0].Changes[0].Index != "0x2" || access.StorageChanges[0].Changes[0].Value != common.BigToHash(new(big.Int).SetUint64(first.E)) ||
		!slices.Equal(access.NonceChanges, []struct{ Index, Value string }{{"0x1", "0x1"}}) ||
		!slices.Equal(access.CodeChanges, []struct{ Index, Code string }{{"0x1", hexutil.Encode(runtime)}}) {
		t.Fatalf("unexpected contract BAL: %+v", access)
	}
	var receipt metisrpc.FeeReceipt
	if err := json.Unmarshal(require(call("eth_getTransactionReceipt", firstHash)), &receipt); err != nil || receipt.BlockHash != first.ExecutionHash {
		t.Fatalf("published receipt %+v (%v)", receipt, err)
	}

	if receipt.Status != 1 {
		t.Fatalf("first transaction at contract failed: %+v", receipt)
	}
	if err := json.Unmarshal(require(call("eth_getTransactionReceipt", crypto.Keccak256Hash(deployment))), &receipt); err != nil ||
		receipt.Status != 1 || receipt.ContractAddress == nil || *receipt.ContractAddress != contract {
		t.Fatalf("deployment receipt %+v, want contract %s (%v)", receipt, contract, err)
	}
	// The second transaction runs code installed by the first in this NORMAL.
	traceConfig := map[string]any{"tracer": "callTracer", "tracerConfig": map[string]bool{"withLog": true}}
	type callFrame struct {
		Type   string
		To     common.Address
		Output hexutil.Bytes
		Calls  []struct {
			Type   string
			To     common.Address
			Output hexutil.Bytes
		}
	}
	var frames []struct {
		TxHash common.Hash
		Result callFrame
	}
	blockTrace := require(call("debug_traceBlockByHash", first.ExecutionHash, traceConfig))
	if got := require(call("debug_traceBlockByNumber", hexutil.Uint64(first.E), traceConfig)); !bytes.Equal(got, blockTrace) {
		t.Fatalf("number and hash traces differ: %s vs %s", got, blockTrace)
	}
	word := common.BigToHash(new(big.Int).SetUint64(first.E))
	if err := json.Unmarshal(blockTrace, &frames); err != nil || len(frames) != 2 ||
		frames[0].TxHash != crypto.Keccak256Hash(deployment) || frames[0].Result.Type != "CREATE" || frames[0].Result.To != contract ||
		frames[1].TxHash != firstHash || frames[1].Result.Type != "CALL" || !bytes.Equal(frames[1].Result.Output, word[:]) {
		t.Fatalf("unexpected block trace: %s (%v)", blockTrace, err)
	}
	for _, tc := range []struct {
		config map[string]any
		output []byte
	}{
		{traceConfig, word[:]},
		{map[string]any{"tracer": "callTracer", "txIndex": "0x0"}, nil},
		{map[string]any{"tracer": "callTracer", "txIndex": "0x1"}, word[:]},
	} {
		var frame callFrame
		got := require(call("debug_traceCall", map[string]any{"to": contract}, first.ExecutionHash, tc.config))
		if err := json.Unmarshal(got, &frame); err != nil || !bytes.Equal(frame.Output, tc.output) {
			t.Fatalf("simulation %v: %s (%v)", tc.config, got, err)
		}
	}
	// CREATE initcode CALLs the installed contract, which returns NUMBER.
	nested := append(common.FromHex("0x5f5f5f5f5f73"), contract[:]...)
	nested = append(nested, common.FromHex("0x5af1505f5ff3")...)
	var nestedFrame callFrame
	nestedTrace := require(call("debug_traceCall", map[string]any{"data": hexutil.Bytes(nested)}, first.ExecutionHash, traceConfig))
	if err := json.Unmarshal(nestedTrace, &nestedFrame); err != nil || nestedFrame.Type != "CREATE" ||
		len(nestedFrame.Calls) != 1 || nestedFrame.Calls[0].Type != "CALL" || nestedFrame.Calls[0].To != contract ||
		!bytes.Equal(nestedFrame.Calls[0].Output, word[:]) {
		t.Fatalf("nested creation: %s (%v)", nestedTrace, err)
	}
	checkHead(first)
	receipts := rawdb.ReadRawReceipts(n.el, first.ExecutionHash, first.E)
	receipts[0].Status = types.ReceiptStatusFailed
	rawdb.WriteReceipts(n.el, first.ExecutionHash, first.E, receipts)
	for _, got := range []reply{
		call("debug_traceBlockByHash", first.ExecutionHash, traceConfig),
		call("debug_traceTransaction", firstHash, traceConfig),
		call("debug_traceCall", map[string]any{"to": contract}, first.ExecutionHash, map[string]string{"txIndex": "0x1"}),
	} {
		if got.err == nil || !strings.Contains(got.err.Error(), "trace replay differs from installed transaction receipt at index 0") {
			t.Fatalf("trace accepted a substituted prefix receipt: %+v", got)
		}
	}
	receipts[0].Status = types.ReceiptStatusSuccessful
	rawdb.WriteReceipts(n.el, first.ExecutionHash, first.E, receipts)
	// Admission and the pending read run concurrently. After admission, the next
	// nonce includes the queued transaction even while the next block is uninstalled.
	secondCall := sign(2, &contract, nil)
	secondHash := crypto.Keccak256Hash(secondCall)
	raw, second := produce(secondCall)
	submit := async("eth_sendRawTransaction", hexutil.Bytes(secondCall))
	pending := async("eth_getTransactionCount", from, "pending")
	if got := string(require(receiveRPCResult(t, ctx, pending))); got != "\"0x2\"" && got != "\"0x3\"" {
		t.Fatalf("concurrent pending nonce %s", got)
	}
	if got := require(receiveRPCResult(t, ctx, submit)); string(got) != strconv.Quote(secondHash.Hex()) {
		t.Fatalf("submitted hash %s, want %s", got, secondHash)
	}
	if got := string(require(call("eth_getTransactionCount", from, "pending"))); got != "\"0x3\"" {
		t.Fatalf("pending nonce after admission %s", got)
	}

	requests := []struct {
		method string
		args   []any
		want   json.RawMessage
		result <-chan reply
	}{
		{method: "eth_getProof", args: []any{contract, []string{"0x0"}, "latest"}},
		{method: "eth_getLogs", args: []any{map[string]any{"address": contract, "fromBlock": "earliest", "toBlock": "latest"}}},
		{method: "eth_feeHistory", args: []any{"0x2", "latest", []float64{50}}},
		{method: "eth_call", args: []any{map[string]any{"to": contract}, "latest"}},
		{method: "eth_gasPrice"},
		{method: "metis_getCustody"},
		{method: "debug_traceBlockByNumber", args: []any{"latest", traceConfig}},
		{method: "debug_traceCall", args: []any{map[string]any{"to": contract}, "latest", traceConfig}},
		{method: getBlockAccessListRPC, args: []any{"latest"}},
		{method: getBlockAccessListRawRPC, args: []any{"latest"}},
	}
	for i := range requests {
		req := &requests[i]
		req.want = require(call(req.method, req.args...))
	}
	var proof stateProof
	if err := json.Unmarshal(requests[0].want, &proof); err != nil {
		t.Fatal(err)
	}
	var account types.StateAccount
	if err := rlp.DecodeBytes(verify(first.ExecutionRoot, contract[:], proof.AccountProof), &account); err != nil {
		t.Fatal(err)
	}
	var slot common.Hash
	var stored []byte
	if len(proof.StorageProof) != 1 {
		t.Fatalf("expected one storage proof, got %d", len(proof.StorageProof))
	}
	storageProof := proof.StorageProof[0]
	if err := rlp.DecodeBytes(verify(account.Root, slot[:], storageProof.Proof), &stored); err != nil ||
		new(big.Int).SetBytes(stored).Uint64() != first.E || storageProof.Value.ToInt().Uint64() != first.E {
		t.Fatalf("pinned proof did not open first block storage: %x (%v)", stored, err)
	}
	var firstLogs []*types.Log
	if err := json.Unmarshal(requests[1].want, &firstLogs); err != nil || len(firstLogs) != 1 || firstLogs[0].BlockHash != first.ExecutionHash {
		t.Fatalf("first logs %+v (%v)", firstLogs, err)
	}
	if got := string(requests[3].want); got != strconv.Quote(common.BigToHash(new(big.Int).SetUint64(first.E)).Hex()) {
		t.Fatalf("first simulation %s", got)
	}

	pauseView.Store(true)
	for i := range requests {
		req := &requests[i]
		req.result = async(req.method, req.args...)
		if got := receiveRPCResult(t, ctx, entered); got != first {
			t.Fatalf("pinned %+v, want %+v", got, first)
		}
	}
	// Both trace slots are occupied by pinned requests. Access-list simulation
	// must share that budget and decline before trying to read its own view.
	busyCtx, cancelBusy := context.WithTimeout(ctx, time.Second)
	var list json.RawMessage
	err = client.CallContext(busyCtx, &list, "eth_createAccessList", map[string]any{"to": contract})
	cancelBusy()
	if err == nil || err.Error() != "trace or access list service busy" {
		t.Fatalf("access list did not share the trace budget: %s (%v)", list, err)
	}
	transaction := async("eth_getTransactionByHash", secondHash)
	if got := receiveRPCResult(t, ctx, entered); got != first {
		t.Fatalf("transaction lookup pinned %+v, want %+v", got, first)
	}
	reached, release, installed = pauseImport(raw, "execution")
	if got := receiveRPCResult(t, ctx, reached); got != "execution" {
		t.Fatalf("second block paused at %q", got)
	}
	requireLogIndex(t, n, genesis.E)
	unblock(release)
	if err := receiveRPCResult(t, ctx, installed); err != nil {
		t.Fatal(err)
	}
	requireLogIndex(t, n, genesis.E)
	pauseView.Store(false)
	close(resume)
	for _, req := range requests {
		if got := require(receiveRPCResult(t, ctx, req.result)); !bytes.Equal(got, req.want) {
			t.Fatalf("%s changed its pinned result: %s, want %s", req.method, got, req.want)
		}
		if got := require(call(req.method, req.args...)); bytes.Equal(got, req.want) {
			t.Fatalf("%s new request retained the old view", req.method)
		}
	}
	var found struct{ BlockHash common.Hash }
	if err := json.Unmarshal(require(receiveRPCResult(t, ctx, transaction)), &found); err != nil || found.BlockHash != second.ExecutionHash {
		t.Fatalf("transaction missed at publication: %+v (%v)", found, err)
	}
	if !slices.Equal(installedEvents, []uint64{first.E, second.E}) {
		t.Fatalf("published execution heads %v", installedEvents)
	}
	checkHead(second)

	// A certified conflict in already installed history is detected while a
	// CL-only import is paused. The halt serializes after that installation.
	raw, err = n.ProduceBlock(ctx, &clock, validator, Production{Offers: []consensus.Offer{{Index: 0, Signer: sequencer, Input: protocol.Quote{BidGwei: 10},
		Deliver: func(ctx context.Context, selection protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
			return consensus.Delivery{WindowClosed: true}, clock.WaitUntil(ctx, selection.Selection.RevealDeadline)
		},
	}}})

	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil || record.Header.Kind != uint8(protocol.NoReveal) {
		t.Fatalf("CL-only fixture %+v (%v)", record, err)
	}
	wrong := first
	wrong.ExecutionRoot[0] ^= 1
	settlement := protocol.SettlementFacts{
		Network: n.image.NetworkInstanceID(), Genesis: genesis.BlockID, Instance: common.Hash{1},
		CanonicalView: common.Hash{2}, SafeView: common.Hash{3}, Safe: new(first.BlockAnchor()), SafeID: common.Hash{5},
		Finalized: new(first.BlockAnchor()), FinalizedID: common.Hash{4},
	}
	writeSettlement := func() {
		t.Helper()
		candidate := settlement
		// Simulate a new verifier result while the writer is deliberately
		// paused. Only the diagnostic RPC below opens the injected conflict.
		o := &settlementObservation{facts: candidate, tip: &first}
		if candidate.Safe.H == first.H {
			o.safe = &first
		} else {
			o.safe = &second
		}
		n.settlement.current.Store(o)
	}
	writeSettlement()
	reached, release, installed = pauseImport(raw, "consensus")
	if got := receiveRPCResult(t, ctx, reached); got != "consensus" {
		t.Fatalf("CL-only pause at %s", got)
	}
	var safe struct{ Hash common.Hash }
	if err := json.Unmarshal(require(call("eth_getBlockByNumber", "safe", false)), &safe); err != nil || safe.Hash != first.ExecutionHash {
		t.Fatalf("safe block while install paused: %+v (%v)", safe, err)
	}
	for _, safeAnchor := range []*protocol.Head{&first, &second} {
		settlement.Safe = new(safeAnchor.BlockAnchor())
		writeSettlement()
		for _, query := range []struct {
			tag  string
			head protocol.Head
		}{{"safe", *safeAnchor}, {"finalized", first}} {
			got := require(call("eth_getLogs", map[string]any{"address": contract, "fromBlock": "earliest", "toBlock": query.tag}))
			var logs []*types.Log
			if err := json.Unmarshal(got, &logs); err != nil || len(logs) != int(query.head.E-genesis.E) ||
				logs[len(logs)-1].BlockHash != query.head.ExecutionHash {
				t.Fatalf("%s logs at E%d: %s (%v)", query.tag, query.head.E, got, err)
			}
		}
		for _, method := range []string{getBlockAccessListRPC, getBlockAccessListRawRPC} {
			for _, query := range []struct {
				tag  string
				hash common.Hash
			}{{"safe", safeAnchor.ExecutionHash}, {"finalized", first.ExecutionHash}} {
				want := require(call(method, query.hash))
				if got := require(call(method, query.tag)); !bytes.Equal(got, want) {
					t.Fatalf("%s %s returned %s, want BAL for %s", method, query.tag, got, query.hash)
				}
			}
		}
	}
	settlement.Finalized = new(wrong.BlockAnchor())
	writeSettlement()
	halt := async("metis_getSettlementHeads")
	receiveRPCResult(t, ctx, conflict)
	checkHead(second)
	if found, err := storage.HasConflictEvidence(n.cl); err != nil || found {
		t.Fatalf("halt evidence before installation released: %v (%v)", found, err)
	}
	unblock(release)
	if err := receiveRPCResult(t, ctx, installed); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(installedEvents, []uint64{first.E, second.E}) {
		t.Fatalf("CL-only installation published execution head: %v", installedEvents)
	}
	if got := receiveRPCResult(t, ctx, halt); got.err == nil || !strings.Contains(got.err.Error(), consensus.ErrSafetyHalt.Error()) {
		t.Fatalf("settlement did not halt: %+v", got)
	}
	next := n.InstalledView().Head()
	if next.H != second.H+1 || next.ConsensusRoot != record.Header.ConsensusRoot || next.BlockID == second.BlockID ||
		next.E != second.E || next.ExecutionHash != second.ExecutionHash || next.ExecutionRoot != second.ExecutionRoot {
		t.Fatalf("incorrect CL-only publication: %+v, parent %+v", next, second)
	}
	checkHead(next)
	requireLogIndex(t, n, genesis.E)
	if evidence, err := storage.ReadConflictEvidence(n.cl); err != nil || !bytes.Contains(evidence, []byte(wrong.ExecutionRoot.Hex())) {
		t.Fatalf("missing conflict evidence: %s (%v)", evidence, err)
	}
	client.Close()
	server.Stop()
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	p = nil
	indexed, ok, err := rawdb.ReadFilterMapsRange(n.el)
	if err != nil || !ok || !indexed.HeadIndexed || indexed.BlocksAfterLast != next.E+1 {
		t.Fatalf("durable filter maps before restart: %+v (%v, %v)", indexed, ok, err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	recoveredIndex, ok, err := rawdb.ReadFilterMapsRange(n.el)
	if err != nil || !ok || recoveredIndex != indexed {
		t.Fatalf("durable filter maps after restart: %+v (%v, %v)", recoveredIndex, ok, err)
	}
	n.StartLogIndex()
	requireLogIndex(t, n, genesis.E)
	if !n.Halted() || n.InstalledView().Head() != next || !errors.Is(n.Import(ctx, raw), consensus.ErrSafetyHalt) {
		t.Fatal("recovered node did not retain the published head and safety halt")
	}
}
