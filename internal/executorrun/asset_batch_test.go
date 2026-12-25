package executorrun

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txmanager"
)

func assetEpoch(t *testing.T, chainID int64, count uint64) (bridge.SourceDomain, bridge.Segment, []common.Hash, *imt.Epoch) {
	t.Helper()
	var vectors []struct{ Canonical hexutil.Bytes }
	b, err := os.ReadFile("../../spec/testvectors/bridge/asset.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &vectors); err != nil {
		t.Fatal(err)
	}
	d := bridge.SourceDomain{
		SourceChainId: big.NewInt(1), SourceNetworkInstanceId: common.Hash{31: 2},
		TargetChainId: big.NewInt(chainID), TargetNetworkInstanceId: common.Hash{31: 4},
		OutboxInstanceId: common.Hash{31: 5}, BridgeVersion: 1, Direction: bridge.EthereumToMetis,
	}
	domain, err := d.Hash()
	if err != nil {
		t.Fatal(err)
	}
	capacity := max(uint64(300), count)
	tree, err := imt.NewEpoch(capacity)
	if err != nil {
		t.Fatal(err)
	}
	var segment bridge.Segment
	var ids []common.Hash
	for i := range count {
		raw := bytes.Clone(vectors[0].Canonical)
		_, c, err := bridge.DecodeAppended(d, i, raw)

		if err != nil {
			t.Fatal(err)
		}
		if err = tree.Append(c.Leaf); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c.MessageID)
		segment.Range.Envelopes = append(segment.Range.Envelopes, raw)
	}
	segment.Root.Identity = bridge.RootIdentity{
		SourceDomain: domain, OutboxInstanceId: d.OutboxInstanceId, BridgeVersion: 1,
		EpochCapacity: capacity, EpochCount: count, RootGlobalCount: count, Root: tree.Root(),
	}
	aux, err := tree.RangeProof(count, 0, count)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range aux {
		segment.Range.AuxiliaryHashes = append(segment.Range.AuxiliaryHashes, node)
	}
	return d, segment, ids, tree
}

func TestAssetBatchIdentity(t *testing.T) {
	const count = 513
	d, segment, ids, _ := assetEpoch(t, 3, count)

	data, err := bridge.EncodeBatch([]bridge.Segment{segment})
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := common.Address{19: 1}
	w := worker{cfg: scheduler.Configuration{Source: d, EpochCapacity: count, Dispatcher: dispatcher}, batchMethod: bridge.ExecuteMessagesMethod()}
	task := scheduler.Task{Call: scheduler.Prepared{To: dispatcher, Data: data}}
	permission := scheduler.Permission{Tasks: []scheduler.Task{task}}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	request := types.NewTx(&types.DynamicFeeTx{To: &dispatcher, ChainID: d.TargetChainId, Data: data, Gas: 1000000})
	tx, err := types.SignTx(request, types.LatestSignerForChainID(d.TargetChainId), key)
	if err != nil {
		t.Fatal(err)
	}
	manual, err := w.permittedMessages(permission, txmanager.Intent{Messages: ids}, tx)
	if err != nil {
		t.Fatal(err)
	}
	members, indexed, err := w.decodeIndexedCall(tx, ids)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := w.recordedMessages(tx, ids)
	if err != nil {
		t.Fatal(err)
	}
	for i := range count {
		if members[i].id != ids[i] || !bytes.Equal(members[i].raw, segment.Range.Envelopes[i]) {
			t.Fatal("indexed position changed", i)
		}
		for _, msg := range []bridge.Message{manual[i], indexed[i], saved[i]} {
			if msg.SourceNonce != uint64(i) || msg.ID != ids[i] || !bytes.Equal(msg.Payload, segment.Range.Envelopes[i][128:]) {
				t.Fatal("changed message", i)
			}
		}
	}
	// With the compact ABI, 513 raw asset archives already exceed the pool limit.

	if _, err := w.checkBudget(t.Context(), protocol.Head{}, permission, request); !errors.Is(err, errWaiting) || !strings.Contains(err.Error(), "public pool byte limit") {
		t.Fatal("oversized public transaction", err)
	}
	reversed := append([]common.Hash(nil), ids...)
	reversed[0], reversed[1] = reversed[1], reversed[0]
	if _, _, err = w.decodeIndexedCall(tx, reversed); !errors.Is(err, txmanager.ErrBusy) {
		t.Fatal("reordered indexed intent", err)
	}
	if _, err = w.recordedMessages(tx, reversed); err == nil {
		t.Fatal("reordered recorded intent accepted")
	}
}

func TestPreparedBatchPolicy(t *testing.T) {
	source, segment, ids, _ := assetEpoch(t, 3, 2)
	batch, err := bridge.BuildBatch([]bridge.Segment{segment})
	if err != nil {
		t.Fatal(err)
	}
	cfg := scheduler.Configuration{Dispatcher: common.Address{42}, Source: source, EpochCapacity: segment.Root.Identity.EpochCapacity}
	w := worker{cfg: cfg, batchMethod: bridge.ExecuteMessagesMethod()}
	intent := txmanager.Intent{Messages: ids}
	for _, tc := range []struct {
		name       string
		gasFloor   uint64
		requireAll bool
		rejection  string
	}{
		{name: "strict", requireAll: true, rejection: "requireAll=false"},
		{name: "raised gas", gasFloor: 1, rejection: "original target gas"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch.GasFloor, batch.RequireAll = tc.gasFloor, tc.requireAll
			data, err := batch.Calldata()
			if err != nil {
				t.Fatal(err)
			}
			task := scheduler.Task{Call: scheduler.Prepared{To: cfg.Dispatcher, Data: data}}
			p := scheduler.Permission{Tasks: []scheduler.Task{task}}
			tx := types.NewTx(&types.DynamicFeeTx{To: &cfg.Dispatcher, ChainID: source.TargetChainId, Data: data})
			// A replacement can carry the same ordered IDs and exact permission
			// bytes while changing how the Dispatcher treats a skipped member.
			if _, err := w.permittedMessages(p, intent, tx); err == nil || !strings.Contains(err.Error(), tc.rejection) {
				t.Fatalf("expected %q, got %v", tc.rejection, err)
			}
		})
	}
}

// Seed just the published epoch, canonical bytes and tiles. The scheduler reads
// these through the regular index and verifies each proof against the cached root.
func assetEpochIndex(t *testing.T, segment bridge.Segment, tree *imt.Epoch) string {
	t.Helper()
	dir := t.TempDir()
	db, err := pebble.Open(dir, &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := db.NewBatch()
	root := segment.Root.Identity
	key := func(prefix string, n uint64) []byte {
		return binary.BigEndian.AppendUint64(append([]byte(prefix), root.SourceDomain[:]...), n)
	}
	for i, raw := range segment.Range.Envelopes {
		if err = b.Set(key("tree/envelope/", uint64(i)), raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Set(binary.BigEndian.AppendUint64(key("tree/epoch/", 0), 1), encoded, nil); err != nil {
		t.Fatal(err)
	}
	err = imt.WalkDelta(root.EpochCount, [imt.Depth / imt.TileHeight]uint64{}, func(imt.Tile) (bool, error) { return false, nil }, func(tile imt.Tile) error {
		value, err := tree.Bytes(tile)
		if err != nil {
			return err
		}
		return b.Set(binary.BigEndian.AppendUint64(append(key("tree/tile/", 0), tile.Level), tile.Index), value, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Only the destination view and NORMAL estimate are fixtures. Use a real
// account journal, queue, local signer and Geth pool for submission and restart.
type assetBatchRPC struct {
	reserveRPC
	header       *types.Header
	cacheCall    []byte
	calls        atomic.Uint64
	advanceAfter uint64
	next         *types.Header
}

func (r *assetBatchRPC) Call(ctx context.Context, call struct{ Input hexutil.Bytes }, block rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	r.calls.Add(1)
	if block.BlockHash != nil && *block.BlockHash == r.head && bytes.Equal(call.Input, r.cacheCall) {
		result := make([]byte, 32)
		result[31] = 1
		return result, nil
	}
	return r.reserveRPC.Call(ctx, call, block)
}

func (r *assetBatchRPC) GetCode(_ common.Address, block rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if block.BlockHash == nil || *block.BlockHash != r.head {
		return nil, errors.New("unpinned code read")
	}
	return hexutil.Bytes{0}, nil
}

func (r *assetBatchRPC) GetBalance(_ common.Address, block rpc.BlockNumberOrHash) (*hexutil.Big, error) {
	if block.BlockHash == nil || *block.BlockHash != r.head {
		return nil, errors.New("unpinned balance read")
	}
	return (*hexutil.Big)(big.NewInt(params.Ether)), nil
}

func (r *assetBatchRPC) MaxPriorityFeePerGas() hexutil.Uint64 { return params.GWei }
func (r *assetBatchRPC) GetBlockByHash(hash common.Hash, _ bool) *types.Header {
	if r.next != nil && r.next.Hash() == hash {
		return r.next
	}
	return r.header
}

func (r *assetBatchRPC) GetCommonHead() protocol.Head {
	if r.next != nil && r.calls.Load() >= r.advanceAfter {
		return protocol.Head{
			E: r.next.Number.Uint64(), ExecutionHash: r.next.Hash(), ExecutionRoot: r.next.Root,
			BlockID: common.Hash{2}, Time: r.next.Time,
		}
	}
	return protocol.Head{
		E: r.header.Number.Uint64(), ExecutionHash: r.head, ExecutionRoot: r.header.Root,
		BlockID: common.Hash{1}, Time: r.header.Time,
	}
}

func (r *assetBatchRPC) GetDAFeeConfig(_ hexutil.Uint64) protocol.DAFeeConfig {
	price := uint64(1)
	return protocol.DAFeeConfig{
		Source:          protocol.SourcePublication{Head: r.GetCommonHead()},
		ProtocolVersion: 1, ExecutionTime: r.header.Time + 1, PriceWei: &price,
	}
}

func (r *assetBatchRPC) EstimateTransactionFees(sender common.Address, raw hexutil.Bytes) (metisrpc.FeeEstimate, error) {
	var tx types.Transaction
	if err := tx.UnmarshalBinary(raw); err != nil {
		return metisrpc.FeeEstimate{}, err
	}
	// Apply the simulated pool's calldata gas floor before signing, even
	// though this fixture does not run the destination contracts.
	rules := params.AllDevChainProtocolChanges.Rules(r.header.Number, true, r.header.Time)
	if _, _, err := core.CheckIntrinsicGas(tx.Data(), tx.AccessList(), tx.SetCodeAuthorizations(), sender, tx.To(), uint256.MustFromBig(tx.Value()), tx.Gas(), rules, false); err != nil {
		return metisrpc.FeeEstimate{}, err
	}
	units, err := execution.MeterDA(&tx, protocol.V1Rules().DAEnvelopeUnits)
	if err != nil {
		return metisrpc.FeeEstimate{}, err
	}
	fee := new(big.Int).SetUint64(units)
	cost := (*hexutil.Big)(new(big.Int).Add(tx.Cost(), fee))
	next := hexutil.Uint64(r.header.Time + 1)
	return metisrpc.FeeEstimate{
		Parent: r.GetCommonHead().BlockID, Height: 1, ProtocolVersion: 1, ProductionSource: "auction", Coinbase: common.Address{7},
		EstimatedOpenTime: next, ExecutionTime: next, Gas: hexutil.Uint64(tx.Gas()),
		ExecutionBudget: (*hexutil.Big)(tx.Cost()), DAGasUsed: hexutil.Uint64(units), DAGasPrice: 1, DAFee: (*hexutil.Big)(fee), Total: cost, Required: cost,
	}, nil
}

func checkSignedAssetBatch(t *testing.T, w *worker, raw []byte, want []common.Hash, payload []byte) {
	t.Helper()
	var signed types.Transaction
	if err := signed.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	envelopes, err := w.recordedMessages(&signed, want)
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range envelopes {
		if e.ID != want[i] || !bytes.Equal(e.Payload, payload) {
			t.Fatal("signed batch lost original position or route", i)
		}
	}
}

// A signature saved by an earlier worker still needs reconciliation. Changing
// the permission to Indexed must not make the strict bytes eligible for replay.
func checkStrictRecovery(t *testing.T, w *worker, view txmanager.View, permit scheduler.Permission, ids []common.Hash, payload []byte) {
	t.Helper()
	ctx := t.Context()
	intent := txmanager.Intent{Purpose: purpose, ProtocolVersion: w.cfg.ProtocolVersion, Authorization: permit.Authorization, Messages: ids}
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID: w.cfg.Domain.ChainID, To: &w.cfg.Dispatcher, Data: permit.Tasks[0].Call.Data,
		Gas: permit.GasLimit, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(3 * params.GWei),
	})
	head, _, err := w.head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	interrupted := errors.New("stop after strict signature")
	submission := txmanager.Submission{
		Manager: w.manager,
		BeforeBroadcast: func(context.Context, *types.Transaction) (txmanager.View, error) {
			return view, interrupted
		},
		Authorize: func(context.Context, txmanager.View, txmanager.Intent, *types.Transaction) (*txmanager.SpendingApproval, error) {
			return w.checkBudget(ctx, head, permit, tx)
		},
	}
	hash, err := submission.Submit(ctx, view, intent, tx, false)
	if !errors.Is(err, interrupted) || hash == (common.Hash{}) {
		t.Fatal("expected a durable signature before broadcast", err)
	}
	run := func(id string, action txmanager.Action, permission scheduler.Permission) error {
		t.Helper()
		w.permit = archiveWriter(t)("permission.json", permission)
		op := txmanager.Operation{Action: action, Apply: true, ExpectedHash: hash, ID: id}
		p, err := w.operationPermission(op)
		if err != nil {
			return err
		}
		return w.manager.Apply(op, p.Authorization, io.Discard, func(out io.Writer) error {
			return w.runOperation(ctx, out, op, p)
		})
	}
	if err := run("strict-replacement", txmanager.Replace, permit); err == nil || !strings.Contains(err.Error(), "requireAll=false") {
		t.Fatal("expected strict replacement rejection", err)
	}
	indexed := permit
	indexed.Indexed, indexed.Tasks = true, nil
	w.cfg.MaxRetrySeconds = 1
	w.cfg.Indexed = &scheduler.IndexConfig{Queue: t.TempDir(), RetrySeconds: 1}
	if err := run("indexed-replay", txmanager.Replay, indexed); err == nil || !strings.Contains(err.Error(), "requireAll=false") {
		t.Fatal("expected strict rebroadcast rejection", err)
	}
	record, err := w.manager.Record(0)
	if err != nil || len(record.Versions) != 1 || record.Versions[0].Hash != hash || record.HasBroadcastAttempt() {
		t.Fatal("recovery changed the saved signature or attempted a broadcast", err)
	}
	checkSignedAssetBatch(t, w, record.Versions[0].Raw, ids, payload)

	// The operator can explicitly authorize ordinary delivery at the same nonce.
	batch, err := bridge.BatchInputs(w.batchMethod, tx.Data())
	if err != nil {
		t.Fatal(err)
	}
	batch.RequireAll = false
	permit.Tasks[0].Call.Data, err = batch.Calldata()
	if err != nil {
		t.Fatal(err)
	}
	if err := run("ordinary-replacement", txmanager.Replace, permit); err != nil {
		t.Fatal(err)
	}
	updated, err := w.manager.Record(0)
	if err != nil || len(updated.Versions) != 2 || updated.Versions[0].Hash != hash || updated.Versions[1].Attempts != 1 {
		t.Fatal("missing ordinary replacement or lost original signature", err)
	}
	replacement, err := updated.Versions[1].Request()
	if err != nil || !bytes.Equal(replacement.Data(), permit.Tasks[0].Call.Data) {
		t.Fatal("replacement differs from the authorized ordinary batch", err)
	}
}

func TestBatchTransactionBytes(t *testing.T) {
	// Measure the actual type-2 framing at this nonce and price. Both
	// calldata lengths fit in 128 KiB, but only one leaves room to sign.
	const poolBytes = 128 << 10
	request := types.DynamicFeeTx{
		ChainID: big.NewInt(1337), Nonce: 256, Gas: 9_000_000,
		GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(5 * params.GWei),
		To: &common.Address{42}, Data: make([]byte, poolBytes),
	}
	raw, err := types.NewTx(&request).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	framing := len(raw) - len(request.Data)
	request.Data = request.Data[:poolBytes-framing-65]
	if err := checkBatchBytes(types.NewTx(&request), 0); err != nil {
		t.Fatal(err)
	}
	request.Data = append(request.Data, 0)
	if err := checkBatchBytes(types.NewTx(&request), 0); !errors.Is(err, batchByteExcess(1)) {
		t.Fatalf("expected a one-byte transaction excess, got %v", err)
	}
}

func TestAssetBatchSubmission(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		count, limit, gas                 uint64
		calldata, advanceAfter            uint64
		manual, disableOdd, rejectAdvance bool
		strict                            bool
		want                              int
	}{
		{name: "manual restart", count: 2, manual: true, want: 2},
		{name: "strict prepared", count: 2, manual: true, strict: true},
		{name: "indexed restart", count: 2, limit: 2, want: 2},
		// The shorter Envelope[] representation fits the original 257
		// candidates under both earlier byte limits. A larger source still
		// forces selection against the exact signed pool and calldata bounds.
		{name: "257 pool candidates", count: 257, gas: 9_000_000, want: 257},
		{name: "257 at prior calldata limit", count: 257, calldata: 80_132, want: 257},
		{name: "257 below prior calldata limit", count: 257, calldata: 80_131, want: 257},
		{name: "pool bytes", count: 513, gas: 9_000_000, want: 452},
		{name: "gas floor after byte selection", count: 513, want: 226},
		{name: "exact calldata bytes", count: 257, calldata: 37828, want: 129},
		{name: "one byte short", count: 257, calldata: 37827, want: 128},
		// The 129-message prefix needs 4 selector bytes, 13 ABI words,
		// 129 nine-word tuples with offsets and eight auxiliary nodes.
		// Advance between the bounded prefix and a full 4096-message scan.
		// Use RPC counts to isolate this condition from wall-clock speed.
		{name: "head changed before signing", count: 7, advanceAfter: 1, rejectAdvance: true},
		{name: "moving head with calldata bound", count: 4096, advanceAfter: 6000, calldata: 80_132, gas: 9_000_000, want: 275},
		{name: "moving head", count: 4096, advanceAfter: 6000, gas: 9_000_000, want: 452},
		{name: "four disjoint ranges", count: 7, disableOdd: true, calldata: 5200, want: 4},
		{name: "drop proof with range", count: 7, disableOdd: true, calldata: 1500, want: 2},
		{name: "33 disjoint ranges", count: 65, disableOdd: true, want: 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			key, err := crypto.GenerateKey()
			check(err)
			sender := crypto.PubkeyToAddress(key.PublicKey)
			node := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}})
			defer func() { check(node.Close()) }()
			chain := reservationChain{node.Client().(txmanager.Chain)}
			genesis, err := chain.HeaderByNumber(ctx, nil)
			check(err)
			// Start the Geth transaction index before looking up a signed but unbroadcast hash.
			node.Commit()
			header, err := chain.HeaderByNumber(ctx, nil)
			check(err)
			chainID, err := chain.ChainID(ctx)
			check(err)
			source, segment, ids, tree := assetEpoch(t, chainID.Int64(), tc.count)
			root := segment.Root.Identity
			_, err = root.ID()
			check(err)
			first, _, err := bridge.DecodeMessage(source, 0, segment.Range.Envelopes[0])
			check(err)
			backend := &assetBatchRPC{
				header: header, cacheCall: bridge.RootAuthenticationCall(root.RootGlobalCount, root.Root),
				head: header.Hash(), mint: first.Asset.MappingCommitment, statuses: make(map[common.Hash]bridge.MessageStatus),
			}
			if tc.advanceAfter != 0 {
				backend.advanceAfter = tc.advanceAfter
				backend.next = types.CopyHeader(header)
				backend.next.ParentHash = header.Hash()
				backend.next.Number.Add(header.Number, big.NewInt(1))
				backend.next.Time++
			}
			var want []common.Hash
			for i, id := range ids {
				if tc.disableOdd && i%2 != 0 {
					backend.statuses[id] = bridge.StatusDisabled
					continue
				}
				if len(want) < tc.want {
					want = append(want, id)
				}
			}
			server := rpc.NewServer()
			defer server.Stop()
			check(server.RegisterName("eth", backend))
			check(server.RegisterName("metis", backend))
			client := ethclient.NewClient(rpc.DialInProc(server))
			defer client.Close()
			cfg := scheduler.Configuration{
				Domain: txmanager.Domain{Genesis: genesis.Hash(), Sender: sender, ChainID: chainID}, Source: source, EpochCapacity: root.EpochCapacity, JournalRoot: t.TempDir(),
				Dispatcher: common.Address{42}, DispatcherArtifact: "../../contracts/out/L2BridgeDispatcher.sol/L2BridgeDispatcher.json",
				DispatcherCodeHash: crypto.Keccak256Hash([]byte{0}), ProtocolVersion: 1, DailyBudgetWei: big.NewInt(params.Ether), MinBalanceWei: new(big.Int),
			}
			permit := scheduler.Permission{
				Indexed: !tc.manual, Authorization: common.Hash{8}, AcceptUnboundedDA: true, AllowRebroadcast: true,
				Expires: time.Now().Add(time.Hour), MaxNetworkFeeWei: big.NewInt(params.Ether), CumulativeBudgetWei: big.NewInt(params.Ether),
				GasLimit: 8000000, FeeCapWei: big.NewInt(5 * params.GWei), TipCapWei: big.NewInt(2 * params.GWei), MaxMessages: tc.limit,
				MaxCalldataBytes: tc.calldata,
			}
			if tc.gas != 0 {
				permit.GasLimit = tc.gas
			}
			if tc.manual {
				batch, err := bridge.BuildBatch([]bridge.Segment{segment})
				check(err)
				batch.RequireAll = tc.strict
				data, err := batch.Calldata()
				check(err)
				permit.Tasks = []scheduler.Task{{Call: scheduler.Prepared{To: cfg.Dispatcher, Data: data}}}
			} else {
				cfg.Indexed = &scheduler.IndexConfig{Directory: assetEpochIndex(t, segment, tree), Queue: t.TempDir(), ScanLimit: tc.count}
			}
			view := txmanager.View{Block: header}
			check(txmanager.Initialize(ctx, cfg.JournalRoot, cfg.Domain, chain, view))
			local, err := signing.NewLocalKey(key)
			check(err)
			signatures := 0
			signer := awaitingSignature{signing.Transaction{Key: local}, func() { signatures++ }}
			interrupted := errors.New("stop after durable signature")
			run := func(stop bool) txmanager.Record {
				t.Helper()
				m, err := txmanager.Open(cfg.JournalRoot, cfg.Domain, chain, signer)
				check(err)
				defer func() { check(m.Close()) }()
				w := worker{
					manager: m, cfg: cfg, client: client, out: io.Discard, diagnostics: io.Discard,
					permit: filepath.Join(cfg.JournalRoot, "permission.json"),
				}
				check(w.loadMethods())
				data, err := json.Marshal(permit)
				check(err)
				check(os.WriteFile(w.permit, data, 0600))
				if stop && !tc.strict {
					w.beforeBroadcast = func(context.Context, *types.Transaction) (txmanager.View, error) { return view, interrupted }
				}
				var result error
				if tc.manual {
					result = w.prepared(ctx, m, view, 0)
					if tc.strict {
						if _, err := m.Record(0); !errors.Is(err, pebble.ErrNotFound) || signatures != 0 {
							t.Fatalf("strict batch reserved or signed: signatures=%d journal=%v", signatures, err)
						}
						if result == nil || !strings.Contains(result.Error(), "requireAll=false") {
							t.Fatal("expected strict delivery rejection", result)
						}
						checkStrictRecovery(t, &w, view, permit, ids, first.Payload)
						return txmanager.Record{}
					}
				} else {
					idx, err := indexer.OpenReadOnly(cfg.Indexed.Directory)
					check(err)
					defer func() { check(idx.Close()) }()
					q, err := scheduler.OpenQueue(cfg.Indexed.Queue, cfg.Domain)
					check(err)
					defer func() { check(q.Close()) }()
					now := time.Now()
					round := scanRound{
						worker: &w, manager: m, view: view, index: idx, queue: q,
						number: 1, now: now, retry: now.Add(time.Minute),
					}
					round.permission, err = w.indexedPermission()
					check(err)
					round.pending, err = m.Record(0)
					if err != nil && !errors.Is(err, pebble.ErrNotFound) {
						t.Fatal(err)
					}
					check(w.planRecovery(view, round.pending, round.permission))
					jobs, err := round.due()
					check(err)
					result = round.schedule(ctx, jobs)
					if tc.rejectAdvance {
						if result == nil || !strings.Contains(result.Error(), "execution view advanced") {
							t.Fatal("expected obsolete execution view to be rejected", result)
						}
						if _, err := m.Record(0); !errors.Is(err, pebble.ErrNotFound) || signatures != 0 {
							t.Fatal("signed or reserved the stale view", signatures, err)
						}
						rows, err := q.ReservedBatch(0)
						if err != nil || len(rows) != 0 {
							t.Fatal("reserved a stale batch", rows, err)
						}
						return txmanager.Record{}
					}
					if result == nil || errors.Is(result, interrupted) {
						rows, err := q.ReservedBatch(0)
						check(err)
						if len(rows) != len(want) {
							t.Fatalf("reserved %d want %d", len(rows), len(want))
						}
						for i, row := range rows {
							if ids[row.Due.Nonce] != want[i] {
								t.Fatal("reservation order changed", i)
							}
						}
					}
				}
				if stop && !errors.Is(result, interrupted) || !stop && result != nil {
					t.Fatalf("interruption requested=%v, got %v", stop, result)
				}
				rec, err := m.Record(0)
				check(err)
				if len(rec.Versions) != 1 || signatures != 1 || rec.Intent.Authorization != permit.Authorization ||
					len(rec.Intent.Messages) != tc.want || !slices.Equal(rec.Intent.Messages, want) {
					t.Fatalf("unexpected journal: %d members, %d versions, %d signatures", len(rec.Intent.Messages), len(rec.Versions), signatures)
				}
				checkSignedAssetBatch(t, &w, rec.Versions[0].Raw, want, first.Payload)
				exposure, err := m.AccountExposure()
				check(err)
				if exposure.OperatingTotalWei.Cmp(rec.Versions[0].Reservation.OperatingTotalWei) != 0 {
					t.Fatal("duplicate exposure")
				}
				return rec
			}
			restart := tc.count == 2
			rec := run(restart)
			if tc.rejectAdvance || tc.strict {
				return
			}
			if restart {
				if len(rec.Versions[0].Raw) == 0 || rec.HasBroadcastAttempt() {
					t.Fatal("did not stop between signing and broadcast")
				}
				saved := rec.Versions[0]
				if cfg.Indexed != nil {
					cfg.Indexed.ScanLimit = 1
				}
				permit.MaxMessages = 1
				held := run(false)
				if held.HasBroadcastAttempt() || !bytes.Equal(held.Versions[0].Raw, saved.Raw) {
					t.Fatal("narrowed permission changed frozen batch")
				}
				permit.MaxMessages = 2
				rec = run(false)
				if !bytes.Equal(rec.Versions[0].Raw, saved.Raw) {
					t.Fatal("recovery changed the signed transaction")
				}
			}
			tx, pending, err := chain.TransactionByHash(ctx, rec.Versions[0].Hash)
			check(err)
			if !pending || tx.Nonce() != 0 || tx.Size() > poolTransactionLimit || rec.Versions[0].Attempts != 1 {
				t.Fatal("expected one submitted transaction", pending, tx.Size())
			}
			if tc.name == "exact calldata bytes" && uint64(len(tx.Data())) != tc.calldata {
				t.Fatal("unexpected batch extent", len(tx.Data()))
			}
			if tc.calldata > 0 && uint64(len(tx.Data())) > tc.calldata {
				t.Fatalf("calldata exceeded permission: %d", len(tx.Data()))
			}
			if tc.advanceAfter > 0 && backend.calls.Load() >= tc.advanceAfter {
				t.Fatalf("planning exhausted the current head after %d calls", backend.calls.Load())
			}
			t.Logf("candidates=%d signed=%d size=%d calldata=%d signatures=%d calls=%d", tc.count, len(want), tx.Size(), len(tx.Data()), signatures, backend.calls.Load())
		})
	}
}
