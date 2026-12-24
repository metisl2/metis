package executorrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	stdhttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/sdk/bridgeclient"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txmanager"
	"github.com/metisl2/metis/txpool"
)

var (
	authenticatedRootsSelector = abimethod.Selector("authenticatedRoots(uint64,bytes32)")
	balanceOfSelector          = abimethod.Selector("balanceOf(address)")
)

type auctionClock uint64

func (c auctionClock) Now() uint64 { return uint64(c) }

type unattributedChain struct {
	metisFeeChain
	canonical, pending uint64
}

func (c *unattributedChain) NonceAtHash(context.Context, common.Address, common.Hash) (uint64, error) {
	return c.canonical, nil
}

func (c *unattributedChain) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return c.pending, nil
}

func (*unattributedChain) SendTransaction(context.Context, *types.Transaction) error { return nil }

// TestProductionFeeBudget keeps H1 installed while the sole Sequencer leaves
// Jail and a later execution version changes the cost of the same envelope.
func TestProductionFeeBudget(t *testing.T) {
	file, err := os.Open("../../spec/testvectors/production/mixed.json")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	var history struct {
		Manifest json.RawMessage
		Steps    []struct{ Record hexutil.Bytes }
	}
	if err := json.NewDecoder(file).Decode(&history); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, history.Manifest, 0600); err != nil {
		t.Fatal(err)
	}
	m, err := genesis.ReadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	img := testgenesis.FreshPackageFrom(t, path, "../../spec/genesis", "../../contracts/out")
	const activation = uint64(4_102_444_800)
	rules := protocol.V1Rules()
	rules.DAEnvelopeUnits++
	img.Schedule, err = protocol.NewSchedule(1, img.Execution.Timestamp, []protocol.ProtocolUpgrade{{Timestamp: activation, Version: 2}},
		protocol.RuleTransition{From: 1, To: 2, Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := img.Install(dir); err != nil {
		t.Fatal(err)
	}
	n, err := metisnode.OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	if err := n.Import(t.Context(), history.Steps[0].Record); err != nil {
		t.Fatal(err)
	}
	parent := n.Head()
	pool, err := txpool.New(n.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	until := parent.Time + m.Economics.JailSeconds
	now := auctionClock(until - 1)
	server, err := metisrpc.NewServer(n.InstalledView, pool, &now)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	client := ethclient.NewClient(gethrpc.DialInProc(server))
	defer client.Close()
	w := worker{client: client}
	w.cfg.Domain.Sender, w.cfg.ProtocolVersion = m.LiquidRecipient, 1
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: new(big.Int).SetUint64(m.ChainID), To: &m.HubOwner,
		Gas: 100_000, GasFeeCap: big.NewInt(2_000_000_000), GasTipCap: big.NewInt(1)})
	permit := scheduler.Permission{AcceptUnboundedDA: true, MaxNetworkFeeWei: big.NewInt(1_000_000_000_000_000)}
	quote := func() *txmanager.DAQuote {
		t.Helper()
		a, err := w.checkBudget(t.Context(), parent, permit, tx)
		if err != nil {
			t.Fatal(err)
		}
		q := a.DA
		if q.Parent != parent.BlockID || q.EstimatedOpenTime != now.Now() || q.ExecutionTime != now.Now() ||
			q.ProtocolVersion != 1 || q.Units != 128 || q.EstimateWei.Cmp(new(big.Int).SetUint64(128*q.PriceWei)) != 0 {
			t.Fatal("wrong spending context", q)
		}
		return q
	}
	// A wallet has no reliable gas cap until the producer is known. The
	// initcode writes storage only when the Sequencer receives COINBASE.
	estimate := func(code []byte) (metisrpc.FeeEstimate, error) {
		t.Helper()
		envelope := types.NewTx(&types.DynamicFeeTx{
			ChainID: tx.ChainId(), GasFeeCap: tx.GasFeeCap(), GasTipCap: tx.GasTipCap(), Data: code,
		})
		raw, err := envelope.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		var result metisrpc.FeeEstimate
		err = client.Client().CallContext(t.Context(), &result, "metis_estimateTransactionFees", m.LiquidRecipient, hexutil.Bytes(raw))
		return result, err
	}
	code := append([]byte{0x41, 0x73}, m.Sequencers[0].Beneficiary.Bytes()...)
	code = append(code, 0x14, 0x60, 0x1b, 0x57, 0x00, 0x5b, 0x60, 0x01, 0x5f, 0x55, 0x00)
	self := quote()
	before, err := estimate(code)
	if err != nil {
		t.Fatal(err)
	}
	now = auctionClock(until)
	auction := quote()
	after, err := estimate(code)
	if err != nil || after.Gas <= before.Gas || after.Parent != before.Parent || after.DAGasUsed != before.DAGasUsed ||
		after.ExecutionBudget.ToInt().Cmp(new(big.Int).Mul(tx.GasFeeCap(), new(big.Int).SetUint64(uint64(after.Gas)))) != 0 {
		t.Fatal("uncapped Coinbase estimate", before.Gas, after.Gas, err)
	}
	// REVERT with a four-byte reason must remain visible to wallet clients.
	_, err = estimate([]byte{0x63, 0xde, 0xad, 0xbe, 0xef, 0x5f, 0x52, 0x60, 4, 0x60, 28, 0xfd})
	var dataErr gethrpc.DataError
	if !errors.As(err, &dataErr) || dataErr.ErrorData() != "0xdeadbeef" {
		t.Fatal("missing simulation revert data", err)
	}
	if self.ProductionSource != "validator" || self.Coinbase != m.Validator.Beneficiary ||
		auction.ProductionSource != "auction" || auction.Coinbase != m.Sequencers[0].Beneficiary || auction.PriceWei != self.PriceWei {
		t.Fatal("stale beneficiary or DA price", self, auction)
	}
	now = auctionClock(activation)
	if a, err := w.checkBudget(t.Context(), parent, permit, tx); a != nil || err == nil || !strings.Contains(err.Error(), "different parent or protocol version") {
		t.Fatal("V1 spending approval across activation", err)
	}
}

// TestSignedBridgeArchive exercises the spending entry point using an actual
// signed bridge archive. Recreate the first delivery transaction with
// its development work key, submit it to the public pool at its parent, then
// independently install the archived NORMAL and reconcile its actual state.
func TestSignedBridgeArchive(t *testing.T) {
	messageStatusSelector := [4]byte(crypto.Keccak256([]byte("result(bytes32)")))
	work := os.Getenv("METIS_EXECUTOR_ARCHIVE")
	if work == "" {
		t.Skip("requires a signed bridge archive")
	}
	if !filepath.IsAbs(work) {
		work = filepath.Join("..", "..", work)
	}
	ctx := t.Context()
	contracts := os.Getenv("METIS_EXECUTOR_ARCHIVE_CONTRACTS")
	if contracts == "" {
		contracts = "../../contracts/out"
	}
	img, err := genesis.BuildApproved(filepath.Join(work, "source"), contracts)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := jsonfile.Read[genesis.Manifest](filepath.Join(work, "source", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	addresses := genesis.SystemAddresses()
	history := filepath.Join(work, "history")
	archive, err := os.OpenRoot(history)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archive.Close() }()
	dir := t.TempDir()
	if err = img.Install(dir); err != nil {
		t.Fatal(err)
	}
	node, err := metisnode.OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = node.Close() }()
	genesisHead := node.Head()
	step := "deliver-l2"
	if _, err := os.Stat(filepath.Join(work, "asset-deliver-l2.receipts.json")); err == nil {
		step = "asset-deliver-l2"
	}
	receipts, err := jsonfile.Read[[]struct {
		Receipt                *types.Receipt
		DAFee, TotalNetworkFee *big.Int
	}](filepath.Join(work, step+".receipts.json"))
	if err != nil || (len(receipts) != 2 && len(receipts) != 3) {
		t.Fatal("expected original and duplicate delivery", err)
	}
	// The mixed asset fixture includes a public delivery before the worker batch and its duplicate.
	workerIndex := len(receipts) - 2
	workerReceipt := receipts[workerIndex]
	var archived types.Transaction
	var height uint64
	var delivery *protocol.Record
	var deliveryInput protocol.CandidateInput
	for height = genesisHead.H + 1; ; height++ {
		bundle, err := storage.ReadReplayBundle(archive, height)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := protocol.DecodeRecord(bundle.Record)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Header.Kind != uint8(protocol.Normal) || rec.Header.ExecutionHash != workerReceipt.Receipt.BlockHash {
			continue
		}
		var input protocol.CandidateInput
		if err = protocol.UnmarshalSSZ(&input, rec.OriginalInput); err != nil || len(input.Transactions) != len(receipts) {
			t.Fatal("signed transaction input", err)
		}
		if err = archived.UnmarshalBinary(input.Transactions[workerIndex]); err != nil {
			t.Fatal(err)
		}
		delivery, deliveryInput = rec, input
		break
	}
	open := delivery.Open
	if archived.Hash() != workerReceipt.Receipt.TxHash {
		t.Fatal("receipt not included in original signed input")
	}
	if err = node.ReplayDirectory(ctx, history, height-1, nil); err != nil {
		t.Fatal(err)
	}
	seqKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	_, seqReference, err := l1source.ReadReferences(filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	seq, err := testkeys.Open(t.TempDir(), seqKey, seqReference)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = seq.Close() }()
	pool, err := txpool.New(node.InstalledView, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	server, err := metisrpc.NewServer(node.InstalledView, pool, auctionClock(open.OpenTime))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	http := httptest.NewServer(server)
	defer http.Close()
	client, err := ethclient.DialContext(ctx, http.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	senderKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "key.json")
	sender := crypto.PubkeyToAddress(senderKey.PublicKey)
	if err := keystore.Save(keyFile, senderKey, []byte("archive-test"), keystore.LightKDFParams()); err != nil {
		t.Fatal(err)
	}
	passfile := filepath.Join(t.TempDir(), "password")
	if err = os.WriteFile(passfile, []byte("archive-test"), 0600); err != nil {
		t.Fatal(err)
	}
	code, err := client.CodeAtHash(ctx, *archived.To(), node.Head().ExecutionHash)
	if err != nil {
		t.Fatal(err)
	}
	cfg := scheduler.Configuration{MaxRetrySeconds: 60, ReserveDirectory: t.TempDir(), DailyBudgetWei: big.NewInt(2e18), MinBalanceWei: new(big.Int),
		RPC: http.URL, JournalRoot: t.TempDir(), DispatcherArtifact: filepath.Join(contracts, "L2BridgeDispatcher.sol", "L2BridgeDispatcher.json"),
		Domain:     txmanager.Domain{GenesisHeight: genesisHead.E, Genesis: genesisHead.ExecutionHash, ChainID: img.Execution.Config.ChainID, Sender: sender, FirstNonce: archived.Nonce()},
		Source:     bridge.SourceDomain{SourceChainId: img.SourceAuthority().Chain.ChainID, SourceNetworkInstanceId: img.SourceAuthority().Genesis, TargetChainId: img.Execution.Config.ChainID, TargetNetworkInstanceId: manifest.Instance, OutboxInstanceId: manifest.GenericBridge.L1OutboxInstanceID, BridgeVersion: manifest.GenericBridge.L1BridgeVersion, Direction: bridge.EthereumToMetis},
		Dispatcher: addresses.L2BridgeDispatcher, EpochCapacity: manifest.GenericBridge.EpochCapacity,
		DispatcherCodeHash: crypto.Keccak256Hash(code), ProtocolVersion: open.ProtocolVersion,
		KeystoreFile: keyFile, PasswordFile: passfile,
	}
	artifact, err := jsonfile.Read[struct{ ABI json.RawMessage }](cfg.DispatcherArtifact)
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := abi.JSON(bytes.NewReader(artifact.ABI))
	if err != nil {
		t.Fatal(err)
	}
	method, err := receiver.MethodById(archived.Data())
	if err != nil {
		t.Fatal(err)
	}
	batch, err := bridge.BatchInputs(*method, archived.Data())
	if err != nil {
		t.Fatal(err)
	}
	var raws [][]byte
	var nonces []uint64
	mixed := step == "asset-deliver-l2" && len(batch.Ranges) > 1
	if len(batch.Ranges) > 1 {
		starts, widths, epochs := []uint64{1, 3}, []int{2, 1}, []uint64{0, 1}
		if mixed {
			starts, widths, epochs = []uint64{0, 1, 3}, []int{1, 1, 1}, []uint64{0, 1, 3}
		}
		if len(batch.Ranges) != len(starts) {
			t.Fatal("missing cross-epoch ranges")
		}
		for i, part := range batch.Ranges {
			if (part.RootCount-1)/cfg.EpochCapacity != epochs[i] || part.StartNonce != starts[i] || len(part.Messages) != widths[i] {
				t.Fatal("unexpected authenticated range", i, part.StartNonce)
			}
		}
	}
	for _, part := range batch.Ranges {
		for i, e := range part.Messages {
			raw, err := e.Archive()
			if err != nil {
				t.Fatal(err)
			}
			raws = append(raws, raw)
			nonces = append(nonces, part.StartNonce+uint64(i))
		}
	}
	raw := raws[0]
	envelope, _, err := bridge.DecodeMessage(cfg.Source, nonces[0], raw)
	if err != nil {
		t.Fatal(err)
	}
	commitments := envelope.Commitments(envelope.SourceDomain, envelope.SourceNonce)
	w := worker{out: io.Discard, diagnostics: io.Discard, cfg: cfg, client: client, batchMethod: *method}

	initAccount := func(sc scheduler.Configuration) {
		t.Helper()
		b, err := json.Marshal(sc)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(t.TempDir(), "init.json")
		if err = os.WriteFile(file, b, 0600); err != nil {
			t.Fatal(err)
		}
		if err = Transaction(ctx, io.Discard, file, "", txmanager.Operation{Action: "init"}); err != nil {
			t.Fatal(err)
		}
	}
	initAccount(cfg)
	var recipient, token common.Address
	var principal, prior *big.Int
	balance := func(block common.Hash) *big.Int {
		t.Helper()
		if token == addresses.L2NativeReserve {
			result, err := client.BalanceAtHash(ctx, recipient, block)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		result, err := w.readWord(ctx, token, balanceOfSelector, common.LeftPadBytes(recipient.Bytes(), 32), block)
		if err != nil {
			t.Fatal(err)
		}
		return result.Big()
	}
	if envelope.MessageType == bridge.AssetTransferKind {
		_, asset, _, err := bridge.DecodeAsset(cfg.Source, nonces[0], raw)
		if err != nil {
			t.Fatal(err)
		}
		info, err := jsonfile.Read[struct{ Token common.Address }](filepath.Join(work, "asset-addresses.json"))
		if err != nil {
			t.Fatal(err)
		}
		principal, recipient, token = asset.Amount, asset.Recipient, info.Token
		prior = balance(node.Head().ExecutionHash)
	}
	p := scheduler.Permission{CumulativeBudgetWei: big.NewInt(2e18), AcceptUnboundedDA: true, Authorization: common.HexToHash("0x01"), Expires: time.Now().Add(time.Hour), MaxNetworkFeeWei: big.NewInt(1e18), FeeCapWei: archived.GasFeeCap(), TipCapWei: archived.GasTipCap(), GasLimit: archived.Gas(), Tasks: []scheduler.Task{{Call: scheduler.Prepared{To: cfg.Dispatcher, Data: archived.Data()}}}}
	write := archiveWriter(t)
	// At the real pre-delivery CommonHead the full gas reservation alone
	// fits this limit. Adding DA must keep the message unreserved and unsigned.
	limited := p
	limited.MaxNetworkFeeWei = new(big.Int).Mul(archived.GasFeeCap(), new(big.Int).SetUint64(archived.Gas()))
	cfgFileForPolicy := write("config.json", cfg)
	checkSpendingBlock := func(t *testing.T, cfg scheduler.Configuration, reason string) {
		t.Helper()
		file := cfg.StatusFile
		if file == "" {
			file = cfg.JournalRoot + ".status.json"
		}
		status, e := jsonfile.Read[struct {
			CanObserve, CanSend bool
			LastError           string
		}](file)
		if e != nil || !status.CanObserve || status.CanSend || status.LastError != reason {
			t.Fatalf("expected %s with observation still active, got %+v: %v", reason, status, e)
		}
	}
	if token == addresses.L2NativeReserve {
		// Inject a reserve read fault at the exact parent while preserving real
		// mapping, dispatcher, authorized calldata, CommonHead and pool behavior.
		var short atomic.Bool
		short.Store(true)
		faulty := httptest.NewServer(stdhttp.HandlerFunc(func(out stdhttp.ResponseWriter, req *stdhttp.Request) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Error(err)
				return
			}
			var call struct {
				Method string
				ID     json.RawMessage
				Params []json.RawMessage
			}
			if err = json.Unmarshal(body, &call); err != nil {
				t.Error(err)
				return
			}
			var target common.Address
			if short.Load() && call.Method == "eth_getBalance" && len(call.Params) > 0 && json.Unmarshal(call.Params[0], &target) == nil && target == token {
				out.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"result":"0x0"}`, call.ID)
				return
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			server.ServeHTTP(out, req)
		}))
		defer faulty.Close()
		faultCfg := cfg
		faultCfg.RPC = faulty.URL
		faultFile := write("reserve-config.json", faultCfg)
		permitFile := write("reserve-permit.json", p)
		if err = executionLoop(ctx, io.Discard, io.Discard, faultFile, permitFile, time.Second, time.Minute, true); err != nil {
			t.Fatal(err)
		}
		msg, _, err := bridge.DecodeMessage(cfg.Source, nonces[0], raw)
		if err != nil {
			t.Fatal(err)
		}
		recover := func() error {
			return RecoverReserve(ctx, faultFile, fmt.Sprintf("%x", incidentKey(msg)))
		}
		if err = recover(); err == nil || !strings.Contains(err.Error(), "reserve still insufficient") {
			t.Fatal("premature reserve recovery", err)
		}
		short.Store(false)
		if err = executionLoop(ctx, io.Discard, io.Discard, faultFile, permitFile, time.Second, time.Minute, true); err != nil {
			t.Fatal(err)
		}
		if pool.PooledTransaction(archived.Hash()) != nil {
			t.Fatal("replenishment automatically cleared incident")
		}
		if err = recover(); err != nil {
			t.Fatal(err)
		}
	}

	limitedPermit := p
	limitedPermit.CumulativeBudgetWei = big.NewInt(1)
	if err = executionLoop(ctx, io.Discard, io.Discard, cfgFileForPolicy, write("cumulative.json", limitedPermit), time.Second, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	checkSpendingBlock(t, cfg, "authorization_budget")
	strict := p
	strict.AcceptUnboundedDA = false
	if err = executionLoop(ctx, io.Discard, io.Discard, cfgFileForPolicy, write("strict.json", strict), time.Second, time.Minute, true); err == nil || !strings.Contains(err.Error(), "explicit acceptance") {
		t.Fatal("missing DA risk acceptance", err)
	}
	if err = executionLoop(ctx, io.Discard, io.Discard, cfgFileForPolicy, write("limit.json", limited), time.Second, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	checkSpendingBlock(t, cfg, "budget")
	scarceGas := p
	scarceGas.GasLimit = 21000
	if err = executionLoop(ctx, io.Discard, io.Discard, cfgFileForPolicy, write("gas.json", scarceGas), time.Second, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	// ABI dynamic bytes may share the input backing array. Fault injection
	// must leave the original signed request and its permission unchanged.
	invalid, err := bridge.BatchInputs(*method, bytes.Clone(archived.Data()))
	if err != nil {
		t.Fatal(err)
	}
	if len(invalid.Ranges[0].RootProof) < 32 {
		t.Fatal("missing Applied root opening")
	}
	copy(invalid.Ranges[0].RootProof, common.HexToHash("0xdead").Bytes())
	repacked, err := invalid.Calldata()
	if err != nil {
		t.Fatal(err)
	}
	stale := p
	stale.Tasks = []scheduler.Task{{Call: scheduler.Prepared{To: cfg.Dispatcher, Data: repacked}}}

	if err = executionLoop(ctx, io.Discard, io.Discard, cfgFileForPolicy, write("stale-origin.json", stale), time.Second, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	if pool.PooledTransaction(archived.Hash()) != nil {
		t.Fatal("signed despite insufficient DA budget")
	}
	observer, err := txmanager.Open(cfg.JournalRoot, cfg.Domain, metisFeeChain{client}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = observer.Record(archived.Nonce()); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("reserved or signed with insufficient resources or a stale origin", err)
	}
	_ = observer.Close()
	key, err := signing.OpenKeystore(keyFile, passfile, sender)
	if err != nil {
		t.Fatal(err)
	}
	verifyWithdrawn := withdrawDuringArchiveSignature(t, w, p, &archived, signing.Transaction{Key: key})
	if pool.PooledTransaction(archived.Hash()) != nil {
		t.Fatal("sent to pool after spending authority changed")
	}
	preparedPermit := p
	if indexDir := os.Getenv("METIS_EXECUTOR_INDEX"); indexDir != "" {
		if !filepath.IsAbs(indexDir) {
			indexDir = filepath.Join("..", "..", indexDir)
		}
		cfg.Indexed = &scheduler.IndexConfig{Directory: indexDir, Queue: t.TempDir(), ScanLimit: 8, RetrySeconds: 5}
		if os.Getenv("METIS_EXECUTOR_ARCHIVE_L1") == "1" {
			cfg.Indexed.Network = filepath.Join(work, "source")
			cfg.Indexed.Contracts = contracts
			cfg.Indexed.EthereumRPC = seqReference.ExecutionURL
			cfg.Indexed.BeaconURL = seqReference.BeaconURL
		}
		t.Run("independent Applied wallet", func(t *testing.T) {
			index, err := indexer.OpenReadOnly(indexDir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = index.Close() }()
			baseWallet := bridgeclient.Wallet{Network: img, Metis: client}
			wallet := bridgeclient.AppliedClient{Wallet: baseWallet, Index: index, EnvelopeBytes: 1 << 20}
			if cfg.Indexed.EthereumRPC != "" {
				wallet.Ethereum, err = ethclient.DialContext(ctx, cfg.Indexed.EthereumRPC)
				if err != nil {
					t.Fatal(err)
				}
				defer wallet.Ethereum.Close()
			}
			var ranges []bridgeclient.Range
			var want []common.Hash
			source, err := cfg.Source.Hash()
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range batch.Ranges {
				ranges = append(ranges, bridgeclient.Range{StartNonce: part.StartNonce, Count: uint64(len(part.Messages))})
				for j, e := range part.Messages {
					want = append(want, e.Commitments(source, part.StartNonce+uint64(j)).MessageID)
				}
			}
			terms := bridgeclient.Terms{Gas: archived.Gas(), MaxFeePerGas: archived.GasFeeCap(), MaxPriorityFeePerGas: archived.GasTipCap()}
			plan, err := wallet.PrepareExecution(ctx, ranges, sender, terms, 0, false)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(plan.MessageIDs, want) || plan.Transaction.Nonce() != archived.Nonce() || !bytes.Equal(plan.Transaction.Data(), archived.Data()) || plan.DAFee == nil || plan.ExecutionBudget.Cmp(archived.Cost()) != 0 {
				t.Fatal("unsigned wallet differs from signed worker execution", plan.MessageIDs, want)
			}
			t.Logf("verified %d messages across %d ranges, execution budget %s, DA fee %s", len(want), len(ranges), plan.ExecutionBudget, plan.DAFee)
			requireRevert := func(err error, reason string) {
				t.Helper()
				selector := abimethod.Selector(reason)
				var revert gethrpc.DataError
				if !errors.As(err, &revert) || revert.ErrorData() != hexutil.Encode(selector[:]) {
					t.Fatalf("expected exact %s, got %v", reason, err)
				}
			}
			checkSelfFunded := func(a bridgeclient.ActionPlan, id common.Hash, payer common.Address) {
				t.Helper()
				if a.Approval || a.Quote != nil || a.Transaction == nil || a.Payer != payer || a.Block != plan.Block ||
					!slices.Equal(a.MessageIDs, []common.Hash{id}) || a.Transaction.Value().Sign() != 0 ||
					a.Transaction.To() == nil || *a.Transaction.To() != cfg.Dispatcher ||
					a.DAFee == nil || a.DAFee.Sign() <= 0 || a.ExecutionBudget.Cmp(a.Transaction.Cost()) != 0 {
					t.Fatal("self-funded transaction changed payer, debit or message", a)
				}
			}
			if envelope.MessageType == bridge.AssetTransferKind {
				// Before retirement only the original recipient can cancel.
				_, err = wallet.PrepareCancellation(ctx, ranges[0], sender, terms)
				requireRevert(err, "InvalidCancellation()")
				cancel, err := wallet.PrepareCancellation(ctx, ranges[0], recipient, terms)
				if token == addresses.L2NativeReserve {
					// The dedicated METIS beneficiary has no gas money before
					// delivery. The plan must fail until independently funded.
					if prior.Sign() != 0 || err == nil || err.Error() != core.ErrInsufficientFunds.Error() || cancel.Transaction != nil {
						t.Fatal("expected native beneficiary to fail Metis fee estimation before delivery", prior, err)
					}
					t.Logf("empty native beneficiary %s rejected at fee estimation", recipient)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				checkSelfFunded(cancel, want[0], recipient)
				expected, err := batch.Ranges[0].Cancellation()
				if err != nil || !bytes.Equal(expected, cancel.Transaction.Data()) {
					t.Fatal("wallet changed the original transfer when cancelling", err)
				}
				t.Logf("only recipient %s can cancel %s, DA fee %s", recipient, want[0], cancel.DAFee)
			} else if len(ranges) == 2 {
				// The original last approval updates a warm slot in the
				// batch. Submitted alone it needs extra gas for a cold write.
				last := ranges[1:]
				_, err := wallet.PrepareExecution(ctx, last, sender, terms, 0, true)
				requireRevert(err, "CallFailed()")
				const raised = 160_000
				retry, err := wallet.PrepareExecution(ctx, last, sender, terms, raised, true)
				if err != nil {
					t.Fatal(err)
				}
				checkSelfFunded(retry, want[len(want)-1], sender)
				changed := bridge.ExecutionBatch{Ranges: batch.Ranges[1:], GasFloor: raised, RequireAll: true}
				expected, err := changed.Calldata()
				if err != nil || !bytes.Equal(expected, retry.Transaction.Data()) {
					t.Fatal("self-funded retry changed proof, envelope or gas policy", err)
				}
				t.Logf("standalone approval at floor %d, DA fee %s", raised, retry.DAFee)
			}
		})
		p.Tasks = nil
		if envelope.MessageType == bridge.AssetTransferKind {
			p.MaxMessages = uint64(len(raws))
		}
		p.Indexed = true
		// A rejected indexed scan must remain observable even though it
		// defers rows and completes the scheduling cycle successfully.
		blocked := p
		blocked.CumulativeBudgetWei = new(big.Int)
		blockedCfg, blockedPermit := write("blocked-index.json", cfg), write("blocked-permit.json", blocked)
		t.Run("unreserved spending wait", func(t *testing.T) {
			for range 2 {
				if err := executionLoop(ctx, io.Discard, io.Discard, blockedCfg, blockedPermit, time.Second, time.Minute, true); err != nil {
					t.Fatal(err)
				}
				checkSpendingBlock(t, cfg, "authorization_budget")
			}
			// Resolve the active source waits but leave an inactive stream
			// deferred in the same account queue.
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			q, err := scheduler.OpenQueue(cfg.Indexed.Queue, cfg.Domain)
			check(err)
			future := time.Now().Add(time.Hour)
			domain, err := cfg.Source.Hash()
			check(err)
			queued, err := q.Ready(domain, future, cfg.Indexed.ScanLimit)
			check(err)
			for _, row := range queued {
				check(q.Update(domain, row, &future, nil, nil))
			}
			check(q.DeferSpending([]scheduler.Reservation{{Domain: common.Hash{99}}}, future, "daily_budget"))
			check(q.Close())
			check(executionLoop(ctx, io.Discard, io.Discard, blockedCfg, blockedPermit, time.Second, time.Minute, true))
			status, err := jsonfile.Read[struct {
				LastError string
				CanSend   bool
			}](cfg.JournalRoot + ".status.json")
			check(err)
			if status.LastError != "" || !status.CanSend {
				t.Fatal("inactive source still blocks worker", status)
			}
		})
		cfg.Indexed.Queue = t.TempDir()
	}
	poolWithRPCHook := func(t *testing.T, denyOpening bool, funds *big.Int, fault func([]byte) (bool, bool)) (*txpool.Pool, string) {
		t.Helper()
		pool, err := txpool.New(node.InstalledView, new(uint64(0)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		rpc, err := metisrpc.NewServer(node.InstalledView, pool, auctionClock(open.OpenTime))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(rpc.Stop)
		var handler stdhttp.Handler = rpc
		if denyOpening || funds != nil || fault != nil {
			handler = stdhttp.HandlerFunc(func(out stdhttp.ResponseWriter, req *stdhttp.Request) {
				body, e := io.ReadAll(req.Body)
				if e != nil {
					t.Error(e)
					return
				}
				if funds != nil {
					var call struct {
						Method string
						ID     json.RawMessage
						Params []json.RawMessage
					}
					if e = json.Unmarshal(body, &call); e != nil {
						t.Error(e)
						return
					}
					var target common.Address
					if call.Method == "eth_getBalance" && json.Unmarshal(call.Params[0], &target) == nil && target == sender {
						out.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"result":%q}`, call.ID, hexutil.EncodeBig(funds))
						return
					}
					if call.Method == "metis_estimateTransactionFees" {
						var raw hexutil.Bytes
						var tx types.Transaction
						if json.Unmarshal(call.Params[1], &raw) != nil || tx.UnmarshalBinary(raw) != nil {
							t.Error("invalid estimate request")
							return
						}
						// The prospective NORMAL charges DA before Geth limits gas.
						if tx.Cost().Cmp(funds) >= 0 {
							t.Error("unaffordable transaction reached the estimator")
							out.Header().Set("Content-Type", "application/json")
							_, _ = fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"gas required exceeds allowance"}}`, call.ID)
							return
						}
					}
				}
				if denyOpening && bytes.Contains(body, []byte(hexutil.Encode(authenticatedRootsSelector[:]))) {
					stdhttp.Error(out, "root opening unavailable", stdhttp.StatusServiceUnavailable)
					return
				}
				req.Body = io.NopCloser(bytes.NewReader(body))
				if fault != nil {
					if fail, forward := fault(body); fail {
						if forward {
							rpc.ServeHTTP(httptest.NewRecorder(), req)
						}
						stdhttp.Error(out, "RPC unavailable", stdhttp.StatusServiceUnavailable)
						return
					}
				}
				rpc.ServeHTTP(out, req)
			})
		}
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		return pool, server.URL
	}
	freshPool := func(t *testing.T, denyOpening bool, funds *big.Int) (*txpool.Pool, string) {
		return poolWithRPCHook(t, denyOpening, funds, nil)
	}
	if cfg.Indexed != nil {
		for _, mode := range []string{"first send", "exact replay"} {
			t.Run("balance after DA/"+mode, func(t *testing.T) {
				sc, idx, permit := cfg, *cfg.Indexed, p
				sc.JournalRoot, idx.Queue = t.TempDir(), t.TempDir()
				sc.Indexed = &idx
				initAccount(sc)
				permit.AllowRebroadcast = true
				file := write("balance-permit.json", permit)
				monitor, err := telemetry.StartWorker("", sc.JournalRoot+".status.json", "executor")
				if err != nil {
					t.Fatal(err)
				}
				defer monitor.Close()
				run := func(funds *big.Int) *txpool.Pool {
					pool, url := freshPool(t, false, funds)
					sc.RPC = url
					w := worker{cfg: sc, permit: file, monitor: monitor, out: io.Discard, diagnostics: io.Discard}
					if err := w.open(ctx); err != nil {
						t.Fatal(err)
					}
					w.manager.Policy.Backoff = 0
					err := w.cycle(ctx)
					w.client.Close()
					if err = errors.Join(err, w.manager.Close()); err != nil {
						t.Fatal(err)
					}
					return pool
				}
				if mode == "exact replay" && run(nil).PooledTransaction(archived.Hash()) == nil {
					t.Fatal("missing original send")
				}
				// Execution fits exactly. The DA shortfall must survive a restart
				// while the queue is waiting for its next retry.
				for range 2 {
					if run(archived.Cost()).PooledTransaction(archived.Hash()) != nil {
						t.Fatal("submitted without DA funds")
					}
					checkSpendingBlock(t, sc, "balance")
				}
			})
		}
	}
	if cfg.Indexed != nil && (len(raws) == 1 || !mixed && len(batch.Ranges) == 2) {
		// Exercise one leaf beyond the first discovery page through the same ABI.
		t.Run("prepared single executeMessages", func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			part := batch.Ranges[0]
			if len(part.Messages) == 2 {
				// The last epoch's approval has gas for an update only. Use
				// the first, cold approval and add its right sibling to the
				// left sibling already supplied for [1,3).
				sibling := part.Messages[1].Commitments(envelope.SourceDomain, part.StartNonce+1).Leaf
				part.Messages = part.Messages[:1]
				part.AuxiliaryHashes = append(slices.Clone(part.AuxiliaryHashes), sibling)
			}
			data, err := (bridge.ExecutionBatch{Ranges: []bridge.MessageRange{part}}).Calldata()
			check(err)
			task := preparedPermit
			task.Tasks = []scheduler.Task{{Call: scheduler.Prepared{To: cfg.Dispatcher, Data: data}}}

			sc, idx, permit := cfg, *cfg.Indexed, p
			sc.JournalRoot, sc.Indexed = t.TempDir(), nil
			idx.Queue, idx.ScanLimit = t.TempDir(), 1
			initAccount(sc)
			first, url := freshPool(t, false, nil)
			sc.RPC = url
			var diag bytes.Buffer
			signer := worker{cfg: sc, permit: write("single-task.json", task), out: io.Discard, diagnostics: &diag}
			check(signer.open(ctx))
			signer.manager.Policy.Backoff = 0
			_, view, err := signer.head(ctx)
			check(err)
			err = signer.prepared(ctx, signer.manager, view, archived.Nonce())
			signer.client.Close()
			check(errors.Join(err, signer.manager.Close()))
			_, signed, _, err := first.PendingAccount(sender)
			if err != nil || len(signed) != 1 {
				t.Fatal("missing Prepared single", err, diag.String())
			}
			empty, url := freshPool(t, true, nil)
			sc.RPC, sc.Indexed, permit.AllowRebroadcast = url, &idx, true
			replay := worker{cfg: sc, permit: write("single-index.json", permit), out: io.Discard, diagnostics: io.Discard}
			check(replay.open(ctx))
			defer replay.client.Close()
			defer func() { _ = replay.manager.Close() }()
			replay.manager.Policy.Backoff = 0
			n, err := replay.manager.Reconcile(ctx, view)
			check(err)
			check(replay.scan(ctx, replay.manager, view, n, nil, nil, time.Now()))
			q, err := scheduler.OpenQueue(idx.Queue, sc.Domain)
			check(err)
			defer func() { _ = q.Close() }()
			held, err := q.ReservedBatch(n)
			if err != nil || len(held) != 1 || held[0].Due.Nonce != part.StartNonce || held[0].Domain != envelope.SourceDomain {
				t.Fatal("lost journal position", part.StartNonce, held, err)
			}
			r, err := replay.manager.Record(n)
			check(err)
			if empty.PooledTransaction(signed[0].Hash()) == nil || len(r.Versions) != 1 || r.Versions[0].SigningAttempts != 1 || r.Versions[0].Attempts != 2 {
				t.Fatal("missing exact replay", replay.recovery)
			}
		})
	}
	if cfg.Indexed != nil && len(raws) == 1 {
		if envelope.MessageType == bridge.AssetTransferKind {
			for _, mode := range []string{"replacement", "replay", "manual", "lost replacement", "second replacement fails", "submit outage", "budgets"} {
				t.Run("capped single preserves queue progress/"+mode, func(t *testing.T) {
					check := func(err error) {
						t.Helper()
						if err != nil {
							t.Fatal(err)
						}
					}
					sc, idx, permit := cfg, *cfg.Indexed, p
					sc.JournalRoot, idx.Queue, idx.ScanLimit = t.TempDir(), t.TempDir(), 1
					sc.Indexed = &idx
					initAccount(sc)
					permit.AllowAutoReplace, permit.AllowRebroadcast = true, false
					first, url := freshPool(t, false, nil)
					sc.RPC = url
					w := worker{cfg: sc, permit: write("capped.json", permit), out: io.Discard, diagnostics: io.Discard}
					check(w.open(ctx))
					defer w.client.Close()
					defer func() { _ = w.manager.Close() }()
					_, view, err := w.head(ctx)
					check(err)
					w.manager.Policy.Backoff, w.manager.Policy.StaleAfter, w.manager.Policy.BumpCooldown = 0, 0, 0
					now := time.Now().Add(time.Minute)
					check(w.scan(ctx, w.manager, view, archived.Nonce(), nil, nil, now))
					// Carry an outstanding I/O failure through the price refusal
					// and a subsequent observation-only restart.
					q, err := scheduler.OpenQueue(idx.Queue, sc.Domain)
					check(err)
					check(q.RetryBatch(archived.Nonce(), now.Add(time.Second)))
					check(q.Close())
					var empty *txpool.Pool
					var failReconcile atomic.Bool
					var sends atomic.Int32
					if mode != "replacement" {
						if first.PooledTransaction(archived.Hash()) == nil {
							t.Fatal("missing initial send")
						}
						w.client.Close()
						check(w.manager.Close())
						empty, url = poolWithRPCHook(t, false, nil, func(body []byte) (bool, bool) {
							if bytes.Contains(body, []byte("eth_chainId")) && failReconcile.Swap(false) {
								return true, false
							}
							if !bytes.Contains(body, []byte("eth_sendRawTransaction")) {
								return false, false
							}
							if mode == "second replacement fails" && sends.Add(1) == 2 {
								return true, false
							}
							if mode == "manual" {
								// Queue persistence and close must finish before sending.
								q, err := scheduler.OpenQueue(idx.Queue, sc.Domain)
								if err != nil {
									t.Error("queue still open at broadcast", err)
								} else if err = q.Close(); err != nil {
									t.Error(err)
								}
							}
							return mode == "lost replacement", true
						})
						w.cfg.RPC = url
						permit.AllowRebroadcast, permit.AllowAutoReplace = true, false
						permit.FeeCapWei = new(big.Int).Sub(p.FeeCapWei, big.NewInt(1))
						w.permit = write("narrow.json", permit)
						check(w.open(ctx))
						defer w.client.Close()
						w.manager.Policy.Backoff = 0
						_, err = w.manager.Reconcile(ctx, view)
						check(err)
					}
					if err = w.scan(ctx, w.manager, view, archived.Nonce(), nil, nil, now.Add(time.Second)); !errors.Is(err, txmanager.ErrFeeCap) {
						t.Fatal("missing fee ceiling", err)
					}
					monitor, err := telemetry.StartWorker("", sc.JournalRoot+".status.json", "executor")
					check(err)
					defer monitor.Close()
					w.monitor = monitor
					check(w.cycle(ctx))
					checkSpendingBlock(t, sc, "fee_cap")
					outage := errors.New("balance unavailable")
					if err = w.scan(ctx, w.manager, view, archived.Nonce(), nil, outage, now.Add(2*time.Second)); !errors.Is(err, outage) {
						t.Fatal("missing balance error", err)
					}
					q, err = scheduler.OpenQueue(idx.Queue, sc.Domain)
					check(err)
					rows, err := q.Ready(envelope.SourceDomain, now.Add(time.Second), 1)
					check(err)
					if len(rows) != 1 || rows[0].Nonce != 1 {
						t.Fatal("capped message blocked next row", rows)
					}
					rows, err = q.Ready(envelope.SourceDomain, now.Add(time.Minute), 2)
					check(err)
					if len(rows) != 2 || rows[1].Nonce != 0 || rows[1].Failures != 1 || rows[1].At != uint64(now.Add(6*time.Second).UnixMilli()) || rows[1].TransactionNonce == nil || *rows[1].TransactionNonce != archived.Nonce() || rows[1].ProposedMessage != commitments.MessageID {
						t.Fatal("capped message lost its binding", rows)
					}
					check(q.Close())
					if mode != "replacement" {
						if empty.PooledTransaction(archived.Hash()) != nil {
							t.Fatal("replayed above the current fee limit")
						}
						permit.FeeCapWei = p.FeeCapWei
						w.permit = write("restored.json", permit)
						retry := now.Add(6 * time.Second)
						expected := archived.Hash()
						switch mode {
						case "submit outage":
							failReconcile.Store(true)
							check(w.scan(ctx, w.manager, view, archived.Nonce(), nil, nil, retry))
							if failReconcile.Load() || empty.PooledTransaction(expected) != nil {
								t.Fatal("missing submit outage")
							}
							check(w.cycle(ctx))
							checkSpendingBlock(t, sc, "fee_cap")
							check(w.scan(ctx, w.manager, view, archived.Nonce(), nil, nil, retry.Add(time.Minute)))
						case "manual", "lost replacement", "second replacement fails":
							check(w.manager.Close())
							w.client.Close()
							op := txmanager.Operation{Action: txmanager.Replay, Nonce: archived.Nonce(), ExpectedHash: archived.Hash(), Apply: true, ID: "recover-capped"}
							file := write("manual.json", w.cfg)
							if mode != "manual" {
								op.Action = txmanager.Replace
								permit.FeeCapWei = new(big.Int).Lsh(p.FeeCapWei, 1)
								permit.TipCapWei = new(big.Int).Lsh(p.TipCapWei, 1)
								w.permit = write("bumped.json", permit)
								if mode == "second replacement fails" {
									var result bytes.Buffer
									check(Transaction(ctx, &result, file, w.permit, op))
									var accepted struct{ Hash common.Hash }
									check(json.Unmarshal(result.Bytes(), &accepted))
									expected = accepted.Hash
									op.ID, op.ExpectedHash = "second-bump", expected
									permit.FeeCapWei = new(big.Int).Lsh(p.FeeCapWei, 2)
									permit.TipCapWei = new(big.Int).Lsh(p.TipCapWei, 2)
									w.permit = write("second-bump.json", permit)
								}
								if err := Transaction(ctx, io.Discard, file, w.permit, op); err == nil {
									t.Fatal("missing failed response")
								}
								if mode == "second replacement fails" && sends.Load() != 2 {
									t.Fatal("second replacement did not reach node")
								}
							} else {
								for range 2 {
									var result bytes.Buffer
									check(Transaction(ctx, &result, file, w.permit, op))
									if !strings.Contains(result.String(), expected.Hex()) {
										t.Fatal("missing accepted hash", result.String())
									}
								}
							}
							q, err := scheduler.OpenQueue(idx.Queue, sc.Domain)
							check(err)
							held, err := q.ReservedBatch(archived.Nonce())
							check(errors.Join(err, q.Close()))
							if len(held) != 1 || held[0].Due.At != uint64(retry.UnixMilli()) || held[0].Due.Failures != 1 || held[0].Due.ProposedMessage != commitments.MessageID {
								t.Fatal("manual replay changed pending binding or deadline", held)
							}
							check(w.open(ctx))
							defer w.client.Close()
							if mode == "lost replacement" {
								r, err := w.manager.Record(archived.Nonce())
								check(err)
								if len(r.Versions) != 2 {
									t.Fatal("missing signed replacement")
								}
								expected = r.Versions[1].Hash
								if empty.PooledTransaction(expected) == nil {
									t.Fatal("replacement not accepted")
								}
							}
						case "budgets":
							for _, reason := range []string{"daily_budget", "authorization_budget", "balance", "budget"} {
								limited := permit
								w.cfg.DailyBudgetWei, w.cfg.MinBalanceWei = sc.DailyBudgetWei, sc.MinBalanceWei
								switch reason {
								case "daily_budget":
									w.cfg.DailyBudgetWei = big.NewInt(1)
								case "authorization_budget":
									limited.CumulativeBudgetWei = big.NewInt(1)
								case "balance":
									w.cfg.MinBalanceWei = new(big.Int).Lsh(big.NewInt(1), 200)
								case "budget":
									limited.MaxNetworkFeeWei = big.NewInt(1)
								}
								w.permit = write("limited.json", limited)
								check(w.scan(ctx, w.manager, view, archived.Nonce(), nil, nil, retry))
								check(w.cycle(ctx))
								checkSpendingBlock(t, sc, reason)
								if empty.PooledTransaction(archived.Hash()) != nil {
									t.Fatal("submitted during budget refusal", reason)
								}
								retry = retry.Add(time.Duration(idx.RetrySeconds) * time.Second)
							}
							w.permit = write("renewed.json", permit)
							check(w.scan(ctx, w.manager, view, archived.Nonce(), nil, nil, retry))
						default:
							check(w.scan(ctx, w.manager, view, archived.Nonce(), nil, nil, retry))
						}
						check(w.cycle(ctx))
						status, err := jsonfile.Read[struct{ LastError string }](sc.JournalRoot + ".status.json")
						if err != nil || status.LastError != "" || empty.PooledTransaction(expected) == nil {
							t.Fatal("fee block after authorized replay", status, err)
						}
					}
				})
			}
		}
		for _, tc := range []struct {
			name               string
			replace, raiseCaps bool
		}{
			{"single replay without root opening", false, false},
			{"capped single replacement without root opening", true, false},
			{"automatic replacement with more gas", true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sc := cfg
				sc.JournalRoot = t.TempDir()
				idx := *cfg.Indexed
				idx.Queue = t.TempDir()
				sc.Indexed = &idx
				initAccount(sc)
				permit := p
				permit.AllowRebroadcast = true
				permit.AllowAutoReplace = tc.replace
				monitor, e := telemetry.StartWorker("", sc.JournalRoot+".status.json", "executor")
				if e != nil {
					t.Fatal(e)
				}
				defer monitor.Close()
				for _, restart := range []bool{false, true} {
					if restart {
						permit.GasLimit += 1_000_000
						if tc.raiseCaps {
							permit.FeeCapWei = new(big.Int).Lsh(p.FeeCapWei, 1)
							permit.TipCapWei = new(big.Int).Lsh(p.TipCapWei, 1)
						}
					}
					file := write("replay.json", permit)
					empty, url := freshPool(t, restart && !tc.raiseCaps, nil)
					sc.RPC = url
					w := worker{cfg: sc, permit: file, monitor: monitor, out: io.Discard, diagnostics: io.Discard}
					if e := w.open(ctx); e != nil {
						t.Fatal(e)
					}
					w.manager.Policy.Backoff, w.manager.Policy.StaleAfter, w.manager.Policy.BumpCooldown = 0, 0, 0
					err := w.cycle(ctx)
					r, e := w.manager.Record(archived.Nonce())
					w.client.Close()
					if err = errors.Join(err, e, w.manager.Close()); err != nil {
						t.Fatal(err)
					}
					if restart && tc.raiseCaps {
						if len(r.Versions) != 2 || r.Versions[0].Hash != archived.Hash() {
							t.Fatal("missing automatic replacement", w.recovery)
						}
						v := r.Versions[1]
						tx := empty.PooledTransaction(v.Hash)
						if tx == nil || tx.Gas() != permit.GasLimit || v.Reservation.MaxExecutionFeeWei.Cmp(tx.Cost()) != 0 {
							t.Fatal("wrong automatic replacement gas or reservation")
						}
					} else if empty.PooledTransaction(archived.Hash()) == nil || len(r.Versions) != 1 || r.Versions[0].SigningAttempts != 1 || restart && r.Versions[0].Attempts != 2 {
						t.Fatal("missing exact single send, replay", restart, w.recovery)
					}
				}
			})
		}
	}
	if cfg.Indexed != nil && len(raws) > 1 && !mixed {
		for _, tc := range []struct {
			name      string
			broadcast txmanager.Result
			disabled  int
		}{
			{"disabled after signing", "", 0},
			{"disabled after signing last approval", "", 2},
			{"disabled after unknown broadcast", txmanager.Unknown, 0},
			{"disabled after accepted broadcast", txmanager.Accepted, 0},
		} {
			if tc.disabled >= len(raws) {
				continue
			}
			t.Run(tc.name, func(t *testing.T) {
				sc, idx := cfg, *cfg.Indexed
				sc.JournalRoot, idx.Queue = t.TempDir(), t.TempDir()
				sc.Indexed = &idx
				initAccount(sc)
				permit := p
				permit.AllowRebroadcast, permit.AllowAutoReplace = true, true
				// Keep the original pool independent of the post-restart fork.
				original, url := poolWithRPCHook(t, false, nil, func(body []byte) (bool, bool) {
					drop := tc.broadcast == txmanager.Unknown && bytes.Contains(body, []byte("eth_sendRawTransaction"))
					return drop, drop
				})
				sc.RPC = url
				verifyDisabledRecovery(t, sc, permit, img, history, delivery, &archived, raws, nonces, tc.broadcast, tc.disabled, original)
			})
		}
	}
	// An independent public pool must receive the same ordered prefix when a
	// tighter byte or fee limit excludes the complete original transaction.
	if cfg.Indexed != nil && len(raws) > 1 {
		var estimate metisrpc.FeeEstimate
		unsigned := types.NewTx(&types.DynamicFeeTx{Nonce: archived.Nonce(), ChainID: archived.ChainId(), GasFeeCap: archived.GasFeeCap(), GasTipCap: archived.GasTipCap(), Gas: archived.Gas(), To: archived.To(), Data: archived.Data()})
		wire, err := unsigned.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		if err = client.Client().CallContext(ctx, &estimate, "metis_estimateTransactionFees", sender, hexutil.Bytes(wire)); err != nil {
			t.Fatal(err)
		}
		newPool := func(t *testing.T) (*txpool.Pool, string) { return freshPool(t, false, nil) }
		for _, lost := range []bool{false, true} {
			name := "manual cancellation replay"
			if lost {
				name = "lost cancellation signature then replay"
			}
			t.Run(name, func(t *testing.T) {
				sc := cfg
				sc.Indexed, sc.JournalRoot = nil, t.TempDir()
				first, url := newPool(t)
				sc.RPC = url
				initAccount(sc)
				config := write("original.json", sc)
				if e := executionLoop(ctx, io.Discard, io.Discard, config, write("original-task.json", preparedPermit), time.Second, time.Minute, true); e != nil {
					t.Fatal(e)
				}
				record := func() txmanager.Record {
					t.Helper()
					m, e := txmanager.ReadOnly(sc.JournalRoot, sc.Domain)
					if e != nil {
						t.Fatal(e)
					}
					r, e := m.Record(archived.Nonce())
					if e = errors.Join(e, m.Close()); e != nil {
						t.Fatal(e)
					}
					return r
				}
				r := record()
				permit := preparedPermit
				permit.Tasks = nil
				permit.Authorization = common.Hash{2}
				permit.Cancel = &scheduler.Cancellation{Nonce: archived.Nonce(), Intent: r.ID}
				permit.FeeCapWei = new(big.Int).Lsh(p.FeeCapWei, 1)
				permit.TipCapWei = new(big.Int).Lsh(p.TipCapWei, 1)
				op := txmanager.Operation{Action: txmanager.ActionCancel, Nonce: archived.Nonce(), Intent: r.ID, Apply: true, ID: "cancel"}
				signs := uint64(1)
				if lost {
					signs++
					recoverLostCancellation(t, sc, permit, op, signing.Transaction{Key: key}, first, record)
				} else if e := Transaction(ctx, io.Discard, config, write("cancel.json", permit), op); e != nil {
					t.Fatal(e)
				}
				cancel := record().Versions[1]
				tx := first.PooledTransaction(cancel.Hash)
				if tx == nil {
					t.Fatal("missing cancellation")
				}
				permit.FeeCapWei, permit.TipCapWei = tx.GasFeeCap(), tx.GasTipCap()
				empty, url := newPool(t)
				sc.RPC = url
				config = write("restart.json", sc)
				file := write("bounded-cancel.json", permit)
				op = txmanager.Operation{Action: txmanager.Replay, Nonce: archived.Nonce(), ExpectedHash: cancel.Hash}
				if e := Transaction(ctx, io.Discard, config, file, op); !errors.Is(e, txmanager.ErrBusy) {
					t.Fatal("missing intent", e)
				}
				op.Intent = r.ID
				wrong := permit
				wrong.Authorization = common.Hash{3}
				if e := Transaction(ctx, io.Discard, config, write("wrong.json", wrong), op); e == nil {
					t.Fatal("changed authority")
				}
				if e := Transaction(ctx, io.Discard, config, file, op); e != nil || empty.PooledTransaction(cancel.Hash) != nil {
					t.Fatal("preview", e)
				}
				op.Apply, op.ID = true, "replay-cancel"
				if e := Transaction(ctx, io.Discard, config, file, op); e != nil {
					t.Fatal(e)
				}
				// A completed operation is an offline lookup even after expiry.
				expired := permit
				expired.Expires = time.Now().Add(-time.Hour)
				var saved bytes.Buffer
				expiredFile := write("expired.json", expired)
				if e := Transaction(ctx, &saved, config, expiredFile, op); e != nil || !strings.Contains(saved.String(), cancel.Hash.Hex()) {
					t.Error("lost completed operation after expiry", saved.String(), e)
				}
				if e := Transaction(ctx, io.Discard, config, write("changed.json", wrong), op); e == nil || !strings.Contains(e.Error(), "operation ID conflict") {
					t.Error("changed binding", e)
				}
				op.ID = "fresh-after-expiry"
				if e := Transaction(ctx, io.Discard, config, expiredFile, op); e == nil || !strings.Contains(e.Error(), "expired or invalid") {
					t.Fatal("expired permission accepted for new operation", e)
				}
				after := record()
				if len(after.Versions) != 2 || after.Versions[1].SigningAttempts != signs || after.Versions[1].Attempts != 2 || empty.PooledTransaction(cancel.Hash) == nil {
					t.Fatal("cancellation was not replayed exactly")
				}
			})
		}
		for _, capKind := range []string{"price", "total", "balance", "balance after DA"} {
			t.Run("capped automatic replacement "+capKind, func(t *testing.T) {
				sc := cfg
				sc.Indexed, sc.JournalRoot = nil, t.TempDir()
				monitor, err := telemetry.StartWorker("", sc.JournalRoot+".status.json", "executor")
				if err != nil {
					t.Fatal(err)
				}
				defer monitor.Close()
				initAccount(sc)
				// Start a fresh pool at the same installed parent for each cycle.
				// After the first send, recover once from prepared calldata and
				// once from the index with an empty queue.
				for cycle, permit := range []scheduler.Permission{preparedPermit, preparedPermit, p} {
					if permit.Indexed {
						idx := *cfg.Indexed
						idx.Queue = t.TempDir()
						sc.Indexed = &idx
					}
					var funds *big.Int
					if cycle > 0 && capKind != "price" {
						permit.FeeCapWei = new(big.Int).Lsh(p.FeeCapWei, 1)
						permit.TipCapWei = new(big.Int).Lsh(p.TipCapWei, 1)
						switch capKind {
						case "balance":
							funds = estimate.Required.ToInt()
						case "balance after DA":
							// Exactly cover the doubled execution cap, with nothing left for DA.
							funds = new(big.Int).Lsh(archived.Cost(), 1)
							bump := uint64(100)
							sc.Recovery.PriceBumpPercent = &bump
						default:
							permit.MaxNetworkFeeWei = estimate.Required.ToInt()
						}
					}
					permit.AllowAutoReplace, permit.AllowRebroadcast = true, true
					file := write("permit.json", permit)
					pool, url := freshPool(t, permit.Indexed && capKind == "price", funds)
					sc.RPC = url
					var diag bytes.Buffer
					w := worker{cfg: sc, permit: file, monitor: monitor, out: io.Discard, diagnostics: &diag}
					if err := w.open(ctx); err != nil {
						t.Fatal(err)
					}
					policy := &w.manager.Policy
					policy.Backoff, policy.StaleAfter, policy.BumpCooldown = 0, 0, 0
					err := w.cycle(ctx)
					w.client.Close()
					if err = errors.Join(err, w.manager.Close()); err != nil {
						t.Fatal(err)
					}
					if pool.PooledTransaction(archived.Hash()) == nil {
						t.Fatal("missing original transaction in empty pool", cycle, w.recovery, diag.String())
					}
				}
			})
		}
		if mixed {
			for _, tc := range []struct {
				name      string
				positions []int
			}{
				{"different-length", []int{2, 4}},
				{"different-order", []int{3, 1, 0}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					sc := cfg
					sc.JournalRoot = t.TempDir()
					idx := *cfg.Indexed
					idx.Queue, idx.ScanLimit = t.TempDir(), 1
					domain := envelope.SourceDomain
					q, err := scheduler.OpenQueue(idx.Queue, cfg.Domain)
					if err != nil {
						t.Fatal(err)
					}
					// Crash after reserving N but before writing the journal.
					now := time.Now()
					if err := q.Discover(domain, 5, 5, now); err != nil {
						t.Fatal(err)
					}
					rows, err := q.Ready(domain, now, 5)
					if err != nil || len(rows) != 5 {
						t.Fatal(rows, err)
					}
					var stale []scheduler.Reservation
					for _, n := range tc.positions {
						stale = append(stale, scheduler.Reservation{Domain: domain, Due: rows[n]})
					}
					err = q.Reserve(stale, now.Add(time.Hour), archived.Nonce())
					if err = errors.Join(err, q.Close()); err != nil {
						t.Fatal(err)
					}
					first, url := newPool(t)
					sc.RPC, sc.Indexed = url, nil
					initAccount(sc)
					if err := executionLoop(ctx, io.Discard, io.Discard, write("prepared.json", sc), write("tasks.json", preparedPermit), time.Second, time.Minute, true); err != nil {
						t.Fatal(err)
					}
					if first.PooledTransaction(archived.Hash()) == nil {
						t.Fatal("prepared batch was not signed")
					}
					empty, url := newPool(t)
					sc.RPC, sc.Indexed = url, &idx
					indexedFile, permitFile := write("indexed.json", sc), write("permission.json", p)
					if err := executionLoop(ctx, io.Discard, io.Discard, indexedFile, permitFile, time.Second, time.Minute, true); err != nil {
						t.Fatal(err)
					}
					if empty.PooledTransaction(archived.Hash()) != nil {
						t.Fatal("restoring reservations replayed without automatic rebroadcast permission")
					}
					if err := Transaction(ctx, io.Discard, indexedFile, permitFile, txmanager.Operation{Action: "rebroadcast", Apply: true, ID: "replay", Nonce: archived.Nonce(), ExpectedHash: archived.Hash()}); err != nil {
						t.Fatal(err)
					}
					if empty.PooledTransaction(archived.Hash()) == nil {
						t.Fatal("stale reservation blocked exact rebroadcast")
					}
					q, err = scheduler.OpenQueue(idx.Queue, cfg.Domain)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = q.Close() }()
					rows, err = q.Ready(domain, now.Add(2*time.Hour), 6)
					if err != nil || len(rows) != 5 {
						t.Fatal("missing or duplicate queue rows", rows, err)
					}
					if rows[1].At >= rows[2].At {
						t.Fatal("released messages must be due before the rebroadcast batch", rows)
					}
					for i, n := range []uint64{2, 4, 0, 1, 3} {
						if rows[i].Nonce != n || (rows[i].TransactionNonce != nil) != (i >= 2) {
							t.Fatal("unexpected reservation after rebroadcast", rows)
						}
					}
				})
			}
		}
		for _, bound := range []string{"bytes", "DA", "messages"} {
			splitPool, url := newPool(t)
			sc := cfg
			sc.RPC = url
			sc.JournalRoot = t.TempDir()
			initAccount(sc)
			idx := *cfg.Indexed
			idx.Queue = t.TempDir()
			sc.Indexed = &idx
			permit := p
			switch bound {
			case "messages":
				permit.MaxMessages = 1
			case "bytes":
				permit.MaxMessages = 0
				permit.MaxCalldataBytes = uint64(len(archived.Data()) - 1)
			case "DA":
				permit.MaxNetworkFeeWei = new(big.Int).Sub(estimate.Required.ToInt(), big.NewInt(1))
			}
			// This archive starts with a proved no-code Generic at nonce zero.
			checkStop := !mixed && envelope.SourceNonce == 1 && envelope.MessageType == bridge.GenericCallKind
			var waitingID common.Hash
			if checkStop {
				x, err := indexer.OpenReadOnly(idx.Directory)
				if err != nil {
					t.Fatal(err)
				}
				domain, err := cfg.Source.Hash()
				if err != nil {
					t.Fatal(err)
				}
				raw, err := x.Envelope(domain, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, _, waiting, err := bridge.DecodeGeneric(cfg.Source, 0, raw)
				if err != nil {
					t.Fatal(err)
				}
				waitingID = waiting.MessageID
				if bound == "DA" {
					worker := w
					worker.permit = write("indexed-permission.json", permit)
					checkMissingNoCodeProof(t, worker, x, domain, waitingID)
				}
				_ = x.Close()
				idx.NoCodeWaitSeconds = new(uint32)
				if bound == "DA" {
					capped := permit
					capped.MaxCalldataBytes = 1
					for _, scanLimit := range []uint64{2, 1} {
						idx.ScanLimit = scanLimit
						idx.Queue = t.TempDir()
						if err = executionLoop(ctx, io.Discard, io.Discard, write("capped.json", sc), write("permission.json", capped), time.Second, time.Minute, true); err != nil {
							t.Fatal(err)
						}
						q, err := scheduler.OpenQueue(idx.Queue, cfg.Domain)
						if err != nil {
							t.Fatal(err)
						}
						stop, err := q.Stopped(waitingID)
						_ = q.Close()
						if err != nil || stop.Reason != "NoExecutableTarget" {
							t.Fatalf("scan limit %d, calldata cap 1: missing local stop: %v", scanLimit, err)
						}
						_, pending, _, err := splitPool.PendingAccount(sender)
						if err != nil || len(pending) != 0 {
							t.Fatal("calldata cap admitted a transaction", pending, err)
						}
					}
					idx.ScanLimit = cfg.Indexed.ScanLimit
				} else {
					// Seed two prior observations. At the exact cutoff only nonce 1 has code.
					wait := uint32(10)
					idx.NoCodeWaitSeconds = &wait
					_, view, err := w.head(ctx)
					if err != nil {
						t.Fatal(err)
					}
					q, err := scheduler.OpenQueue(idx.Queue, cfg.Domain)
					if err != nil {
						t.Fatal(err)
					}
					at := time.Unix(1, 0)
					if err := q.Discover(domain, 2, 2, at); err != nil {
						t.Fatal(err)
					}
					rows, err := q.Ready(domain, at, 2)
					if err != nil || len(rows) != 2 {
						t.Fatal(rows, err)
					}
					ids := []common.Hash{waitingID, commitments.MessageID}
					for _, row := range rows {
						stop, err := q.ObserveNoCode(domain, row, ids[row.Nonce], common.Hash{}, view.Block.Time-uint64(wait), wait, at)
						if err != nil || stop != nil {
							t.Fatal(stop, err)
						}
					}
					if err := q.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err = executionLoop(ctx, io.Discard, io.Discard, write("split.json", sc), write("permission.json", permit), time.Second, time.Minute, true); err != nil {
				t.Fatal(bound, err)
			}
			if checkStop {
				q, err := scheduler.OpenQueue(idx.Queue, cfg.Domain)
				if err != nil {
					t.Fatal(err)
				}
				stop, err := q.Stopped(waitingID)
				_ = q.Close()
				if err != nil || stop.Reason != "NoExecutableTarget" || stop.Message != waitingID || stop.Block != node.Head().ExecutionHash || stop.BlockTime-stop.FirstObserved != uint64(*idx.NoCodeWaitSeconds) {
					t.Fatal("missing pinned local stop", stop, err)
				}
				outcome, err := w.dispatcherAt(stop.Block).MessageStatus(ctx, waitingID)
				if err != nil || outcome != bridge.StatusNone {
					t.Fatal("stopped Generic consumed", outcome, err)
				}
			}

			_, ready, _, err := splitPool.PendingAccount(sender)
			if err != nil || len(ready) != 1 {
				t.Fatal("wrong number of submissions after splitting", bound, err)
			}
			messages, err := w.decodeCall(w.cfg.Source, scheduler.Prepared{To: cfg.Dispatcher, Data: ready[0].Data()})
			want := 1
			if method.Sig == bridge.ExecuteMessagesSignature && bound != "messages" {
				want = 2
			}
			if err != nil || len(messages) != want {
				t.Fatal("wrong prefix after splitting", bound, err)
			}
			for i, msg := range messages {
				_, source, err := bridge.DecodeAppended(cfg.Source, nonces[i], raws[i])
				if err != nil || msg.ID != source.MessageID {
					t.Fatal("different source message after splitting", bound, i, err)
				}
			}
			t.Logf("%s limit signed ordered prefix of %d/%d messages in %s", bound, want, len(raws), ready[0].Hash())
		}
	}
	cfgFile, pFile := write("config.json", cfg), write("permission.json", p)
	if err = executionLoop(ctx, io.Discard, io.Discard, cfgFile, pFile, time.Second, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	var recoveredQueues []string
	if cfg.Indexed != nil && len(raws) == 1 && envelope.MessageType == bridge.AssetTransferKind {
		// Put the signed asset behind the other asset, then include it
		// before the next scan. Check its full receipt with the other queues.
		idx, permit := *cfg.Indexed, p
		idx.Queue, idx.ScanLimit = t.TempDir(), 1
		t.Run("active single outside scan page", func(t *testing.T) {
			recoveredQueues = append(recoveredQueues, idx.Queue)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			q, err := scheduler.OpenQueue(idx.Queue, cfg.Domain)
			check(err)
			check(q.Discover(envelope.SourceDomain, 2, 2, now.Add(-time.Minute)))
			rows, err := q.Ready(envelope.SourceDomain, now, 2)
			check(err)
			check(q.Update(envelope.SourceDomain, rows[0], &now, nil, nil))
			check(q.Close())
			permit.AllowAutoReplace, permit.AllowRebroadcast = true, false
			active := worker{cfg: cfg, permit: write("active.json", permit), out: io.Discard, diagnostics: io.Discard}
			active.cfg.Indexed = &idx
			check(active.open(ctx))
			defer active.client.Close()
			defer func() { _ = active.manager.Close() }()
			active.manager.Policy.StaleAfter, active.manager.Policy.BumpCooldown = 0, 0
			_, view, err := active.head(ctx)
			check(err)
			n, err := active.manager.Reconcile(ctx, view)
			check(err)
			if err = active.scan(ctx, active.manager, view, n, nil, nil, now); !errors.Is(err, txmanager.ErrFeeCap) {
				t.Fatal("missing replacement ceiling outside scan page", err)
			}
		})
	}
	if cfg.Indexed != nil && len(raws) > 1 {
		t.Run("changed proposal before batch recovery", func(t *testing.T) {
			check := func(e error) {
				t.Helper()
				if e != nil {
					t.Fatal(e)
				}
			}
			sc := cfg
			idx := *cfg.Indexed
			idx.Queue = t.TempDir()
			sc.Indexed = &idx
			q, e := scheduler.OpenQueue(idx.Queue, sc.Domain)
			check(e)
			now := time.Now()
			domain := envelope.SourceDomain
			check(q.Discover(domain, 1, 1, now))
			rows, e := q.Ready(domain, now, 1)
			check(e)
			// A queue restored from the wrong snapshot proposes a different
			// message at position zero. Neither recovery path may detach it.
			x, e := indexer.OpenReadOnly(idx.Directory)
			check(e)
			indexed, e := x.Envelope(domain, 0)
			check(errors.Join(e, x.Close()))
			_, original, e := bridge.DecodeAppended(sc.Source, 0, indexed)
			check(e)
			rows[0].ProposedMessage = original.MessageID
			rows[0].ProposedMessage[0] ^= 1
			check(q.Reserve([]scheduler.Reservation{{Domain: domain, Due: rows[0]}}, now.Add(time.Hour), archived.Nonce()))
			check(q.Close())
			file := write("drift.json", sc)
			err := executionLoop(ctx, io.Discard, io.Discard, file, pFile, time.Second, time.Minute, true)
			if err == nil || !strings.Contains(err.Error(), "queue proposal differs") {
				t.Error("automatic restore ignored changed proposal", err)
			}
			op := txmanager.Operation{Action: txmanager.Replay, Nonce: archived.Nonce(), ExpectedHash: archived.Hash(), ID: "drift", Apply: true}
			if err := Transaction(ctx, io.Discard, file, pFile, op); err == nil || !strings.Contains(err.Error(), "queue proposal differs") {
				t.Error("manual restore ignored changed proposal", err)
			}
			q, e = scheduler.OpenQueue(idx.Queue, sc.Domain)
			check(e)
			held, e := q.ReservedBatch(archived.Nonce())
			if e != nil || len(held) != 1 || held[0].Due.ProposedMessage != rows[0].ProposedMessage {
				t.Fatal("changed reservation", e)
			}
			// Restore the matching snapshot. A valid stale proposal must
			// allow the journal batch to take over without a new signature.
			held[0].Due.ProposedMessage = original.MessageID
			check(q.Reserve(held, now.Add(time.Hour), archived.Nonce()))
			check(q.Close())
			check(executionLoop(ctx, io.Discard, io.Discard, file, pFile, time.Second, time.Minute, true))
			q, e = scheduler.OpenQueue(idx.Queue, sc.Domain)
			check(e)
			held, e = q.ReservedBatch(archived.Nonce())
			check(errors.Join(e, q.Close()))
			if len(held) != len(raws) {
				t.Fatal("failed to restore signed batch", len(held))
			}
		})
	}
	if cfg.Indexed != nil {
		restartNode := node
		if mixed && workerIndex == 1 {
			fresh := deliveryInput
			fresh.Transactions = deliveryInput.Transactions[1:2]
			run, err := node.PreExecuteNormal(ctx, &open, delivery.Winner.Bid.SequencerIndex, &protocol.Quote{BidGwei: delivery.Winner.Bid.Amount, CandidateInput: fresh})
			if err != nil {
				t.Fatal(err)
			}
			checkFreshMixedReceipt(t, cfg, run.Execution.Receipts[0], raws, receipts[0].Receipt, workerReceipt.Receipt)
			restartNode = headAfterPublicDelivery(t, img, history, delivery, deliveryInput.Transactions[0], receipts[0].Receipt.TxHash)
		}
		restartedPool, err := txpool.New(restartNode.InstalledView, new(uint64(0)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = restartedPool.Close() }()
		rpc, err := metisrpc.NewServer(restartNode.InstalledView, restartedPool, auctionClock(max(open.OpenTime, restartNode.Head().Time+1)))
		if err != nil {
			t.Fatal(err)
		}
		defer rpc.Stop()
		var handler stdhttp.Handler = rpc
		if restartNode != node {
			// Only the publicly settled member is an asset. Neither replay nor
			// replacement should query its route for principal reserves.
			routeCall := []byte(hexutil.Encode(bridge.RouteCall(envelope.Asset.MappingCommitment)))
			handler = stdhttp.HandlerFunc(func(out stdhttp.ResponseWriter, req *stdhttp.Request) {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					t.Error(err)
					return
				}
				if bytes.Contains(body, routeCall) {
					t.Error("checked principal reserves for publicly settled asset")
				}
				req.Body = io.NopCloser(bytes.NewReader(body))
				rpc.ServeHTTP(out, req)
			})
		}
		server := httptest.NewServer(handler)
		defer server.Close()
		restarted := cfg
		idx := *cfg.Indexed
		idx.ScanLimit = 1
		if len(raws) == 1 {
			// Lose the entire queue before manual replay. Install the archived
			// delivery before the worker gets a chance to rediscover the message.
			idx.Queue = t.TempDir()
			recoveredQueues = append(recoveredQueues, idx.Queue)
		} else if restartNode != node {
			idx.Queue = t.TempDir()
		}
		idx.NoCodeWaitSeconds = new(uint32)
		restarted.Indexed, restarted.RPC = &idx, server.URL
		t.Run("indexed replay preflight", func(t *testing.T) {
			op := txmanager.Operation{Action: txmanager.Replay, Nonce: archived.Nonce(), ExpectedHash: archived.Hash()}
			queue := filepath.Join(t.TempDir(), "new-queue")
			for _, tc := range []struct {
				queue string
				retry uint32
			}{{"", idx.RetrySeconds}, {queue, 0}, {queue, cfg.MaxRetrySeconds + 1}} {
				sc, schedule := restarted, idx
				schedule.Queue, schedule.RetrySeconds = tc.queue, tc.retry
				sc.Indexed = &schedule
				file := write("invalid.json", sc)
				for _, apply := range []bool{false, true} {
					request := op
					if apply {
						request.Apply, request.ID = true, "invalid-replay"
					}
					if err := Transaction(ctx, io.Discard, file, pFile, request); err == nil || !strings.Contains(err.Error(), "indexed recovery requires") {
						t.Errorf("queue=%q retry=%d apply=%t: %v", tc.queue, tc.retry, apply, err)
					}
					if apply {
						if found, err := txmanager.RecordedOperation(sc.JournalRoot, sc.Domain, request, p.Authorization, io.Discard); found || err != nil {
							t.Fatal("configuration failure claimed operation ID", found, err)
						}
					}
				}
			}
			sc, schedule := restarted, idx
			schedule.Queue, sc.Indexed = queue, &schedule
			if err := Transaction(ctx, io.Discard, write("preview.json", sc), pFile, op); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(queue); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("preview touched queue", err)
			}
		})
		restartFile := write("restart.json", restarted)
		if err = Transaction(ctx, io.Discard, restartFile, pFile, txmanager.Operation{Action: "rebroadcast", Apply: true, ID: "replay", Nonce: archived.Nonce(), ExpectedHash: archived.Hash()}); err != nil {
			t.Fatal(err)
		}
		if restartedPool.PooledTransaction(archived.Hash()) == nil {
			t.Fatal("restart did not rebroadcast the exact frozen batch")
		}
		if restartNode != node {
			// Make the reserved retry due without waiting for wall-clock backoff.
			q, err := scheduler.OpenQueue(idx.Queue, cfg.Domain)
			if err != nil {
				t.Fatal(err)
			}
			err = q.RetryBatch(archived.Nonce(), time.Now())
			if err = errors.Join(err, q.Close()); err != nil {
				t.Fatal(err)
			}
		}
		if len(raws) == 1 {
			idx.Queue = t.TempDir()
			recoveredQueues = append(recoveredQueues, idx.Queue)
			restartFile = write("restart-bump.json", restarted)
		}
		if restartNode != node || len(raws) == 1 {
			bump := p
			bump.GasLimit += 1_000_000
			bump.FeeCapWei = new(big.Int).Lsh(p.FeeCapWei, 1)
			bump.TipCapWei = new(big.Int).Lsh(p.TipCapWei, 1)
			if err := Transaction(ctx, io.Discard, restartFile, write("bump.json", bump), txmanager.Operation{Action: "replace", Apply: true, ID: "bump", Nonce: archived.Nonce(), ExpectedHash: archived.Hash()}); err != nil {
				t.Fatal(err)
			}
			_, pending, _, err := restartedPool.PendingAccount(sender)
			if err != nil || len(pending) != 1 || pending[0].Nonce() != archived.Nonce() || pending[0].Gas() != bump.GasLimit || pending[0].GasFeeCap().Cmp(bump.FeeCapWei) > 0 || pending[0].GasFeeCap().Cmp(archived.GasFeeCap()) <= 0 || pending[0].GasTipCap().Cmp(archived.GasTipCap()) <= 0 {
				t.Fatal("expected the authorized same-nonce fee replacement", err)
			}
			replaced, err := w.decodeCall(w.cfg.Source, scheduler.Prepared{To: cfg.Dispatcher, Data: pending[0].Data()})
			if err != nil || len(replaced) != len(raws) {
				t.Fatal("replacement did not preserve the complete batch", err)
			}
			for i, raw := range raws {
				_, commit, err := bridge.DecodeAppended(cfg.Source, nonces[i], raw)
				if err != nil || replaced[i].ID != commit.MessageID {
					t.Fatal("changed frozen message", i, err)
				}
			}
		}
		// The journal can also outlive the queue, as when enabling indexed scheduling
		// after a prepared submission. Disallow new submissions during rediscovery.
		if len(raws) > 1 && envelope.MessageType == bridge.GenericCallKind && !mixed {
			idx.Queue, idx.ScanLimit = t.TempDir(), cfg.Indexed.ScanLimit
			recoveredQueues = append(recoveredQueues, idx.Queue)
			capped := p
			capped.MaxCalldataBytes = 1
			if err = executionLoop(ctx, io.Discard, io.Discard, write("rediscover.json", restarted), write("cap.json", capped), time.Second, time.Minute, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	actual := pool.PooledTransaction(archived.Hash())
	if actual == nil {
		t.Fatal("ordinary RPC did not admit the signed historical transaction")
	}
	// Start Indexed observation with no queue before inclusion. The balance
	// RPC stays unavailable across both scans and the intervening restart.
	outage := cfg
	missedQueue := t.TempDir()
	scanOutage := func(t *testing.T, included, failOrigin bool) {
		t.Helper()
		// Exclude the fixture's later manual duplicate from the account
		// nonce so reconciliation succeeds independently of the balance RPC.
		fault := httptest.NewServer(stdhttp.HandlerFunc(func(out stdhttp.ResponseWriter, req *stdhttp.Request) {
			body, err := io.ReadAll(req.Body)
			var call struct {
				Method string
				ID     json.RawMessage
			}
			if err != nil || json.Unmarshal(body, &call) != nil {
				t.Error("invalid RPC request")
				return
			}
			switch {
			case failOrigin && call.Method == "metis_getAppliedOrigin":
				stdhttp.Error(out, "origin unavailable", stdhttp.StatusServiceUnavailable)
			case included && call.Method == "eth_getTransactionCount":
				out.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"result":%q}`, call.ID, hexutil.EncodeUint64(archived.Nonce()+1))
			case call.Method == "eth_getBalance":
				stdhttp.Error(out, "balance unavailable", stdhttp.StatusServiceUnavailable)
			default:
				if call.Method == "eth_sendRawTransaction" || call.Method == "eth_maxPriorityFeePerGas" {
					t.Error("attempted submission during balance outage", call.Method)
				}
				req.Body = io.NopCloser(bytes.NewReader(body))
				server.ServeHTTP(out, req)
			}
		}))
		defer fault.Close()
		outage.RPC = fault.URL
		err := executionLoop(ctx, io.Discard, io.Discard, write("outage.json", outage), pFile, time.Second, time.Minute, true)
		if err == nil || !strings.Contains(err.Error(), "balance unavailable") {
			t.Fatal("missing balance error", err)
		}
		if failOrigin && !strings.Contains(err.Error(), "origin unavailable") {
			t.Fatal("expected origin failure", err)
		}
		checkSpendingBlock(t, outage, "unavailable")
	}
	if cfg.Indexed != nil {
		first, url := freshPool(t, false, nil)
		outage.Indexed, outage.JournalRoot, outage.RPC = nil, t.TempDir(), url
		initAccount(outage)
		if err := executionLoop(ctx, io.Discard, io.Discard, write("outage-prepared.json", outage), write("outage-task.json", preparedPermit), time.Second, time.Minute, true); err != nil {
			t.Fatal(err)
		}
		if first.PooledTransaction(archived.Hash()) == nil {
			t.Fatal("missing Prepared transaction before balance outage")
		}
		idx := *cfg.Indexed
		idx.Queue, idx.ScanLimit = t.TempDir(), 1
		outage.Indexed = &idx
		queue := idx.Queue
		idx.Queue = missedQueue
		scanOutage(t, false, true)
		idx.Queue = queue
		scanOutage(t, false, false)
	}
	if err = node.ReplayDirectory(ctx, history, height, nil); err != nil {
		t.Fatal(err)
	}
	verifyWithdrawn(workerReceipt.DAFee)
	// The mixed archive's first message succeeded in the public transaction.
	// A competing public delivery leaves the worker no outcome for that ID.
	workerAttribution := func(i int) bridge.MessageStatus {
		if workerIndex == 1 && i == 0 {
			return bridge.StatusNone
		}
		return bridge.StatusSucceeded
	}

	if cfg.Indexed != nil {
		outage.Indexed.ScanLimit = cfg.Indexed.ScanLimit
		scanOutage(t, true, false)
		checkReceipts := func(t *testing.T, dir string) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			q, err := scheduler.OpenQueue(dir, cfg.Domain)
			check(err)
			defer func() { _ = q.Close() }()
			if next, err := q.SettlementCursor(); err != nil || next != archived.Nonce()+1 {
				t.Fatal("incomplete account receipt import", next, err)
			}
			executionFee := new(big.Int).Sub(workerReceipt.TotalNetworkFee, workerReceipt.DAFee)
			for i, raw := range raws {
				_, id, err := bridge.DecodeAppended(cfg.Source, nonces[i], raw)
				check(err)
				attributed := workerAttribution(i)
				settled, err := q.Settled(archived.Hash(), id.MessageID)
				if err != nil || settled.Block != workerReceipt.Receipt.BlockHash || settled.ExecutionFeeWei != executionFee.String() || settled.DAFeeWei != workerReceipt.DAFee.String() || settled.Attributed != attributed {
					t.Fatal("missing indexed receipt", nonces[i], settled, err)
				}
			}
		}
		checkQueue := func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			journal, err := txmanager.ReadOnly(outage.JournalRoot, outage.Domain)
			check(err)
			defer func() { _ = journal.Close() }()
			_, err = journal.Task(txmanager.ReceiptKey(archived.Nonce()))
			check(err)
			checkReceipts(t, outage.Indexed.Queue)
		}
		t.Run("balance outage still settles receipts", checkQueue)
		t.Run("reuse nonce after removing additional source", func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			observer := w
			observer.cfg = outage
			idx := *outage.Indexed
			idx.Queue = t.TempDir()
			observer.cfg.Indexed = &idx
			observer.cfg.Source.OutboxInstanceId[0] ^= 1
			active, err := observer.cfg.Source.Hash()
			check(err)
			disabled := envelope.SourceDomain
			now := time.Now()
			later := now.Add(time.Hour)
			next := archived.Nonce() + 1
			q, err := scheduler.OpenQueue(idx.Queue, outage.Domain)
			check(err)
			check(q.Discover(disabled, envelope.SourceNonce+1, envelope.SourceNonce+1, now))
			rows, err := q.Ready(disabled, now, envelope.SourceNonce+1)
			check(err)
			old := rows[envelope.SourceNonce]
			old.ProposedMessage = commitments.MessageID
			old.ProposedMessage[0] ^= 1
			check(q.Reserve([]scheduler.Reservation{{Domain: disabled, Due: old}}, now, next))
			check(q.RetryBatch(next, later))
			check(q.Close())

			// Restart without the old source. The observation-only coordinator
			// stops just after the new reservation, before signing.

			journal, err := txmanager.ReadOnly(outage.JournalRoot, outage.Domain)
			check(err)
			defer func() { _ = journal.Close() }()
			q, err = scheduler.OpenQueue(idx.Queue, outage.Domain)
			check(err)
			defer func() { _ = q.Close() }()
			check(q.Discover(active, 1, 1, now))
			rows, err = q.Ready(active, now, 1)
			check(err)
			round := scanRound{worker: &observer, manager: journal, queue: q, nonce: next, now: now}
			marks := []scheduler.Reservation{{Domain: active, Due: rows[0]}}
			intent := txmanager.Intent{Purpose: purpose, Messages: []common.Hash{{1}}}
			tx := types.NewTx(&types.DynamicFeeTx{Nonce: next})
			if _, err := round.submitReserved(ctx, marks, intent, tx); !errors.Is(err, errQueueProposal) {
				t.Fatal("ignored changed proposal from disabled source", err)
			}
			held, err := q.ReservedBatch(next)
			if err != nil || len(held) != 1 || held[0].Due.ProposedMessage != old.ProposedMessage {
				t.Fatal("released mismatched proposal", held, err)
			}
			held[0].Due.ProposedMessage = commitments.MessageID
			check(q.Reserve(held, later, next))
			if _, err := round.submitReserved(ctx, marks, intent, tx); err == nil || !strings.Contains(err.Error(), "observation-only") {
				t.Fatal("failed to reach coordinator", err)
			}
			held, err = q.ReservedBatch(next)
			if err != nil || len(held) != 1 || held[0].Domain != active || held[0].Due.ProposedMessage != intent.Messages[0] {
				t.Fatal("nonce not transferred", held, err)
			}
			rows, err = q.Ready(disabled, later, envelope.SourceNonce+1)
			check(err)
			retry := rows[len(rows)-1]
			if retry.Nonce != old.Nonce || retry.TransactionNonce != nil || retry.ProposedMessage != (common.Hash{}) || retry.At != uint64(later.UnixMilli()) || retry.Failures != 1 {
				t.Fatal("lost disabled source retry", retry)
			}
		})
		t.Run("rebuild settled outcomes after changing approved source", func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			observer := w
			observer.cfg, observer.permit = outage, ""
			idx := *outage.Indexed
			observer.cfg.Indexed = &idx

			idx.ScanLimit = 1
			journal, err := txmanager.ReadOnly(outage.JournalRoot, outage.Domain)
			check(err)
			defer func() { _ = journal.Close() }()
			observer.manager = journal
			_, pinned, err := observer.head(ctx)
			check(err)
			record, err := journal.Record(archived.Nonce())
			check(err)
			_, _, err = observer.decodeIndexedCall(&archived, record.Intent.Messages)
			check(err)
			rebuild := func() {
				t.Helper()
				idx.Queue = t.TempDir()
				check(observer.scan(ctx, journal, pinned, archived.Nonce()+1, nil, nil, time.Now()))
				checkReceipts(t, idx.Queue)
			}
			rebuild()
			// A new queue must import the same signed batch without granting
			// the removed stream permission to replay its old transaction.
			observer.cfg.Source.OutboxInstanceId[0] ^= 1
			observer.permit = pFile
			if _, _, err := observer.decodeIndexedCall(&archived, record.Intent.Messages); !errors.Is(err, txmanager.ErrBusy) {
				t.Fatal("disabled source still eligible for delivery", err)
			}
			if _, err := observer.receipt(ctx, journal, archived.Nonce()); err != nil {
				t.Error("could not reconstruct outcomes for the disabled source", err)
			}
			rebuild()
		})
		t.Run("first origin failure before inclusion", func(t *testing.T) {
			outage.Indexed.Queue, outage.Indexed.ScanLimit = missedQueue, 1
			scanOutage(t, true, false)
			checkQueue(t)
		})
	}
	m, err := txmanager.Open(cfg.JournalRoot, cfg.Domain, metisFeeChain{client}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	w.cfg = cfg
	_, view, err := w.head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cursor, reconcileErr := m.Reconcile(ctx, view)
	if !errors.Is(reconcileErr, txmanager.ErrUnknownNonce) || cursor != archived.Nonce()+1 {
		t.Fatalf("manually submitted duplicate must freeze new signing at the journal cursor: %d, %v", cursor, reconcileErr)
	}
	if cfg.Indexed != nil {
		future := time.Now().Add(10 * time.Second)
		if err = w.scan(ctx, m, view, cursor, reconcileErr, nil, future); !errors.Is(err, txmanager.ErrUnknownNonce) {
			t.Fatal("expected frozen account, while still reconciling actual network fees", err)
		}
		d, err := cfg.Source.Hash()
		if err != nil {
			t.Fatal(err)
		}
		if len(raws) > 1 || envelope.MessageType == bridge.AssetTransferKind {
			modes := []string{"frozen", "expired", "blocked reservation", "wrong proposal", "pruned state"}
			if len(raws) == 1 {
				modes = append(modes, "displaced reservation")
			}
			for _, mode := range modes {
				t.Run(mode+" observation past unbound rows", func(t *testing.T) {
					check := func(e error) {
						t.Helper()
						if e != nil {
							t.Fatal(e)
						}
					}
					observer := w
					idx := *cfg.Indexed
					idx.Queue, idx.ScanLimit = t.TempDir(), 1
					observer.cfg.Indexed = &idx
					frozen := txmanager.ErrUnknownNonce
					if mode == "expired" {
						frozen = nil
						permit := p
						permit.Expires = time.Now().Add(-time.Hour)
						observer.permit = write("expired-observer.json", permit)
					}
					if mode == "pruned state" {
						observer.manager = m
						check(observer.settle(ctx, archived.Nonce(), io.Discard))
						pruned := httptest.NewServer(stdhttp.HandlerFunc(func(out stdhttp.ResponseWriter, req *stdhttp.Request) {
							body, e := io.ReadAll(req.Body)
							if e != nil {
								t.Error(e)
								return
							}
							if bytes.Contains(body, []byte(hexutil.Encode(messageStatusSelector[:]))) {
								t.Error("requested pruned Dispatcher state")
								stdhttp.Error(out, "historical state unavailable", stdhttp.StatusGone)
								return
							}
							req.Body = io.NopCloser(bytes.NewReader(body))
							server.ServeHTTP(out, req)
						}))
						defer pruned.Close()
						var err error
						observer.client, err = ethclient.DialContext(ctx, pruned.URL)
						check(err)
						defer observer.client.Close()
					}
					q, e := scheduler.OpenQueue(idx.Queue, cfg.Domain)
					check(e)
					count := max(envelope.SourceNonce+1, 2)
					check(q.Discover(d, count, count, future))
					rows, e := q.Ready(d, future, count)
					check(e)
					if mode != "displaced reservation" {
						check(q.Reserve([]scheduler.Reservation{{Domain: d, Due: rows[envelope.SourceNonce]}}, future.Add(time.Second), archived.Nonce()))
					}
					gap := archived.Nonce() + 1
					passes := count + 1
					if mode == "blocked reservation" || mode == "wrong proposal" || mode == "displaced reservation" {
						passes = 1
						idx.ScanLimit = 2
						if mode == "displaced reservation" {
							// Prepared consumed the proposed nonce with a different
							// message before Indexed could create a signing request.
							gap, idx.ScanLimit = archived.Nonce(), count+1
						}
						held := rows[(envelope.SourceNonce+1)%count]
						x, e := indexer.Open(idx.Directory)
						check(e)
						raw, e := x.Envelope(d, held.Nonce)
						check(e)
						check(x.Close())
						_, commit, e := bridge.DecodeAppended(cfg.Source, held.Nonce, raw)
						check(e)
						held.ProposedMessage = commit.MessageID
						if mode == "wrong proposal" {
							held.ProposedMessage[0] ^= 1
						}
						check(q.Reserve([]scheduler.Reservation{{Domain: d, Due: held}}, future, gap))
					}
					check(q.Close())
					for i := range passes {
						observer.recovery = ""
						e = observer.scan(ctx, m, view, archived.Nonce()+1, frozen, nil, future.Add(time.Duration(i+2)*time.Second))
						if mode == "expired" {
							if e == nil || !strings.Contains(e.Error(), "expired or invalid") {
								t.Fatal("missing permission warning", e)
							}
						} else if mode == "wrong proposal" {
							if !errors.Is(e, errQueueProposal) {
								t.Fatal("ignored mismatched proposal", e)
							}
						} else if !errors.Is(e, txmanager.ErrUnknownNonce) {
							t.Fatal(e)
						}
					}
					q, e = scheduler.OpenQueue(idx.Queue, cfg.Domain)
					check(e)
					defer func() { _ = q.Close() }()
					if mode == "blocked reservation" || mode == "displaced reservation" {
						held, e := q.ReservedBatch(gap)
						if e != nil || len(held) != 1 || held[0].Due.ProposedMessage == (common.Hash{}) {
							t.Fatal("released frozen reservation", e)
						}
					}
					settled, e := q.Settled(archived.Hash(), commitments.MessageID)
					if mode == "wrong proposal" {
						if !errors.Is(e, pebble.ErrNotFound) {
							t.Fatal("continued past corrupt proposal", e)
						}
						return
					}
					if e != nil || settled.Block != view.Block.Hash() || settled.Status != bridge.StatusSucceeded || settled.Attributed != workerAttribution(0) {
						t.Fatal("unbound row starved included receipt", settled, e)
					}
				})
			}
		}
		if !mixed && len(batch.Ranges) == 2 {
			t.Run("capped new batch preserves later receipt", func(t *testing.T) {
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				// Reopen the reconciled journal without the manual duplicate.
				journal, err := txmanager.ReadOnly(outage.JournalRoot, outage.Domain)
				check(err)
				defer func() { _ = journal.Close() }()
				observer := w
				observer.manager = journal
				_, lastID, err := bridge.DecodeAppended(cfg.Source, nonces[2], raws[2])
				check(err)
				idx, permit := *cfg.Indexed, p
				idx.Queue, idx.ScanLimit = t.TempDir(), 2
				observer.cfg.Indexed = &idx
				permit.FeeCapWei, permit.TipCapWei = big.NewInt(1), big.NewInt(1)
				observer.permit = write("batch-cap.json", permit)
				q, err := scheduler.OpenQueue(idx.Queue, cfg.Domain)
				check(err)
				check(q.Discover(d, 4, 4, future))
				rows, err := q.Ready(d, future, 4)
				check(err)
				later := future.Add(time.Hour)
				check(q.Update(d, rows[0], &later, nil, nil))
				prior := archived.Nonce()
				check(q.Update(d, rows[nonces[2]], &future, &prior, nil))
				check(q.Close())
				// Model the first two messages as still executable. The third
				// retains its real inclusion and durable account report.
				ready := httptest.NewServer(stdhttp.HandlerFunc(func(out stdhttp.ResponseWriter, req *stdhttp.Request) {
					body, err := io.ReadAll(req.Body)
					if err != nil {
						t.Error(err)
						return
					}
					if bytes.Contains(body, []byte(hexutil.Encode(messageStatusSelector[:]))) {
						var call struct{ ID json.RawMessage }
						if err := json.Unmarshal(body, &call); err != nil {
							t.Error(err)
							return
						}
						out.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"result":%q}`, call.ID, hexutil.Encode(make([]byte, 64)))
						return
					}
					req.Body = io.NopCloser(bytes.NewReader(body))
					server.ServeHTTP(out, req)
				}))
				defer ready.Close()
				observer.client, err = ethclient.DialContext(ctx, ready.URL)
				check(err)
				defer observer.client.Close()
				if err = observer.scan(ctx, journal, view, prior+1, nil, nil, future); !errors.Is(err, txmanager.ErrFeeCap) {
					t.Fatal("missing batch fee alert", err)
				}
				check(observer.scan(ctx, journal, view, prior+1, nil, nil, future.Add(time.Second)))
				q, err = scheduler.OpenQueue(idx.Queue, cfg.Domain)
				check(err)
				defer func() { _ = q.Close() }()
				settled, err := q.Settled(archived.Hash(), lastID.MessageID)
				if err != nil || settled.Block != view.Block.Hash() || settled.Attributed != workerAttribution(2) {
					t.Fatal("capped batch starved receipt", settled, err)
				}
				rows, err = q.Ready(d, future.Add(time.Duration(idx.RetrySeconds)*time.Second), 4)
				check(err)
				if len(rows) != 2 || rows[0].Nonce != 1 || rows[1].Nonce != 2 || rows[0].At != rows[1].At || rows[0].TransactionNonce != nil || rows[1].TransactionNonce != nil {
					t.Fatal("wrong batch retry", rows)
				}
			})
			checkActive := func(t *testing.T, single bool) {
				check := func(e error) {
					t.Helper()
					if e != nil {
						t.Fatal(e)
					}
				}
				observer := w
				idx := *cfg.Indexed
				idx.Queue, idx.ScanLimit = t.TempDir(), 1
				observer.cfg.Indexed = &idx
				observer.manager = m
				observer.recovery = txmanager.Replay
				check(observer.settle(ctx, archived.Nonce(), io.Discard))
				record, e := m.Record(archived.Nonce())
				check(e)
				frozen := record.Intent.Messages[:2]
				request := bridge.ExecutionBatch{Ranges: batch.Ranges[:1]}
				if single {
					frozen = record.Intent.Messages[2:]
					part := batch.Ranges[1]

					request = bridge.ExecutionBatch{Ranges: []bridge.MessageRange{part}}
				}
				data, e := request.Calldata()
				check(e)
				next := archived.Nonce() + 1
				tx := types.NewTx(&types.DynamicFeeTx{Nonce: next, ChainID: cfg.Domain.ChainID, To: &cfg.Dispatcher, Data: data})
				wire, e := tx.MarshalBinary()
				check(e)
				pending := txmanager.Record{Intent: txmanager.Intent{Messages: frozen}, Versions: []txmanager.Version{{Unsigned: wire}}}
				_, lastID, e := bridge.DecodeAppended(cfg.Source, nonces[2], raws[2])
				check(e)
				x, e := indexer.Open(idx.Directory)
				check(e)
				defer func() { _ = x.Close() }()
				q, e := scheduler.OpenQueue(idx.Queue, cfg.Domain)
				check(e)
				check(q.Discover(d, nonces[2]+1, nonces[2]+1, future))
				rows, e := q.Ready(d, future, 8)
				check(e)
				later := future.Add(time.Hour)
				prior := archived.Nonce()
				want := []common.Hash{commitments.MessageID}
				if single {
					// During a single-message retry delay, page past unbound
					// position 0 to settle the earlier receipt at position 1.
					check(q.Reserve([]scheduler.Reservation{{Domain: d, Due: rows[nonces[2]]}}, later, next))
					check(q.Update(d, rows[envelope.SourceNonce], &future, &prior, nil))
				} else {
					// The first binding is not due when recovery takes ownership.
					check(q.Update(d, rows[envelope.SourceNonce], &later, &prior, nil))
					check(q.Update(d, rows[nonces[2]], &future, &prior, nil))
					want = append(want, lastID.MessageID)
				}
				schedule := func() error {
					round := scanRound{worker: &observer, index: x, queue: q, manager: m, view: view, nonce: next, pending: pending, now: future, receipts: make(map[uint64]receiptReport), permission: scheduler.Permission{MaxMessages: 1}}
					check(round.resolveOrigin(ctx))
					jobs, e := round.due()
					check(e)
					return round.schedule(ctx, jobs)
				}
				if single {
					// A future row for the pending nonce is outside this scan page.
					held, e := q.ReservedBatch(next)
					check(e)
					held[0].Due.ProposedMessage = commitments.MessageID
					check(q.Reserve(held, later, next))
					if err := schedule(); !errors.Is(err, errQueueProposal) {
						t.Fatal("ignored conflicting pending proposal", err)
					}
					if cursor, e := q.SettlementCursor(); e != nil || cursor != 0 {
						t.Error("import cursor advanced despite conflict", cursor, e)
					}
					if _, e := q.Settled(archived.Hash(), lastID.MessageID); !errors.Is(e, pebble.ErrNotFound) {
						t.Error("imported receipt despite conflict", e)
					}
					held[0].Due.ProposedMessage = lastID.MessageID
					check(q.Reserve(held, later, next))
				}
				for range 5 {
					check(schedule())
				}
				if cursor, e := q.SettlementCursor(); e != nil || cursor != next {
					t.Fatal("did not import after validating pending proposal", cursor, e)
				}
				check(q.Close())
				q, e = scheduler.OpenQueue(idx.Queue, cfg.Domain)
				check(e)
				defer func() { _ = q.Close() }()
				held, e := q.ReservedBatch(next)
				check(e)
				if len(held) != len(frozen) || single && held[0].Due.At != uint64(later.UnixMilli()) {
					t.Fatal("lost pending reservation or retry deadline", held)
				}
				for _, id := range want {
					settled, e := q.Settled(archived.Hash(), id)
					if e != nil || settled.Block != view.Block.Hash() || settled.Message != id {
						t.Error("lost old settlement", id, e)
					}
				}
			}
			t.Run("active batch preserves earlier receipts", func(t *testing.T) { checkActive(t, false) })
			t.Run("active single preserves earlier receipts", func(t *testing.T) { checkActive(t, true) })
		}
		t.Run("nonce conflict during queue backoff", func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			observer := w
			idx := *cfg.Indexed
			idx.ScanLimit = 1
			observer.cfg.Indexed = &idx
			// Keep the archived settlement and stage another signed request at
			// the next nonce. Simulate approval and pool loss after broadcasting.
			next := archived.Nonce() + 1
			chain := &unattributedChain{metisFeeChain{client}, next, next}
			var quote *txmanager.DAQuote
			authorize := func(context.Context, txmanager.View, txmanager.Intent, *types.Transaction) (*txmanager.SpendingApproval, error) {
				return &txmanager.SpendingApproval{
					Expires: p.Expires, Balance: p.CumulativeBudgetWei, Daily: cfg.DailyBudgetWei,
					Cumulative: p.CumulativeBudgetWei, MinimumBalance: cfg.MinBalanceWei, DA: quote,
				}, nil
			}
			m, err := txmanager.Open(outage.JournalRoot, cfg.Domain, chain, observer.workingKey())
			check(err)
			defer func() { _ = m.Close() }()
			r, err := m.Record(archived.Nonce())
			check(err)
			quote = r.Versions[0].Reservation.DA
			// Use a distinct gas limit so the fixture's included duplicate cannot match.
			tx := types.NewTx(&types.DynamicFeeTx{ChainID: cfg.Domain.ChainID, Nonce: next, To: archived.To(), Data: archived.Data(), Gas: archived.Gas() + 1, GasTipCap: archived.GasTipCap(), GasFeeCap: archived.GasFeeCap()})
			now := time.Now()
			later := now.Add(time.Hour)
			checkBlocked := func(blocked error, due time.Time) {
				t.Helper()
				idx.Queue = t.TempDir()
				q, err := scheduler.OpenQueue(idx.Queue, cfg.Domain)
				check(err)
				d, count := envelope.SourceDomain, envelope.SourceNonce+1
				check(q.Discover(d, count, count, now))
				rows, err := q.Ready(d, now, count)
				check(err)
				held := []scheduler.Reservation{{Domain: d, Due: rows[envelope.SourceNonce]}}
				for _, conflict := range []bool{true, false} {
					proposal := commitments.MessageID
					if conflict {
						proposal[0] ^= 1
					}
					held[0].Due.ProposedMessage = proposal
					check(q.Reserve(held, due, next))
					check(q.Close())
					n, err := m.Reconcile(ctx, view)
					if !errors.Is(err, blocked) || n != next {
						t.Fatal("wrong reconciliation result", n, err)
					}
					// Restart the scan at the first due row after correcting the proposal.
					observer.observeAfter = nil
					err = observer.scan(ctx, m, view, n, err, nil, now)
					if !errors.Is(err, blocked) || errors.Is(err, errQueueProposal) != conflict {
						t.Errorf("conflict=%t, scan returned %v", conflict, err)
					}
					q, err = scheduler.OpenQueue(idx.Queue, cfg.Domain)
					check(err)
					cursor, err := q.SettlementCursor()
					check(err)
					_, err = q.Settled(archived.Hash(), commitments.MessageID)
					if conflict {
						if cursor != 0 || !errors.Is(err, pebble.ErrNotFound) {
							t.Fatal("imported despite conflict", cursor, err)
						}
					} else if cursor != next || err != nil {
						t.Fatal("missing historical settlement", cursor, err)
					}
					held, err = q.ReservedBatch(next)
					check(err)
					if len(held) != 1 || held[0].Due.At != uint64(due.UnixMilli()) || held[0].Due.ProposedMessage != proposal {
						t.Fatal("observation changed the pending reservation", held)
					}
				}
				check(q.Close())
			}
			// Crash after Reserve, before the journal owns the nonce.
			chain.pending++
			checkBlocked(txmanager.ErrUnattributedPending, now.Add(-time.Second))
			chain.pending = next
			_, err = (txmanager.Submission{Manager: m, Authorize: authorize}).Submit(ctx, view, r.Intent, tx, false)
			check(err)
			chain.pending++
			checkBlocked(txmanager.ErrUnattributedPending, later)
			chain.canonical++
			checkBlocked(txmanager.ErrUnknownNonce, later)
		})
		for _, recoveredQueue := range recoveredQueues {
			recovered := w
			idx := *cfg.Indexed
			idx.Queue = recoveredQueue
			recovered.cfg.Indexed = &idx
			if err = recovered.scan(ctx, m, view, cursor, reconcileErr, nil, future); !errors.Is(err, txmanager.ErrUnknownNonce) {
				t.Fatal("reconcile rediscovered signed intent", err)
			}
			q, err := scheduler.OpenQueue(recoveredQueue, cfg.Domain)
			if err != nil {
				t.Fatal(err)
			}
			settled, err := q.Settled(archived.Hash(), commitments.MessageID)
			_ = q.Close()
			if err != nil || settled.Status != bridge.StatusSucceeded || settled.Attributed != workerAttribution(0) {
				t.Fatal("missing receipt for rediscovered signed message", settled, err)
			}
			executionFee := new(big.Int).Sub(workerReceipt.TotalNetworkFee, workerReceipt.DAFee)
			if settled.Block != workerReceipt.Receipt.BlockHash || settled.ExecutionFeeWei != executionFee.String() || settled.DAFeeWei != workerReceipt.DAFee.String() {
				t.Fatal("recovered message fees differ from the signed archive", settled)
			}
		}

		q, err := scheduler.OpenQueue(cfg.Indexed.Queue, cfg.Domain)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := q.Ready(d, future.Add(time.Hour), 8)
		_ = q.Close()
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case mixed:
			pending := map[uint64]bool{2: true, 4: true}
			if len(rows) != len(pending) {
				t.Fatal("expected waiting Generic and pending asset", rows)
			}
			for _, row := range rows {
				if !pending[row.Nonce] || row.TransactionNonce != nil {
					t.Fatal("unexpected mixed reservation", row)
				}
				delete(pending, row.Nonce)
			}
		case envelope.MessageType == bridge.AssetTransferKind:
			if len(rows) != 1 || rows[0].Nonce != uint64(len(raws)) || rows[0].TransactionNonce != nil {
				t.Fatal("second asset should remain unreserved", rows)
			}
		case envelope.SourceNonce == 1:
			if len(rows) != 1 || rows[0].Nonce != 0 || rows[0].TransactionNonce != nil {
				t.Fatal("waiting prefix should remain unreserved", rows)
			}
		default:
			if len(rows) != 0 {
				t.Fatal("unexpected pending message", rows)
			}
		}
	}
	var buf bytes.Buffer
	if err = w.report(ctx, m, archived.Nonce(), &buf); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Record         txmanager.Record
		Statuses       map[common.Hash]bridge.MessageStatus
		Attributed     map[common.Hash]bridge.MessageStatus
		NetworkReceipt *metisrpc.FeeReceipt
	}
	if err = json.Unmarshal(buf.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if mixed {
		terminal := p
		terminal.Indexed = false
		terminal.Tasks = []scheduler.Task{{Call: scheduler.Prepared{To: cfg.Dispatcher, Data: archived.Data()}}}
		w.permit = write("terminal.json", terminal)
		nonce, err := client.NonceAtHash(ctx, sender, view.Block.Hash())
		if err != nil {
			t.Fatal(err)
		}
		replay := types.NewTx(&types.DynamicFeeTx{ChainID: archived.ChainId(), Nonce: nonce, Gas: archived.Gas(), GasFeeCap: archived.GasFeeCap(), GasTipCap: archived.GasTipCap(), To: archived.To(), Data: archived.Data()})
		if quote, err := w.spendingQuote(ctx, view, result.Record.Intent, replay); quote != nil || !errors.Is(err, errWaiting) {
			t.Fatal("worker should withhold spending on a fully terminal batch", quote, err)
		}
	}
	inc := result.Record.Included
	reserved := result.Record.Versions[0].Reservation
	if reserved == nil || reserved.DA == nil || reserved.DAExposure != txmanager.UnboundedDA || inc.ActualDAWei == nil || inc.ActualDAWei.Cmp(workerReceipt.DAFee) != 0 || inc.DAOverReserveWei == nil {
		t.Fatal("durable signed-version DA reconciliation missing", reserved, inc)
	}
	// The replay server uses this delivery's actual OpenTime. Its predicted
	// execution context can therefore be compared with the signed input.
	if reserved.DA.Parent != open.Parent.BlockID || reserved.DA.ProtocolVersion != open.ProtocolVersion ||
		reserved.DA.ExecutionTime != open.ExecutionTime || result.Record.Intent.ProtocolVersion != open.ProtocolVersion {
		t.Fatal("delivery reservation differs from the signed execution context", reserved.DA)
	}
	wantOver := new(big.Int).Sub(workerReceipt.DAFee, reserved.DA.ReserveWei)
	if wantOver.Sign() < 0 {
		wantOver.SetUint64(0)
	}
	if inc.DAOverReserveWei.Cmp(wantOver) != 0 {
		t.Fatal("actual DA overrun mismatch", inc, wantOver)
	}
	t.Logf("execution cap %s, DA units %d price %d estimate %s reserve %s actual %s excess %s", reserved.MaxExecutionFeeWei, reserved.DA.Units, reserved.DA.PriceWei, reserved.DA.EstimateWei, reserved.DA.ReserveWei, inc.ActualDAWei, inc.DAOverReserveWei)

	if result.Record.Included.Hash != archived.Hash() || result.Record.Included.Block != workerReceipt.Receipt.BlockHash || result.NetworkReceipt.DAFee.ToInt().Cmp(workerReceipt.DAFee) != 0 || result.NetworkReceipt.TotalNetworkFee.ToInt().Cmp(workerReceipt.TotalNetworkFee) != 0 {
		t.Fatal("canonical inclusion or fee mismatch")
	}
	id := result.Record.Intent.Messages[0]
	for i, canonical := range raws {
		env, commit, err := bridge.DecodeAppended(cfg.Source, nonces[i], canonical)
		if err != nil {
			t.Fatal(err)
		}
		if mixed && ((i == 0 && env.MessageType != bridge.AssetTransferKind) || (i > 0 && env.MessageType != bridge.GenericCallKind)) {
			t.Fatal("wrong action type in mixed transaction", i)
		}
		if result.Record.Intent.Messages[i] != commit.MessageID || result.Statuses[commit.MessageID] != bridge.StatusSucceeded || result.Attributed[commit.MessageID] != workerAttribution(i) {
			t.Fatal("incorrect settlement or transaction attribution", commit.MessageID)
		}
	}
	if commitments.MessageID != id || len(receipts[workerIndex+1].Receipt.Logs) != 0 {
		t.Fatal("wrong message or duplicate execution")
	}

	if principal != nil {
		after := balance(view.Block.Hash())
		if new(big.Int).Sub(after, prior).Cmp(principal) != 0 {
			t.Fatal("recipient did not receive the amount exactly once", prior, after, principal)
		}
		t.Logf("recipient=%s initial=%s final=%s principal=%s", recipient, prior, after, principal)
	}
	t.Logf("H%d/E%d tx=%s message=%s status=%d execution-fee=%s DA-fee=%s", height, view.Block.Number.Uint64(), archived.Hash(), id, result.Statuses[id], result.Record.Included.ExecutionFee, workerReceipt.DAFee)
}

func archiveWriter(t *testing.T) func(string, any) string {
	return func(file string, v any) string {
		t.Helper()
		f := filepath.Join(t.TempDir(), file)
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(f, data, 0600); err != nil {
			t.Fatal(err)
		}
		return f
	}
}
