package rpc_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethpool "github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/txmanager"
	"github.com/metisl2/metis/txpool"
)

type evictionProof struct {
	Data             hexutil.Bytes
	To               common.Address
	Ref, Block, Root common.Hash
	Count            uint64
}

type evictionSend struct {
	Number, Nonce uint64
	Message       common.Hash
}

func TestArchivedOriginEviction(t *testing.T) {
	mode := os.Getenv("METIS_ORIGIN_EVICTION")
	if mode == "" {
		t.Skip("requires the Generic source projection and signed continuation archive")
	}
	t.Run("prepared", func(t *testing.T) { archivedOriginEviction(t, mode, false) })
	if mode == "online" {
		t.Run("indexed", func(t *testing.T) { archivedOriginEviction(t, mode, true) })
	}
}

func archivedOriginEviction(t *testing.T, mode string, indexed bool) {
	work := os.Getenv("METIS_BRIDGE_RUN")
	ctx := t.Context()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	image, e := genesis.BuildApproved(filepath.Join(work, "source"), "../contracts/out")
	check(e)
	head, e := jsonfile.Read[protocol.Head](filepath.Join(work, "head.json"))
	check(e)
	dir := t.TempDir()
	check(image.Install(dir))
	n, e := metisnode.OpenNode(dir, image)
	check(e)
	defer func() { _ = n.Close() }()
	check(n.ReplayDirectory(ctx, filepath.Join(work, "history"), head.H, nil))
	if n.Head() != head {
		t.Fatal("unexpected signed head")
	}
	out := filepath.Join(work, "eviction")
	first, e := jsonfile.Read[evictionSend](filepath.Join(out, "first.json"))
	check(e)
	second, e := jsonfile.Read[evictionSend](filepath.Join(out, "second.json"))
	check(e)
	files, e := filepath.Glob(filepath.Join(work, "eviction-observations", "*.history.json"))
	check(e)
	valRef, seqRef, e := l1source.ReadReferences(filepath.Join(work, "sources.json"))
	check(e)
	// The two runs share source history but can select different valid
	// origins for delivery at the same Metis height. Keep their blocks apart.
	chainDir := out
	if indexed {
		chainDir = t.TempDir()
	}
	open := func(id byte, ref l1source.Reference) *rolesigner.Signer {
		key, e := crypto.ToECDSA(common.LeftPadBytes([]byte{id}, 32))
		check(e)
		s, e := testkeys.Open(filepath.Join(chainDir, "signer-"+strconv.Itoa(int(id))), key, ref)
		check(e)
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	val, seq := open(1, valRef), open(2, seqRef)
	clock := bridgeClock(max(head.Time+1, uint64(time.Now().Unix())))
	pool, e := txpool.New(n.InstalledView, new(uint64(0)))
	check(e)
	defer func() { _ = pool.Close() }()
	serv, e := metisrpc.NewServer(n.InstalledView, pool, &clock)
	check(e)
	defer serv.Stop()
	local := httptest.NewServer(serv)
	defer local.Close()
	client, e := ethclient.Dial(local.URL)
	check(e)
	defer client.Close()
	proof := func(name string, nonce uint64, cached ...string) evictionProof {
		file := filepath.Join(out, name+".json")
		if _, e := os.Stat(file); os.IsNotExist(e) && mode == "online" {
			args := append([]string{"tools/bridge/eviction-proof.mjs", work, local.URL, strconv.FormatUint(nonce, 10)}, cached...)
			cmd := exec.CommandContext(ctx, "node", args...)
			cmd.Dir = ".."
			cmd.Stderr = os.Stderr
			b, e := cmd.Output()
			check(e)
			check(os.WriteFile(file, b, 0600))
		}
		p, e := jsonfile.Read[evictionProof](file)
		check(e)
		return p
	}
	block := func(txs [][]byte) {
		path := filepath.Join(chainDir, fmt.Sprintf("%d.ssz", n.Head().H+1))
		raw, e := os.ReadFile(path)
		if os.IsNotExist(e) && mode == "online" {
			raw, e = n.Produce(ctx, &clock, val, seq, protocol.Input{BidGwei: 1, Transactions: txs})
			check(e)
			check(os.WriteFile(path, raw, 0600))
		}
		check(e)
		rec, e := protocol.DecodeRecord(raw)
		check(e)
		var input protocol.Input
		check(protocol.UnmarshalSSZ(&input, rec.OriginalInput))
		if len(input.Transactions) != len(txs) {
			t.Fatal("unexpected block transactions")
		}
		for i := range txs {
			if !bytes.Equal(txs[i], input.Transactions[i]) {
				t.Fatal("transaction differs from submitted bytes")
			}
		}
		check(n.Import(ctx, raw))
		clock = bridgeClock(max(uint64(clock), n.Head().Time+1))
	}
	cfg, e := jsonfile.Read[scheduler.Configuration](filepath.Join(work, "executor-config.json"))
	check(e)
	profile, e := jsonfile.Read[struct {
		SystemAddresses struct{ L1Origin, L2FeeLedger common.Address }
	}]("../genesis/profile.json")
	check(e)
	nonce, e := client.NonceAt(ctx, cfg.Domain.Sender, nil)
	check(e)
	run := t.TempDir()
	bin := filepath.Join(run, "executor")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/metis-executor")
	cmd.Dir = ".."
	cmd.Stderr = os.Stderr
	check(cmd.Run())
	cfg.RPC = local.URL
	cfg.Domain.FirstNonce = nonce
	cfg.JournalRoot = filepath.Join(run, "journal")
	originalIndex := cfg.Indexed
	cfg.Indexed = nil
	cfg.KeystoreFile = filepath.Join(work, "executor-keystore", "executor-v1.json")
	cfg.PasswordFile = filepath.Join(work, "executor-keystore", ".password")
	save := func(name string, x any) {
		b, e := json.Marshal(x)
		check(e)
		check(os.WriteFile(filepath.Join(run, name), b, 0600))
	}
	save("config.json", cfg)
	permit, e := jsonfile.Read[scheduler.Permission](filepath.Join(work, "executor-permission.json"))
	check(e)
	permit.Indexed = false
	permit.Expires = time.Now().Add(time.Hour)
	cli := func(extra ...string) []byte {
		args := append(extra, "--config", filepath.Join(run, "config.json"))
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = ".."
		cmd.Stderr = os.Stderr
		b, e := cmd.Output()
		check(e)
		return b
	}
	cli("tx", "init")
	var previous common.Hash
	send := func(p evictionProof, wantNonce uint64, bump int64) *types.Transaction {
		permit.Tasks = []scheduler.Task{{Call: scheduler.Prepared{To: p.To, Data: p.Data}}}
		if indexed && bump > 1 {
			// Give the operator no prepared calldata. The expected proof
			// comes independently from the TypeScript SDK.
			permit.Indexed, permit.Tasks = true, nil
			cfg.Indexed = originalIndex
			cfg.Indexed.Queue = filepath.Join(run, "queue")
			save("config.json", cfg)
		}
		permit.GasLimit = 12000000
		permit.FeeCapWei = big.NewInt(2000000000 * bump)
		permit.TipCapWei = big.NewInt(1000000 * bump)
		if bump > 1 {
			args := []string{"tx", "replace", "--permission", filepath.Join(run, "permission.json"), "--nonce", strconv.FormatUint(wantNonce, 10), "--expected-hash", previous.Hex()}
			// Preview a larger gas allowance for the rebuilt proof, then
			// preview and apply the limit in the signed continuation.
			for _, gas := range []uint64{permit.GasLimit + 1_000_000, permit.GasLimit} {
				candidate := permit
				candidate.GasLimit = gas
				save("permission.json", candidate)
				var preview struct {
					Record         txmanager.PublicRecord
					FeeWei, TipWei string
					Reservation    *txmanager.Reservation
				}
				check(json.Unmarshal(cli(args...), &preview))
				if len(preview.Record.Versions) != 1 || preview.Record.Versions[0].Hash != previous || preview.Reservation == nil || pool.PooledTransaction(previous) == nil {
					t.Fatal("preview changed pending version or omitted reservation")
				}
				fee, ok := new(big.Int).SetString(preview.FeeWei, 10)
				if !ok || preview.Reservation.MaxExecutionFeeWei.Cmp(new(big.Int).Mul(fee, new(big.Int).SetUint64(gas))) != 0 {
					t.Fatal("wrong gas reservation after origin eviction", gas)
				}
				if indexed {
					if _, err := os.Stat(cfg.Indexed.Queue); !os.IsNotExist(err) {
						t.Fatal("preview touched the scheduling queue")
					}
				}
			}
			apply := append(args, "--apply", "--operation-id", "proof-replacement")
			result := cli(apply...)
			if !bytes.Equal(result, cli(apply...)) {
				t.Fatal("repeated operation lost result")
			}
		} else {
			save("permission.json", permit)
			cli("run", "--once", "--permission", filepath.Join(run, "permission.json"))
		}
		_, pending, _, e := pool.PendingAccount(cfg.Domain.Sender)
		check(e)
		if len(pending) != 1 || pending[0].Nonce() != wantNonce || !bytes.Equal(pending[0].Data(), p.Data) {
			t.Fatal("public pool did not receive permitted version")
		}
		previous = pending[0].Hash()
		return pending[0]
	}
	call := func(to common.Address, data []byte) ([]byte, error) {
		return client.CallContract(ctx, ethereum.CallMsg{From: cfg.Domain.Sender, To: &to, Gas: 12000000, Data: data}, nil)
	}
	get := func(to common.Address, method string, args ...common.Hash) ([]byte, error) {
		data := crypto.Keccak256([]byte(method))[:4]
		for _, a := range args {
			data = append(data, a[:]...)
		}
		return call(to, data)
	}
	word := func(to common.Address, method string, args ...common.Hash) *big.Int {
		v, e := get(to, method, args...)
		check(e)
		return new(big.Int).SetBytes(v)
	}
	origin := profile.SystemAddresses.L1Origin
	ledger := profile.SystemAddresses.L2FeeLedger
	capacity := int(word(origin, "CAPACITY()").Uint64())
	var old, newProof evictionProof
	var stale *types.Transaction
	anchor := -1
	var firstBlock common.Hash
	for i, path := range files {
		h, e := jsonfile.Read[l1source.History](path)
		check(e)
		num := h.Evidence.Header.Number.Uint64()
		if anchor < 0 && num >= first.Number {
			if num >= second.Number {
				t.Fatal("missing intermediate source root")
			}
			anchor = i
			firstBlock = h.Evidence.Header.Hash()
		}
		if num <= n.SourceStatus().ExecutionNumber {
			continue
		}
		check(n.StageHistory(&h))
		block(nil)
		if anchor >= 0 && i == anchor+1 {
			old = proof("old", first.Nonce)
			if old.Block != firstBlock {
				t.Fatal("old proof does not use first eligible projection")
			}
			if old.Count != first.Nonce+1 {
				t.Fatal("old root count")
			}
			stale = send(old, nonce, 1)
			// Exercise the Metis pool before advancing the projection. Increasing the
			// fee cap alone cannot replace the signed call even if the new cap doubles.
			payer, e := crypto.ToECDSA(common.LeftPadBytes([]byte{9}, 32))
			check(e)
			if crypto.PubkeyToAddress(payer.PublicKey) != cfg.Domain.Sender {
				t.Fatal("wrong development payer")
			}
			low, e := types.SignNewTx(payer, types.LatestSignerForChainID(cfg.Domain.ChainID), &types.DynamicFeeTx{
				ChainID: cfg.Domain.ChainID, Nonce: nonce, Gas: stale.Gas(), GasTipCap: stale.GasTipCap(), GasFeeCap: new(big.Int).Lsh(stale.GasFeeCap(), 1), To: stale.To(), Data: stale.Data(),
			})
			check(e)
			if _, e = pool.Admit(low); !errors.Is(e, gethpool.ErrReplaceUnderpriced) || pool.PooledTransaction(stale.Hash()) == nil {
				t.Fatal("underpriced replacement changed Metis pool", e)
			}
			_, e = call(old.To, old.Data)
			check(e)
		}
		if anchor >= 0 && i == anchor+capacity {
			newProof = proof("new", first.Nonce)
			break
		}
	}
	if stale == nil || newProof.Count != second.Nonce+1 || old.Root == newProof.Root || old.Ref == newProof.Ref {
		t.Fatal("need two authenticated covering roots and a full projection ring")
	}
	_, e = get(origin, "getOrigin(bytes32)", old.Ref)
	check(e)
	_, e = call(old.To, old.Data)
	check(e)
	_, e = call(newProof.To, newProof.Data)
	check(e)
	// eth_call still accepts the old proof at this parent. The public fee simulation must
	// apply the imminent parent projection and reject the same proof before broadcast.
	estimate := func(data []byte) error {
		tx := types.NewTx(&types.DynamicFeeTx{ChainID: cfg.Domain.ChainID, Nonce: nonce, Gas: stale.Gas(), GasFeeCap: stale.GasFeeCap(), GasTipCap: stale.GasTipCap(), To: &cfg.Dispatcher, Data: data})
		raw, e := tx.MarshalBinary()
		check(e)
		_, _, e = pool.Estimate(ctx, cfg.Domain.Sender, raw, clock.Now())
		return e
	}
	if e = estimate(old.Data); !errors.Is(e, vm.ErrExecutionReverted) {
		t.Fatalf("prospective NORMAL should reject stale origin: %v", e)
	}
	check(estimate(newProof.Data))
	parent := n.Head().H
	earned := func() *big.Int { return word(ledger, "totalEarnedETHWei()") }
	outcome := func(id common.Hash) uint64 { return word(cfg.Dispatcher, "outcomes(bytes32)", id).Uint64() }
	root := func(id common.Hash) (bool, common.Hash) {
		v, e := get(cfg.Dispatcher, "authenticatedRoots(bytes32)", id)
		check(e)
		if len(v) != 64 {
			t.Fatal("cache layout")
		}
		return v[31] == 1, common.BytesToHash(v[32:])
	}
	before := earned()
	block(nil)
	if _, e = get(origin, "getOrigin(bytes32)", old.Ref); e == nil {
		t.Fatal("BeginBlock retained expired origin")
	}
	if _, e = call(old.To, old.Data); e == nil {
		t.Fatal("expired proof remains executable")
	}
	_, e = call(newProof.To, newProof.Data)
	check(e)
	if ok, _ := root(old.Root); ok || outcome(first.Message) != 0 || earned().Cmp(before) != 0 {
		t.Fatal("stale candidate mutated state")
	}
	if indexed {
		var applied metisrpc.AppliedOrigin
		check(client.Client().CallContext(ctx, &applied, "metis_getAppliedOrigin"))
		x, e := indexer.Open(originalIndex.Directory)
		check(e)
		_, e = deliverySnapshot(ctx, x, image, seqRef, uint64(applied.BlockNumber))
		check(errors.Join(e, x.Close()))
		newProof = proof("indexed", first.Nonce)
		if newProof.Block != applied.BlockHash || newProof.Ref == old.Ref {
			t.Fatal("wrong indexed replacement reference")
		}
	}
	replacement := send(newProof, nonce, 2)
	if pool.PooledTransaction(stale.Hash()) != nil || pool.PooledTransaction(replacement.Hash()) == nil {
		t.Fatal("shared pool failed same-nonce replacement")
	}
	deliver := func(tx *types.Transaction) {
		_, pending, _, e := pool.PendingAccount(cfg.Domain.Sender)
		check(e)
		if len(pending) != 1 || pending[0].Hash() != tx.Hash() {
			t.Fatal("selected pending transaction differs")
		}
		raw, e := pending[0].MarshalBinary()
		check(e)
		block([][]byte{raw})
		r, e := client.TransactionReceipt(ctx, tx.Hash())
		check(e)
		if r.Status != types.ReceiptStatusSuccessful || r.BlockHash != n.Head().ExecutionHash {
			t.Fatal("expected successful canonical receipt")
		}
	}
	deliver(replacement)
	dispatcherABI, e := jsonfile.Read[struct{ ABI json.RawMessage }]("../contracts/out/L2BridgeDispatcher.sol/L2BridgeDispatcher.json")
	check(e)
	contract, e := abi.JSON(bytes.NewReader(dispatcherABI.ABI))
	check(e)
	method := contract.Methods["execute"]
	manifest, e := jsonfile.Read[struct {
		GenericBridge struct {
			Hub struct {
				Proxy, Implementation struct {
					Account  common.Address
					CodeHash common.Hash
				}
			}
		}
	}](filepath.Join(work, "source", "manifest.json"))
	hub := manifest.GenericBridge.Hub
	check(e)
	bindings := func(p evictionProof, want evictionSend) (common.Hash, *big.Int) {
		args, e := method.Inputs.Unpack(p.Data[4:])
		check(e)
		if p.Ref == (common.Hash{}) {
			field := abi.Arguments{method.Inputs[1]}
			packed, e := field.Pack(args[1])
			check(e)
			empty, e := field.Pack(reflect.Zero(field[0].Type.GetType()).Interface())
			check(e)
			if !bytes.Equal(packed, empty) {
				t.Fatal("cache hit carried authentication evidence")
			}
		}
		decoded, id, e := bridge.DecodeAppended(cfg.Source, args[2].([]byte))
		check(e)
		if id.MessageID != want.Message || decoded.SourceNonce != want.Nonce {
			t.Fatal("prepared message differs from real source receipt")
		}
		hashTy, e := abi.NewType("bytes32", "", nil)
		check(e)
		addrTy, e := abi.NewType("address", "", nil)
		check(e)
		binding, e := (abi.Arguments{{Type: hashTy}, {Type: addrTy}, {Type: hashTy}, {Type: addrTy}, {Type: hashTy}, method.Inputs[1]}).Pack(p.Ref, hub.Proxy.Account, hub.Proxy.CodeHash, hub.Implementation.Account, hub.Implementation.CodeHash, args[1])
		check(e)
		return crypto.Keccak256Hash(binding), decoded.SourceFee.AmountWei
	}
	expectedRef, fee := bindings(newProof, first)
	ok, ref := root(newProof.Root)
	if !ok || ref != expectedRef || outcome(first.Message) != 1 || new(big.Int).Sub(earned(), before).Cmp(fee) != 0 {
		t.Fatal("replacement failed to authenticate and earn", ref, expectedRef)
	}
	replacedAt := n.Head().H
	var report struct {
		Record    txmanager.Record
		EarnedWei *big.Int
	}
	cli("tx", "reconcile", "--apply", "--operation-id", "settlement", "--nonce", strconv.FormatUint(nonce, 10))
	check(json.Unmarshal(cli("tx", "report", "--nonce", strconv.FormatUint(nonce, 10)), &report))
	record := report.Record
	if len(record.Versions) != 2 || record.Versions[0].Hash != stale.Hash() || record.Versions[1].Hash != replacement.Hash() || record.Included == nil || record.Included.Hash != replacement.Hash() || record.Included.ExecutionFee.Sign() <= 0 || record.Included.ActualDAWei.Sign() <= 0 || report.EarnedWei.Cmp(fee) != 0 {
		t.Fatal("replacement journal or fee accounting differs")
	}
	if indexed {
		return
	}
	middle := earned()
	if len(files) < anchor+2*capacity {
		t.Fatal("missing authenticated successors for replacement origin")
	}
	for i := anchor + capacity + 1; i < anchor+2*capacity; i++ {
		if i == anchor+2*capacity-1 {
			block(nil)
			_, e = get(origin, "getOrigin(bytes32)", newProof.Ref)
			check(e)
		}
		h, e := jsonfile.Read[l1source.History](files[i])
		check(e)
		check(n.StageHistory(&h))
		block(nil)
	}
	block(nil)
	if _, e = get(origin, "getOrigin(bytes32)", newProof.Ref); e == nil {
		t.Fatal("missing authenticated successors to evict replacement origin")
	}
	cached := proof("cached", second.Nonce, newProof.Block.Hex())
	if cached.Root != newProof.Root || cached.Ref != (common.Hash{}) {
		t.Fatal("expected cached membership")
	}
	_, secondFee := bindings(cached, second)
	cachedTx := send(cached, nonce+1, 1)
	deliver(cachedTx)
	ok, ref = root(newProof.Root)
	if !ok || ref != expectedRef || outcome(second.Message) != 1 || new(big.Int).Sub(earned(), middle).Cmp(secondFee) != 0 {
		t.Fatal("cached root failed to execute second leaf")
	}
	result, e := json.Marshal(map[string]any{"parentH": parent, "evictedH": parent + 1, "deliveredH": replacedAt, "cachedH": n.Head().H, "oldRoot": old.Root, "newRoot": newProof.Root, "oldOrigin": old.Ref, "newOrigin": newProof.Ref, "nonce": nonce, "replacementExecutionFee": record.Included.ExecutionFee.String(), "replacementDAFee": record.Included.ActualDAWei.String(), "stale": stale.Hash(), "replacement": replacement.Hash(), "cached": cachedTx.Hash(), "earned": new(big.Int).Sub(earned(), before).String()})
	check(e)
	t.Log(string(result))
	file := filepath.Join(out, "result.json")
	if mode == "online" {
		check(os.WriteFile(file, result, 0600))
	} else {
		want, e := os.ReadFile(file)
		check(e)
		if !bytes.Equal(want, result) {
			t.Fatal("independent replay differs from recorded result")
		}
	}
}
