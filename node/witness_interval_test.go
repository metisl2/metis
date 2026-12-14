package node

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

// TestBlockEndWitness uses signed history for both the lean archive and the
// independently collected interval. Rust replays the resulting shared vector.
func TestBlockEndWitness(t *testing.T) {
	t.Parallel()

	const executionGenesis = 41
	manifest, err := jsonfile.Read[genesis.Manifest]("../spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	manifest.HubUpgrades = [2]uint64{3, 4}
	manifest.ExecutionGenesisHeight = executionGenesis
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, rawManifest, 0o600); err != nil {
		t.Fatal(err)
	}
	image, err := genesis.Build(path, "../spec/genesis/authority.json", "../spec/genesis/evidence.json", "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	f := newRequestHistory(t, image)
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	store, factory := crypto.CreateAddress(sender, 0), crypto.CreateAddress(sender, 1)
	deploy := func(setup, code []byte) []byte {
		return append(append(append(setup, byte(0x5f+len(code))), code...),
			0x5f, 0x52, 0x60, byte(len(code)), 0x60, byte(32-len(code)), 0xf3)
	}
	deleteCode := append([]byte{0x73}, sender[:]...)
	deleteCode = append(deleteCode, 0xff)
	retainCode := common.FromHex("0x60015f5530ff")
	target := crypto.CreateAddress2(factory, [32]byte{}, crypto.Keccak256(deleteCode))
	retained := crypto.CreateAddress2(factory, [32]byte{}, crypto.Keccak256(retainCode))
	targetHash := crypto.Keccak256Hash(target[:])
	var sibling common.Address
	for i := uint64(1); ; i++ {
		binary.BigEndian.PutUint64(sibling[12:], i)
		hash := crypto.Keccak256Hash(sibling[:])
		if hash[0] == targetHash[0] && hash[1]>>4 == targetHash[1]>>4 && !f.el().Exist(sibling) {
			break
		}
	}
	f.nonce[3] = 2
	f.normal(
		f.resourceTx(0, 1_000_000, nil, deploy(common.FromHex("0x60015f5560016002556001600355"), common.FromHex("0x6020355f355500"))),
		f.resourceTx(1, 1_000_000, nil, deploy(nil, common.FromHex("0x365f5f375f365f5ff55000"))),
		f.signedTx(3, target, 1, nil),
		f.signedTx(3, sibling, 1, nil),
		f.signedTx(3, retained, 1, nil),
	)
	write := func(slot, value int64) []byte {
		return f.signedTx(3, store, 0, append(common.BigToHash(big.NewInt(slot)).Bytes(), common.BigToHash(big.NewInt(value)).Bytes()...))
	}
	client := f.rpcClient()
	missingTrieNode := regexp.MustCompile(`missing trie node ([0-9a-f]{64})`)
	run := func(prefix int, txs ...[]byte) common.Hash {
		t.Helper()
		parent := f.n.CurrentHeader()
		parentHead := f.n.Head()
		round := f.n.round()
		frozen := round.FrozenExecution()
		f.normal(txs...)
		step := &f.steps[len(f.steps)-1]
		var w consensus.Witness
		if err := rlp.DecodeBytes(step.Witness, &w); err != nil {
			t.Fatal(err)
		}
		disk := w.EL.MakeHashDB()
		defer func() { _ = disk.Close() }()
		triedb := triedb.NewDatabase(disk, triedb.HashDefaults)
		defer func() { _ = triedb.Close() }()
		sparse, err := elstate.New(parent.Root, elstate.NewDatabase(triedb, elstate.NewCodeDB(disk)))
		if err != nil {
			t.Fatal(err)
		}
		h := f.n.CurrentHeader()
		block := f.n.ExecutionChain().GetBlock(h.Hash(), h.Number.Uint64())
		signed, err := protocol.DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
		}
		winner := signed.Winner.Bid
		if _, err = round.BeginNormal(&frozen, h, signed.Open.Height, winner.SequencerIndex, winner.Amount); err != nil {
			t.Fatal(err)
		}
		_, err = execution.ExecuteNormal(t.Context(), f.n, parent, sparse, h, block.Transactions()[:prefix], frozen, false)
		if err == nil {
			t.Fatal("expected witness to miss a prefix-only trie node")
		}
		missing := missingTrieNode.FindStringSubmatch(err.Error())
		if missing == nil {
			t.Fatalf("wanted a prefix-only missing trie node, got %v", err)
		}
		hash := common.HexToHash(missing[1])
		if found, err := disk.Has(hash[:]); err != nil || found {
			t.Fatalf("prefix-only node is archived: %v", err)
		}
		var interval execution.TransactionInterval
		ref := rpc.BlockNumberOrHashWithHash(h.Hash(), true)
		if err := client.CallContext(t.Context(), &interval, "debug_transactionPrefixWitness", ref, hexutil.Uint64(len(txs))); err != nil {
			t.Fatal(err)
		}
		if len(interval.Public.Results) != len(txs) || interval.Public.Results[prefix-1].PostRoot == (common.Hash{}) {
			t.Fatal("missing prefix result")
		}
		if h.ParentHash != parentHead.ExecutionHash {
			t.Fatal("installed parent changed")
		}
		_, profile := image.ProfilesAt(*h.SlotNumber)
		if interval.Public.Profile != profile {
			t.Fatal("RPC returned the wrong historical execution profile")
		}
		if _, err := f.replica.trie.NodeReader(interval.Public.PreRoot); err == nil {
			t.Fatal("interval root leaked into the installed PathDB")
		}
		step.Interval = &interval
		return hash
	}
	storageSibling := run(2, write(0, 0), write(2, 0), write(1, 1))
	if f.el().GetState(store, common.Hash{}) != (common.Hash{}) || f.el().GetState(store, common.BigToHash(big.NewInt(3))) != common.BigToHash(big.NewInt(1)) {
		t.Fatal("wrong slot replacement")
	}
	// Store the Genesis hash and two pre-Genesis results. Exercise the
	// older reads first so geth has to cross the boundary while collecting.
	blockHashNonce := f.nonce[3] + 2
	init := []byte{0x60, executionGenesis - 2, 0x40, 0x60, 2, 0x55,
		0x60, executionGenesis - 1, 0x40, 0x60, 1, 0x55,
		0x60, executionGenesis, 0x40, 0x5f, 0x55, 0x00}
	run(1, f.signedTx(3, factory, 0, deleteCode), f.signedTx(3, target, 1, nil),
		f.resourceTx(blockHashNonce, 1_000_000, nil, init))
	f.nonce[3]++
	hashReader := crypto.CreateAddress(sender, blockHashNonce)
	db := f.el()
	if db.GetState(hashReader, common.Hash{}) != image.Commitments.ExecutionBlockHash ||
		db.GetState(hashReader, common.BigToHash(big.NewInt(1))) != (common.Hash{}) ||
		db.GetState(hashReader, common.BigToHash(big.NewInt(2))) != (common.Hash{}) {
		t.Fatal("BLOCKHASH did not honor the execution Genesis boundary")
	}
	var archived consensus.Witness
	if err := rlp.DecodeBytes(f.steps[2].Witness, &archived); err != nil {
		t.Fatal(err)
	}
	if got := archived.EL.Headers[len(archived.EL.Headers)-1].Number.Uint64(); got != executionGenesis {
		t.Fatalf("oldest archived ancestor = %d, want %d", got, executionGenesis)
	}
	genesisHeader := f.replica.GetHeaderByNumber(image.Execution.Number)
	rawdb.DeleteHeader(f.replica.el, genesisHeader.Hash(), image.Execution.Number)
	blockRef := rpc.BlockNumberOrHashWithHash(f.replica.CurrentHeader().Hash(), true)
	err = client.CallContext(t.Context(), nil, "debug_transactionPrefixWitness", blockRef, hexutil.Uint64(3))
	rawdb.WriteHeader(f.replica.el, genesisHeader)
	if err == nil || !strings.Contains(err.Error(), "BLOCKHASH ancestor unavailable") {
		t.Fatalf("prefix replay without its accessed historical header: %v", err)
	}
	f.steps[2].ReleaseCode = []hexutil.Bytes{f.n.frozen.Forks.Releases[1].Code}
	if !f.el().GetBalance(target).IsUint64() || f.el().GetBalance(target).Uint64() == 0 || f.el().GetNonce(target) != 0 {
		t.Fatal("deleted account was not recreated as a balance-only account")
	}
	f.normal(write(1, 0), f.signedTx(3, factory, 0, retainCode))
	account := f.el()
	if account.GetNonce(retained) != 0 || account.GetStorageRoot(retained) != types.EmptyRootHash ||
		len(account.GetCode(retained)) != 0 || account.GetBalance(retained).IsZero() {
		t.Fatal("Amsterdam must retain balance and reset the rest of the account")
	}
	step := &f.steps[len(f.steps)-1]
	step.ReleaseCode = []hexutil.Bytes{f.n.frozen.Forks.Releases[2].Code}
	var w consensus.Witness
	if err := rlp.DecodeBytes(step.Witness, &w); err != nil {
		t.Fatal(err)
	}
	for node := range w.EL.State {
		if crypto.Keccak256Hash([]byte(node)) == storageSibling {
			step.RequiredNode = &storageSibling
			return
		}
	}
	t.Fatal("expected the surviving slot node in the final deletion witness")
}

func TestWitnessRPCRetention(t *testing.T) {
	t.Parallel()

	f := newRequestNodes(t, testgenesis.Approved(t))
	f.normal(f.resourceTx(0, 1_000_000, nil, common.FromHex("0x00")))
	h := f.replica.CurrentHeader()
	height := *h.SlotNumber
	original := f.steps[0].Witness
	var archived consensus.Witness
	if err := rlp.DecodeBytes(original, &archived); err != nil {
		t.Fatal(err)
	}
	// Force archive segmentation through native values. The RPC returns
	// only the EL witness and must stay within its response budget.
	archived.NativeValues = append(archived.NativeValues, make([]byte, storage.WitnessSegmentBytes))
	store := func() {
		t.Helper()
		raw, err := rlp.EncodeToBytes(&archived)
		if err != nil {
			t.Fatal(err)
		}
		batch := f.replica.cl.NewBatch()
		defer batch.Close()
		if err := storage.PutWitness(batch, height, raw); err != nil {
			t.Fatal(err)
		}
		if err := batch.Write(); err != nil {
			t.Fatal(err)
		}
	}
	store()
	client := f.rpcClient()
	ref := rpc.BlockNumberOrHashWithHash(h.Hash(), true)
	var result stateless.ExtWitness
	if err := client.CallContext(t.Context(), &result, "debug_executionWitness", ref); err != nil {
		t.Fatal(err)
	}
	if len(result.State) != len(archived.EL.State) || len(result.Headers) == 0 || result.Headers[len(result.Headers)-1].Hash() != h.ParentHash {
		t.Fatal("segmented archive changed the EL witness")
	}

	// A view with an EL state floor at the block can still serve its
	// archived witness, but cannot execute a prefix from the parent.
	view := f.replica.History()
	backend := *view.installedBackend
	backend.base = &installedBase{Head: view.Head()}
	view.installedBackend = &backend
	pool, err := txpool.New(f.replica.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	server, err := metisrpc.NewServer(func() *chainview.View { return view.readView() }, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	pruned := rpc.DialInProc(server)
	t.Cleanup(pruned.Close)
	var coded rpc.Error
	if err := pruned.CallContext(t.Context(), nil, "debug_transactionPrefixWitness", ref, hexutil.Uint64(1)); !errors.As(err, &coded) || coded.ErrorCode() != -32001 {
		t.Fatalf("pruned parent state: %v", err)
	}
	if err := pruned.CallContext(t.Context(), &result, "debug_executionWitness", ref); err != nil {
		t.Fatal(err)
	}

	archived.EL.Codes[string(make([]byte, storage.WitnessSegmentBytes))] = struct{}{}
	store()
	if err := client.CallContext(t.Context(), nil, "debug_executionWitness", ref); err == nil || err.Error() != "trace result exceeds 16 MiB" {
		t.Fatalf("oversized block witness: %v", err)
	}

	if err := storage.PruneWitnesses(f.replica.cl, height, height, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.CallContext(t.Context(), nil, "debug_executionWitness", ref); !errors.As(err, &coded) || coded.ErrorCode() != -32001 {
		t.Fatalf("pruned block witness: %v", err)
	}
	var interval execution.TransactionInterval
	if err := client.CallContext(t.Context(), &interval, "debug_transactionPrefixWitness", ref, hexutil.Uint64(1)); err != nil {
		t.Fatal(err)
	}
}
