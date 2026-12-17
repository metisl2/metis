package rpc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txmanager"
	"github.com/metisl2/metis/txpool"
)

// A live Beacon node can briefly return a finality update without quorum.
// Wait for usable evidence before checking the exact applied origin.
func deliverySnapshot(ctx context.Context, x *indexer.Index, img *genesis.Image, reference l1source.Reference, number uint64) (indexer.EthereumSnapshot, error) {
	snapshot, err := x.EthereumAt(number)
	if !errors.Is(err, pebble.ErrNotFound) {
		return snapshot, err
	}
	deadline := time.Now().Add(time.Minute)
	for {
		_, err = x.SyncEthereum(ctx, img, reference)
		if err == nil {
			return x.EthereumAt(number)
		}
		if !errors.Is(err, l1source.ErrReferencePending) || time.Now().After(deadline) {
			return snapshot, err
		}
		select {
		case <-ctx.Done():
			return snapshot, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func executorDelivery(t *testing.T, work, url string, n *metisnode.Node, img *genesis.Image, pool *txpool.Pool, reference l1source.Reference) [][]byte {
	t.Helper()
	ctx := t.Context()
	client, err := ethclient.DialContext(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var origin metisrpc.AppliedOrigin
	if err = client.Client().CallContext(ctx, &origin, "metis_getAppliedOrigin"); err != nil {
		t.Fatal(err)
	}
	number := uint64(origin.BlockNumber)
	_, domain, _, ok := img.HubProfile(number)
	if !ok {
		t.Fatal("missing historical Ethereum hub")
	}
	indexDir := filepath.Join(work, "executor-ethereum")
	x, err := indexer.Open(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := deliverySnapshot(ctx, x, img, reference, number)
	closeErr := x.Close()
	if err != nil || closeErr != nil || snapshot.Number < number {
		t.Fatalf("Ethereum index has not covered applied origin %d: %+v %v %v", number, snapshot, err, closeErr)
	}
	manifest, err := jsonfile.Read[genesis.Manifest](filepath.Join(work, "source", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	addresses, err := jsonfile.Read[struct {
		SystemAddresses struct{ L2BridgeDispatcher, L2FeeLedger common.Address }
	}]("../genesis/profile.json")
	if err != nil {
		t.Fatal(err)
	}
	retired := os.Getenv("METIS_BRIDGE_STEP") == "asset-retirement-delivery"
	prefix := "executor-"
	keyNumber := byte(9)
	if retired {
		prefix = "executor-retired-"
		keyNumber = 11
	}
	keys := filepath.Join(work, prefix+"keystore")
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{keyNumber}, 32))
	if err != nil {
		t.Fatal(err)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	if err := os.MkdirAll(keys, 0700); err != nil {
		t.Fatal(err)
	}
	keyFile, password := filepath.Join(keys, "executor-v1.json"), filepath.Join(keys, ".password")
	if _, err := os.Stat(keyFile); errors.Is(err, os.ErrNotExist) {
		if err := keystore.Save(keyFile, key, []byte("dev-bridge"), keystore.LightKDFParams()); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(password, []byte("dev-bridge"), 0600); err != nil {
		t.Fatal(err)
	}
	first, err := client.NonceAtHash(ctx, sender, n.Head().ExecutionHash)
	if err != nil {
		t.Fatal(err)
	}
	profile, _ := img.ProfilesAt(n.Head().H + 1)
	dispatcher := addresses.SystemAddresses.L2BridgeDispatcher
	code, err := client.CodeAtHash(ctx, dispatcher, n.Head().ExecutionHash)
	if err != nil {
		t.Fatal(err)
	}
	cfg := scheduler.Configuration{MaxRetrySeconds: 60, ReserveDirectory: filepath.Join(work, "reserve-incidents"), DailyBudgetWei: big.NewInt(2e18), MinBalanceWei: new(big.Int),
		RPC: url, JournalRoot: filepath.Join(work, prefix+"nonce"), DispatcherArtifact: "contracts/out/L2BridgeDispatcher.sol/L2BridgeDispatcher.json",
		Domain: txmanager.Domain{GenesisHeight: manifest.ExecutionGenesisHeight, Genesis: img.Commitments.ExecutionBlockHash, ChainID: img.Execution.Config.ChainID, Sender: sender, FirstNonce: first},
		Source: domain, Dispatcher: dispatcher, FeeLedger: addresses.SystemAddresses.L2FeeLedger, DispatcherCodeHash: crypto.Keccak256Hash(code), ProtocolProfile: profile,
		KeystoreFile: keyFile, PasswordFile: password, Indexed: &scheduler.IndexConfig{Network: filepath.Join(work, "source"), Contracts: "contracts/out", EthereumRPC: reference.ExecutionURL, BeaconURL: reference.BeaconURL, Directory: indexDir, Queue: filepath.Join(work, "executor-schedule"), ScanLimit: 8, RetrySeconds: 1},
	}
	permit := scheduler.Permission{CumulativeBudgetWei: big.NewInt(2e18), AcceptUnboundedDA: true, Indexed: true, Authorization: common.HexToHash("0x01"), Expires: time.Now().Add(time.Hour), MaxNetworkFeeWei: big.NewInt(1e18), FeeCapWei: big.NewInt(2000000000), TipCapWei: big.NewInt(1), GasLimit: 8000000}
	save := func(file string, data []byte) {
		t.Helper()
		if err = os.WriteFile(filepath.Join(work, file), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if os.Getenv("METIS_BRIDGE_STEP") == "asset-deliver-l2" {
		permit.MaxMessages = 1
		if os.Getenv("METIS_BRIDGE_MIXED") == "1" {
			permit.MaxMessages = 3
		}
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	save(prefix+"config.json", cfgBytes)
	permitBytes, err := json.Marshal(permit)
	if err != nil {
		t.Fatal(err)
	}
	save(prefix+"permission.json", permitBytes)
	initCmd := exec.CommandContext(ctx, "go", "run", "./cmd/metis-executor", "tx", "init", "--config", filepath.Join(work, prefix+"config.json"))
	initCmd.Dir = ".."
	if b, e := initCmd.CombinedOutput(); e != nil {
		t.Fatal(e, string(b))
	}
	if retired {
		cmd := exec.CommandContext(ctx, "go", "run", "./cmd/metis-executor", "run", "--once", "--config", filepath.Join(work, prefix+"config.json"), "--permission", filepath.Join(work, prefix+"permission.json"))
		cmd.Dir = ".."
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("retirement delivery %v %s", err, out)
		}
	} else {
		submitDuringProofOutage(t, work)
	}
	_, ready, _, err := pool.PendingAccount(sender)
	if err != nil || len(ready) != 1 || ready[0].Nonce() != first {
		t.Fatal("missing single transaction from Executor in public pool", err, len(ready))
	}
	if retired {
		call := ethereum.CallMsg{From: sender, To: ready[0].To(), Data: ready[0].Data(), Gas: ready[0].Gas()}
		if _, err := client.CallContractAtHash(ctx, call, n.Head().ExecutionHash); err != nil {
			t.Fatal("replacement worker cannot execute the retired message", err)
		}
		previous, err := crypto.ToECDSA(common.LeftPadBytes([]byte{9}, 32))
		if err != nil {
			t.Fatal(err)
		}
		call.From = crypto.PubkeyToAddress(previous.PublicKey)
		if _, err := client.CallContractAtHash(ctx, call, n.Head().ExecutionHash); err != nil {
			t.Fatal("previous worker cannot submit public delivery", err)
		}
	}
	raw, err := ready[0].MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	// The independent duplicate is a contract negative: it cannot earn twice.
	tx := ready[0]
	second, err := types.SignNewTx(key, types.LatestSignerForChainID(tx.ChainId()), &types.DynamicFeeTx{ChainID: tx.ChainId(), Nonce: first + 1, Gas: tx.Gas(), GasFeeCap: tx.GasFeeCap(), GasTipCap: tx.GasTipCap(), To: tx.To(), Data: tx.Data()})
	if err != nil {
		t.Fatal(err)
	}
	duplicate, err := second.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	transactions := [][]byte{raw, duplicate}
	if os.Getenv("METIS_BRIDGE_MIXED") != "1" {
		return transactions
	}
	// In the mixed run a second payer wins the asset race, then loses the retirement race.
	data := tx.Data()
	if !retired {
		artifact, err := jsonfile.Read[struct{ ABI json.RawMessage }](filepath.Join("..", cfg.DispatcherArtifact))
		if err != nil {
			t.Fatal(err)
		}
		api, err := abi.JSON(bytes.NewReader(artifact.ABI))
		if err != nil {
			t.Fatal(err)
		}
		method := api.Methods["executeMessages"]
		batch, err := scheduler.BatchInputs(method, data)
		if err != nil || len(batch.Ranges) < 2 {
			t.Fatal("expected a mixed multi-range batch", err)
		}
		part := batch.Ranges[0]
		if part.StartNonce != 0 || len(part.Envelopes) != 1 {
			t.Fatal("expected a single asset in the first epoch")
		}
		root := batch.Roots[part.RootIndex]
		part.RootIndex = 0
		data, err = api.Pack(method.Name, scheduler.ExecutionBatch{Roots: []scheduler.RootInput{root}, Ranges: []scheduler.MessageRange{part}})
		if err != nil {
			t.Fatal(err)
		}
	}
	payer, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := client.NonceAtHash(ctx, crypto.PubkeyToAddress(payer.PublicKey), n.Head().ExecutionHash)
	if err != nil {
		t.Fatal(err)
	}
	public, err := types.SignNewTx(payer, types.LatestSignerForChainID(tx.ChainId()), &types.DynamicFeeTx{
		ChainID: tx.ChainId(), Nonce: nonce, Gas: tx.Gas(), GasFeeCap: tx.GasFeeCap(), GasTipCap: tx.GasTipCap(), To: tx.To(), Data: data,
	})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := public.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if retired {
		return append(transactions, wire)
	}
	return append([][]byte{wire}, transactions...)
}

func checkExecutorDelivery(t *testing.T, work, url string) {
	t.Helper()
	retired := os.Getenv("METIS_BRIDGE_STEP") == "asset-retirement-delivery"
	prefix := "executor-"
	if retired {
		prefix = "executor-retired-"
	}
	cfg, err := jsonfile.Read[scheduler.Configuration](filepath.Join(work, prefix+"config.json"))
	if err != nil {
		t.Fatal(err)
	}
	client, err := ethclient.DialContext(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	// Re-run the real scheduler after installation. Accounting must finish even
	// though the next nonce was occupied by the deliberately independent duplicate.
	cmd := exec.CommandContext(t.Context(), "go", "run", "./cmd/metis-executor", "run", "--once", "--config", filepath.Join(work, prefix+"config.json"), "--permission", filepath.Join(work, prefix+"permission.json"))
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), txmanager.ErrUnknownNonce.Error()) {
		t.Fatalf("expected unknown duplicate nonce: %s %v", out, err)
	}
	q, err := scheduler.OpenQueue(cfg.Indexed.Queue, cfg.Domain)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	domain, err := cfg.Source.Hash()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := q.Ready(domain, time.Now().Add(time.Hour), cfg.Indexed.ScanLimit)
	if err != nil {
		t.Fatal(err)
	}
	sourceNonce := uint64(0)
	var expectedRemaining []uint64
	expectedCount := 1
	mixed := os.Getenv("METIS_BRIDGE_MIXED") == "1"
	var genericFee string
	switch os.Getenv("METIS_BRIDGE_STEP") {
	case "asset-retirement-delivery":
		sourceNonce = 1
		if mixed {
			sourceNonce = 4
			expectedRemaining = []uint64{2}
		}
	case "asset-deliver-l2":
		expectedRemaining = []uint64{1}
		if mixed {
			expectedRemaining = []uint64{2, 4}
			expectedCount = 3
		}
	default:
		source, err := jsonfile.Read[struct {
			Fee                   string
			Waiting, Batch, Multi bool
		}](filepath.Join(work, "l1-send.json"))
		if err != nil {
			t.Fatal(err)
		}
		genericFee = source.Fee
		if source.Multi {
			expectedCount = 3
		} else if source.Batch {
			expectedCount = 2
		}
		if source.Waiting {
			expectedRemaining = []uint64{0}
			sourceNonce = 1
		}
	}
	if len(rows) != len(expectedRemaining) {
		t.Fatal("unexpected remaining message after execution", rows)
	}
	for _, row := range rows {
		if row.TransactionNonce != nil || !slices.Contains(expectedRemaining, row.Nonce) {
			t.Fatal("unexpected reservation or remaining nonce", row)
		}
	}
	x, err := indexer.Open(cfg.Indexed.Directory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	m, err := txmanager.Open(cfg.JournalRoot, cfg.Domain, client, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	r, err := m.Record(cfg.Domain.FirstNonce)
	if err != nil || r.Included == nil || r.Included.Status != types.ReceiptStatusSuccessful || r.Included.ExecutionFee.Sign() <= 0 {
		t.Fatal("missing installed transaction", err)
	}
	if len(r.Intent.Messages) != expectedCount {
		t.Fatalf("expected %d messages in the same transaction, got %v", expectedCount, r.Intent.Messages)
	}
	total := new(big.Int)
	var results []scheduler.Settlement
	for i, id := range r.Intent.Messages {
		nonce := sourceNonce + uint64(i)
		if mixed && !retired && i == 2 {
			nonce = 3
		}
		raw, err := x.Envelope(domain, nonce)
		if err != nil {
			t.Fatal(err)
		}
		envelope, commitments, err := bridge.DecodeAppended(cfg.Source, raw)
		if err != nil {
			t.Fatal(err)
		}
		settled, err := q.Settled(r.Included.Hash, id)
		if err != nil {
			t.Fatal(err)
		}
		want := scheduler.Succeeded
		if retired {
			want = scheduler.FailedFinal
		}
		if mixed && !retired && ((i == 0 && envelope.MessageType != bridge.AssetTransferKind) || (i > 0 && envelope.MessageType != bridge.GenericCallKind)) {
			t.Fatal("mixed execution needs one asset and one Generic")
		}
		if i == 1 && !mixed || i == 2 && mixed {
			want = scheduler.GenericFailedFinal
		}
		wantEarned := envelope.SourceFee.AmountWei.String()
		if mixed && !retired && i == 0 {
			wantEarned = "0"
		}
		if settled.Message != commitments.MessageID || settled.Message != id || settled.Outcome != want || settled.EarnedWei != wantEarned || settled.ExecutionFeeWei != r.Included.ExecutionFee.String() || settled.DAFeeWei == "0" {
			t.Fatal("wrong per-message outcome or fees", settled)
		}
		if retired {
			checkRetiredPrincipal(t, work, client, cfg, raw, envelope, r)
		}
		total.Add(total, envelope.SourceFee.AmountWei)
		results = append(results, settled)
	}
	if genericFee != "" && total.String() != genericFee {
		t.Fatal("aggregate ledger accrual differs from source escrow", total, genericFee)
	}
	if expectedCount > 1 {
		data, err := json.Marshal(results)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(work, "executor-range-delivery.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	settled := results[0]
	data, err := json.Marshal(settled)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(work, prefix+"delivery.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

// Exercise both workers in one process while the proof worker's source rejects
// reads. The caller checks the independent transaction in the real public pool.
func checkRetiredPrincipal(t *testing.T, work string, c *ethclient.Client, cfg scheduler.Configuration, raw []byte, env bridge.Envelope, r txmanager.Record) {
	t.Helper()
	_, asset, _, err := bridge.DecodeAsset(cfg.Source, raw, env.SourceFee.ServiceGasUnits)
	if err != nil {
		t.Fatal(err)
	}
	info, err := jsonfile.Read[struct{ Token common.Address }](filepath.Join(work, "asset-addresses.json"))
	if err != nil {
		t.Fatal(err)
	}
	profile, err := jsonfile.Read[struct {
		SystemAddresses struct{ L2NativeReserve common.Address }
	}]("../genesis/profile.json")
	if err != nil {
		t.Fatal(err)
	}
	header, err := c.HeaderByHash(t.Context(), r.Included.Block)
	if err != nil {
		t.Fatal(err)
	}
	balance := func(hash common.Hash) *big.Int {
		t.Helper()
		if info.Token == profile.SystemAddresses.L2NativeReserve {
			b, err := c.BalanceAtHash(t.Context(), asset.Recipient, hash)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		data := append(crypto.Keccak256([]byte("balanceOf(address)"))[:4:4], common.LeftPadBytes(asset.Recipient.Bytes(), 32)...)
		b, err := c.CallContractAtHash(t.Context(), ethereum.CallMsg{To: &info.Token, Data: data}, hash)
		if err != nil || len(b) != 32 {
			t.Fatal("cannot read canonical recipient balance", err)
		}
		return new(big.Int).SetBytes(b)
	}
	if balance(header.ParentHash).Cmp(balance(r.Included.Block)) != 0 {
		t.Fatal("retired asset delivered principal to its original recipient")
	}
	receipt, err := c.TransactionReceipt(t.Context(), r.Included.Hash)
	if err != nil {
		t.Fatal(err)
	}
	created := crypto.Keccak256Hash([]byte("RefundEntitlementCreated(bytes32,(bytes32,bytes32,bytes32,uint32,uint256,address,bytes32,bytes32))"))
	found := 0
	for _, event := range receipt.Logs {
		if event.Address == cfg.Dispatcher && len(event.Topics) == 2 && event.Topics[0] == created && event.Topics[1] == r.Intent.Messages[0] {
			found++
		}
	}
	if found != 1 {
		t.Fatal("expected exactly one retired-message refund entitlement", found)
	}
}

func submitDuringProofOutage(t *testing.T, work string) {
	t.Helper()
	outage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "proof source unavailable", http.StatusServiceUnavailable)
	}))
	defer outage.Close()
	db := filepath.Join(work, "unavailable-proof")
	type proof struct {
		Database, Inbox, Network, Contracts, RPC string
		Stores                                   struct {
			Region    string
			Buckets   [2]string
			Endpoints [2]string
		}
	}
	cfg := struct {
		Proof     proof
		Execution map[string]string
	}{
		Execution: map[string]string{"Config": filepath.Join(work, "executor-config.json")},
		Proof:     proof{Database: db, Inbox: db + ".inbox", Network: filepath.Join(work, "source"), Contracts: "contracts/out", RPC: outage.URL},
	}
	cfg.Proof.Stores.Region = "us-east-1"
	cfg.Proof.Stores.Buckets = [2]string{"isolated-origin", "isolated-mirror"}
	cfg.Proof.Stores.Endpoints = [2]string{outage.URL, outage.URL}
	input, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(work, "executor-outage.json")
	if err = os.WriteFile(file, input, 0600); err != nil {
		t.Fatal(err)
	}
	if run := os.Getenv("METIS_JOINT_RUN"); run != "" {
		// Keep both services running while the DA account recovers. Repeat
		// the one-shot probe below to check the restart and its exit status.
		joint := exec.CommandContext(t.Context(), "bash", "tools/bridge/joint-executor.sh", work, run)
		joint.Dir = ".."
		if out, err := joint.CombinedOutput(); err != nil {
			t.Fatalf("joint worker delivery: %v %s", err, out)
		}
	}
	cmd := exec.CommandContext(t.Context(), "go", "run", "./cmd/metis-executor", "run", "--once", "--config", file, "--permission", filepath.Join(work, "executor-permission.json"))
	cmd.Dir = ".."
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("executor failed to report the injected RPC outage")
	}
	account, err := jsonfile.Read[struct {
		Height      *uint64
		NextNonce   *uint64
		Pending     *txmanager.PublicRecord
		ReservedWei string
		LastError   string
	}](filepath.Join(work, "executor-nonce.status.json"))
	if err != nil || account.LastError != "" || account.Height == nil || account.NextNonce == nil || account.Pending == nil || len(account.Pending.Versions) != 1 {
		t.Fatalf("missing pending version during proof outage: %+v %v", account, err)
	}
	exposure := account.Pending.Versions[0].Reservation
	if exposure == nil || exposure.DAExposure != txmanager.UnboundedDA || exposure.OperatingTotalWei == nil || exposure.OperatingTotalWei.Sign() <= 0 || exposure.OperatingTotalWei.String() != account.ReservedWei {
		t.Fatalf("execution account did not reserve its signed fee exposure during proof source outage: %+v %v; executor output: %s", account, err, output)
	}
	observed, err := json.Marshal(account)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(work, "executor-outage-account.json"), observed, 0600); err != nil {
		t.Fatal(err)
	}
	status, err := jsonfile.Read[struct{ LastError string }](db + ".status.json")
	if err != nil || !strings.Contains(status.LastError, "503") {
		t.Fatalf("injected proof source outage missing: %v %s %s", err, status.LastError, output)
	}
}
