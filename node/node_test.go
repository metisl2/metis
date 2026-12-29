package node

import (
	"bytes"
	"context"
	"crypto/ecdsa"

	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	rolesigner "github.com/metisl2/metis/signer"

	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

type testClock uint64

func (c *testClock) Now() uint64 { return uint64(*c) }
func (c *testClock) WaitUntil(ctx context.Context, t uint64) error {
	*c = testClock(max(uint64(*c), t))
	return ctx.Err()
}
func installed(t testing.TB, path string, i *genesis.Image) *Node {
	t.Helper()
	if err := i.Install(path); err != nil {
		t.Fatal(err)
	}
	n, err := OpenNode(path, i)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// archivedSource exercises the signing path using the checked-in historical proof.
type archivedSource struct {
	Finalized, Canonical      bool
	ExecutionOptimistic       *bool
	BeaconRoot, ExecutionHash common.Hash
	ExecutionNumber           uint64
}

func (s archivedSource) Confirm(_ context.Context, a l1source.Anchor) error {
	if !s.Finalized || !s.Canonical || s.ExecutionOptimistic == nil || *s.ExecutionOptimistic || a.Finality != s.BeaconRoot || a.Execution != s.ExecutionHash || a.Number != s.ExecutionNumber {
		return errors.New("archived source differs")
	}
	return nil
}
func validatorSigner(t testing.TB, path string, b byte) *rolesigner.Signer {
	t.Helper()
	return signerWithSource(t, path, b, true, testkeys.Schedule)
}

func sequencerSigner(t testing.TB, path string, b byte) *rolesigner.Signer {
	t.Helper()
	return signerWithSource(t, path, b, false, testkeys.Schedule)
}

func signerWithSource(t testing.TB, path string, b byte, validator bool, schedule protocol.Schedule) *rolesigner.Signer {
	t.Helper()
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	var source rolesigner.FinalizedSource
	if file := os.Getenv("METIS_L1_SOURCES"); file != "" {
		primary, secondary, err := l1source.ReadReferences(file)
		if err != nil {
			t.Fatal(err)
		}
		source = primary
		if !validator {
			source = secondary
		}
	} else {
		captured, err := jsonfile.Read[struct{ Validator, Sequencer archivedSource }]("../spec/testvectors/l1-reference.json")
		if err != nil {
			t.Fatal(err)
		}
		source = captured.Validator
		if !validator {
			source = captured.Sequencer
		}
	}
	fixture := &signerFixture{key, source}
	fixtureKey := testkeys.Key{Private: key}
	s, err := rolesigner.Open(path, fixtureKey.Backend(), fixtureKey.PublicKey(), fixture, schedule)
	if err != nil {
		t.Fatal(err)
	}
	signerFixtures.Store(s, fixture)
	t.Cleanup(func() { signerFixtures.Delete(s) })
	return s
}
func TestRotatedValidatorReference(t *testing.T) {
	file := filepath.Join(t.TempDir(), "sources.json")
	if err := os.WriteFile(file, []byte(`{"BN0":"validator-bn","EL0":"validator-el","BN1":"sequencer-bn","EL1":"sequencer-el"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("METIS_L1_SOURCES", file)
	for _, tc := range []struct {
		signer *rolesigner.Signer
		want   l1source.Reference
	}{
		{validatorSigner(t, t.TempDir(), 6), l1source.Reference{BeaconURL: "validator-bn", ExecutionURL: "validator-el"}},
		{sequencerSigner(t, t.TempDir(), 2), l1source.Reference{BeaconURL: "sequencer-bn", ExecutionURL: "sequencer-el"}},
	} {
		t.Cleanup(func() {
			if err := tc.signer.Close(); err != nil {
				t.Error(err)
			}
		})
		if fixtureFor(tc.signer).source != tc.want {
			t.Errorf("source %v, want %v", fixtureFor(tc.signer).source, tc.want)
		}
	}
}

func workload(t testing.TB, n *Node) protocol.Quote {
	t.Helper()
	recipient := common.HexToAddress("0x10001")
	input := protocol.Quote{BidGwei: n.native.MaxBid}
	if n.head.H != 0 {
		return input
	}
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	target := crypto.CreateAddress(crypto.PubkeyToAddress(key.PublicKey), 1)
	// Store 42 on empty calldata, revert on nonempty calldata.
	runtime := common.FromHex("0x36156008575f5ffd5b602a5f5500")
	init := append([]byte{0x60, byte(len(runtime)), 0x60, 10, 0x5f, 0x39, 0x60, byte(len(runtime)), 0x5f, 0xf3}, runtime...)
	for nonce, tx := range []struct {
		to    *common.Address
		value int64
		data  []byte
	}{{&recipient, 13, nil}, {nil, 0, init}, {&target, 0, nil}, {&target, 29, []byte{1}}} {
		signed, err := types.SignNewTx(key, types.LatestSigner(n.config), &types.DynamicFeeTx{ChainID: n.config.ChainID, Nonce: uint64(nonce), GasTipCap: big.NewInt(3), GasFeeCap: big.NewInt(2_000_000_000), Gas: 5_000_000, To: tx.to, Value: big.NewInt(tx.value), Data: tx.data})
		if err != nil {
			t.Fatal(err)
		}
		b, err := signed.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		input.Transactions = append(input.Transactions, b)
	}
	return input
}

func TestIndependentHistory(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	producer := installed(t, t.TempDir(), img)
	defer func() {
		if err := producer.Close(); err != nil {
			t.Error(err)
		}
	}()
	replica := installed(t, t.TempDir(), testgenesis.Approved(t))
	defer func() {
		if err := replica.Close(); err != nil {
			t.Error(err)
		}
	}()
	validator := validatorSigner(t, t.TempDir(), 1)
	defer func() {
		if err := validator.Close(); err != nil {
			t.Error(err)
		}
	}()
	sequencer := sequencerSigner(t, t.TempDir(), 2)
	defer func() {
		if err := sequencer.Close(); err != nil {
			t.Error(err)
		}
	}()
	clock := testClock(producer.head.Time)
	export := os.Getenv("METIS_HISTORY_EXPORT")
	if export != "" {
		if os.Getenv("METIS_L1_SOURCES") == "" && os.Getenv("METIS_REBUILD_GENESIS_FIXTURES") != "1" {
			t.Fatal("live sources required for acceptance export")
		}
		if err := os.MkdirAll(export, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for h := uint64(1); h <= 100; h++ {
		input := workload(t, producer)
		data, err := producer.Produce(t.Context(), &clock, validator, sequencer, input)
		if err != nil {
			t.Fatalf("produce %d: %v", h, err)
		}
		if err = producer.ImportLive(t.Context(), data, clock.Now()); err != nil {
			t.Fatalf("install %d: %v", h, err)
		}
		raw, witnessBytes, err := producer.Export(h)
		if err != nil || len(witnessBytes) == 0 || !bytes.Equal(raw, data) {
			t.Fatalf("export %d: %v", h, err)
		}
		if h == 1 {
			parent := replica.Head()
			if err = replica.ImportLive(t.Context(), raw, clock.Now()+4); err == nil || err.Error() != "result outside PBTS receipt window" {
				t.Fatalf("late live result: %v", err)
			}
			receipts := rawdb.ReadReceipts(producer.el, producer.head.ExecutionHash, h, producer.CurrentHeader().Time, producer.config)
			if len(receipts) != 4 || receipts[0].Status != 1 || receipts[1].Status != 1 || receipts[2].Status != 1 || receipts[3].Status != 0 {
				t.Fatal("installed receipt statuses")
			}
			var missing consensus.Witness
			if err := rlp.DecodeBytes(witnessBytes, &missing); err != nil {
				t.Fatal(err)
			}
			missing.NativeValues = missing.NativeValues[:1]
			invalid, err := rlp.EncodeToBytes(&missing)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = replica.VerifyWitness(t.Context(), raw, invalid); err == nil || err.Error() != "missing native witness values" {
				t.Fatalf("missing native witness: %v", err)
			}
			if err = rlp.DecodeBytes(witnessBytes, &missing); err != nil {
				t.Fatal(err)
			}
			for node := range missing.EL.State {
				if crypto.Keccak256Hash([]byte(node)) == parent.ExecutionRoot {
					delete(missing.EL.State, node)
					break
				}
			}
			invalid, err = rlp.EncodeToBytes(&missing)
			if err != nil {
				t.Fatal(err)
			}
			var absent *trie.MissingNodeError
			if _, err = replica.VerifyWitness(t.Context(), raw, invalid); !errors.As(err, &absent) || absent.NodeHash != parent.ExecutionRoot {
				t.Fatalf("missing EL witness: %v", err)
			}
			hubHash := replica.frozen.Schedule.RulesAt(replica.CurrentHeader().Time).HubCodeHash
			for _, tc := range []struct {
				name, want string
				remove     func(*consensus.Witness)
			}{
				{"EL parent header", "witness must contain at least one header", func(w *consensus.Witness) { w.EL.Headers = nil }},
				{"native proof bitmap", "missing frontier bitmap", func(w *consensus.Witness) { w.Proof.Bitmap = nil }},
				{"Hub code", fmt.Sprintf("code is not found %x", hubHash[:]), func(w *consensus.Witness) {
					code := string(replica.image.FreshExecutionAccount(replica.frozen.Hub).Code)
					if _, ok := w.EL.Codes[code]; !ok {
						t.Fatal("missing Hub code in positive control")
					}
					delete(w.EL.Codes, code)
				}},
			} {
				if err := rlp.DecodeBytes(witnessBytes, &missing); err != nil {
					t.Fatal(err)
				}
				tc.remove(&missing)
				invalid, err := rlp.EncodeToBytes(&missing)
				if err != nil {
					t.Fatal(err)
				}
				if got, err := replica.VerifyWitness(t.Context(), raw, invalid); err == nil || err.Error() != tc.want || got != (protocol.Head{}) || replica.Head() != parent {
					t.Fatalf("missing %s: head %v, error %v", tc.name, got, err)
				}
			}
			for _, tc := range []struct {
				want   string
				mutate func(*protocol.Record)
			}{
				{"unattributable reveal bytes", func(r *protocol.Record) { r.OriginalInput[0] ^= 1 }},
				{"auction Open differs from frozen parent or active rules", func(r *protocol.Record) { r.Open.Parent.BlockID[0] ^= 1 }},
				{protocol.ResultSigning.String() + ": invalid signature values", func(r *protocol.Record) { r.Signature = bytes.Clone(r.Signature); r.Signature[64] ^= 1 }},
				{"selection differs from winner or deadline", func(r *protocol.Record) { r.Selection.WinningBid[0] ^= 1 }},
				{protocol.ResultSigning.String() + ": invalid signature values", func(r *protocol.Record) { r.Signature, r.Winner.Signature = r.Winner.Signature, r.Signature }},
				{"missing timely delivery judgment", func(r *protocol.Record) { r.OriginalInput = nil }},
			} {
				r, err := protocol.DecodeRecord(raw)
				if err != nil {
					t.Fatal(err)
				}
				tc.mutate(r)
				bad, err := protocol.MarshalSSZ(r)
				if err != nil {
					t.Fatal(err)
				}
				if err = replica.Import(t.Context(), bad); err == nil || err.Error() != tc.want || replica.Head() != parent {
					t.Fatalf("modified replay: head %+v, error %v; want Genesis and %q", replica.Head(), err, tc.want)
				}
			}
		}
		fromWitness, err := replica.VerifyWitness(t.Context(), raw, witnessBytes)
		if err != nil || fromWitness != producer.Head() {
			t.Fatalf("witness height %d: %v", h, err)
		}
		if h == 1 {
			record, err := protocol.DecodeSignedRecord(raw)
			if err != nil {
				t.Fatal(err)
			}
			different := fromWitness
			different.ExecutionRoot[0] ^= 1
			before := replica.Head()
			if err = replica.importRecord(t.Context(), raw, record, matchReplayHead(different)); err == nil || replica.Head() != before {
				t.Fatal("published a head that differs from independent replay", err)
			}
			if pending, err := replica.cl.Has([]byte(storage.PendingRecordKey)); err != nil || pending {
				t.Fatal("prepared mismatched execution for recovery", err)
			}
		}
		if err = replica.Import(t.Context(), raw); err != nil {
			t.Fatalf("replay %d: %v", h, err)
		}
		if replica.Head() != producer.Head() {
			t.Fatalf("head differs at %d", h)
		}
		checkNormalFunds(t, replica, h)
		if export != "" {
			base := filepath.Join(export, new(big.Int).SetUint64(h).String())
			if h == 1 {
				header, err := rlp.EncodeToBytes(producer.CurrentHeader())
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(base+".header.rlp", header, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err = os.WriteFile(base+".ssz", raw, 0600); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(base+".witness.rlp", witnessBytes, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	got, err := json.Marshal(producer.head)
	if err != nil {
		t.Fatal(err)
	}
	if export != "" {
		if err := os.WriteFile(filepath.Join(export, "head.json"), got, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Log(string(got))
	if err := replica.Import(t.Context(), nil); err == nil {
		t.Fatal(errors.New("accepted missing record"))
	}
}

// The single-bid history charges 200 Gwei and awards 1 Gwei while the pool lasts.
func checkNormalFunds(t *testing.T, n *Node, h uint64) {
	t.Helper()
	m := n.native.Members[0]
	if m.ActiveGwei != 21000 || m.BidBalanceGwei != 20000-h*200 || n.native.Custody.RewardPoolGwei != 32-min(h, uint64(32)) {
		t.Fatalf("native funds at %d", h)
	}
	db, err := n.openExecutionState(n.head.ExecutionRoot)
	if err != nil || db.GetBalance(common.Address(n.native.Validator)).CmpUint64(h*200*params.GWei) != 0 {
		t.Fatalf("validator payment H%d: %v", h, err)
	}
}

// Inspect the durable state before OpenNode gets a chance to finish the WAL.
func inspectInstall(t *testing.T, img *genesis.Image, dir, stage string, height uint64, fees *feeHistory) ([]byte, protocol.Head) {
	t.Helper()
	cl, err := pebble.New(filepath.Join(dir, "genesis", "cl"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cl.Close(); err != nil {
			t.Error(err)
		}
	}()
	kv, err := pebble.New(filepath.Join(dir, "genesis", "el"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	el := rawdb.NewDatabase(kv)
	defer func() {
		if err := el.Close(); err != nil {
			t.Error(err)
		}
	}()

	published := stage == "published"
	clReady := stage == "consensus" || published
	for _, row := range []struct {
		key     []byte
		present bool
	}{
		{[]byte(storage.PendingRecordKey), !published}, {storage.ReplayKey(height), clReady}, {storage.SignatureSidecarKey(height), clReady},
		{storage.WitnessKey(height), clReady}, {storage.CommitKey(height), published},
	} {
		if got, err := cl.Has(row.key); err != nil || got != row.present {
			t.Fatalf("stage %s key %x present %v: %v", stage, row.key, got, err)
		}
	}
	var raw []byte
	if published {
		raw, err = storage.ReadSignedRecord(cl, height)
	} else {
		raw, err = cl.Get([]byte(storage.PendingRecordKey))
	}
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	h := r.Header
	headerRoot, err := protocol.HashTreeRoot(&h)
	if err != nil {
		t.Fatal(err)
	}
	id := protocol.DeriveBlockID(protocol.HeaderRoot(headerRoot))
	e, root := r.Open.Parent.E, r.Open.Parent.ExecutionRoot
	if h.Kind == uint8(protocol.Normal) {
		e++
		if published {
			root = rawdb.ReadHeader(el, h.ExecutionHash, e).Root
		} else {
			value, err := cl.Get([]byte(storage.PendingExecutionRootKey))
			if err != nil {
				t.Fatal(err)
			}
			root = common.BytesToHash(value)
		}
	}
	next := protocol.Head{H: h.Height, E: e, Time: h.Time, BlockID: common.Hash(id), ConsensusRoot: h.ConsensusRoot, ExecutionHash: h.ExecutionHash, ExecutionRoot: root}
	if next.H != height {
		t.Fatalf("wrong durable height %d", next.H)
	}
	active := r.Open.Parent
	if published {
		active = next
		marker, err := cl.Get(storage.CommitKey(height))
		if err != nil || !bytes.Equal(marker, next.BlockID[:]) {
			t.Fatalf("published CommitID: %x, %v", marker, err)
		}
	}
	if active.H == 0 {
		if found, err := cl.Has([]byte(storage.CommonHeadKey)); err != nil || found {
			t.Fatal("premature CommonHead", err)
		}
	} else {
		stored, err := cl.Get([]byte(storage.CommonHeadKey))
		var head protocol.Head
		if err != nil || protocol.UnmarshalSSZ(&head, stored) != nil || head != active {
			t.Fatal("wrong durable CommonHead", head, err)
		}
	}
	elHead := next.ExecutionHash
	elBlockReady := stage != "prepare" && stage != "trie"
	if !elBlockReady {
		elHead = r.Open.Parent.ExecutionHash
	}
	if next.E != r.Open.Parent.E {
		state, err := pebble.New(filepath.Join(dir, "genesis", storage.InitialStateDirectory, "kv"), 16, 16, "", true)
		if err != nil {
			t.Fatal(err)
		}
		durable := crypto.Keccak256Hash(rawdb.ReadAccountTrieNode(state, nil))
		if err := state.Close(); err != nil {
			t.Fatal(err)
		}
		want := next.ExecutionRoot
		if stage == "prepare" {
			want = r.Open.Parent.ExecutionRoot
		}
		if durable != want {
			t.Fatalf("%s: durable state %s, want %s", stage, durable, want)
		}
		for _, key := range [][]byte{archivedDAPriceKey(next.ExecutionHash), append([]byte("metis/requests/"), next.ExecutionHash[:]...)} {
			if got, err := cl.Has(key); err != nil || got != clReady {
				t.Fatalf("%s: CL key %q present %v: %v", stage, key, got, err)
			}
		}
		if found, err := cl.Has(storage.VaultFlowKey(next.ExecutionHash)); err != nil || found != clReady {
			t.Fatalf("%s: vault flow present %v: %v", stage, found, err)
		}
		if clReady && fees != nil {
			if fees.hash != next.ExecutionHash {
				t.Fatal("inspected a different execution block from the fee baseline")
			}
			fees.assertIndexes(t, cl)
		}
		for name, present := range map[string]bool{
			"body":        rawdb.HasBody(el, next.ExecutionHash, next.E),
			"receipts":    rawdb.HasReceipts(el, next.ExecutionHash, next.E),
			"access list": rawdb.HasAccessList(el, next.ExecutionHash, next.E),
		} {
			if present != elBlockReady {
				t.Fatalf("%s: EL %s present %v", stage, name, present)
			}
		}
	}
	it := el.NewIterator([]byte("metis/"), nil)
	defer it.Release()
	if it.Next() || it.Error() != nil {
		t.Fatal("unexpected EL Metis row or iterator error", it.Error())
	}
	if rawdb.ReadHeadBlockHash(el) != elHead || rawdb.ReadHeadHeaderHash(el) != elHead {
		t.Fatal("wrong durable execution head")
	}
	return raw, next
}

func TestInterruptedCommit(t *testing.T) {
	t.Parallel()

	const crashExit = 73
	if dir := os.Getenv("METIS_COMMIT_CRASH_DIR"); dir != "" {
		img := testgenesis.Approved(t)
		n, err := OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		validator := validatorSigner(t, filepath.Join(dir, "validator"), 1)
		sequencer := sequencerSigner(t, filepath.Join(dir, "sequencer"), 2)
		target := os.Getenv("METIS_COMMIT_CRASH_STAGE")
		validator.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
			if (stage == "signature" && (p == protocol.SelectionSigning && target == "selected" || p == protocol.OpenSigning && target == "opened")) || (p == protocol.ResultSigning && target == stage) {
				os.Exit(crashExit)
			}
		}
		sequencer.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
			if p == protocol.BidSigning && stage == "signature" && (target == "bid" || target == "bid-intake") {
				os.Exit(crashExit)
			}
		}
		clock := testClock(n.head.Time)
		input := workload(t, n)
		if target == "bid" {
			// Crash the Sequencer after sealing its Bid, before the Validator
			// starts intake. The same Open can still receive the stored bytes.
			a := n.auction()
			o, sig, err := a.SignOpen(t.Context(), &clock, validator, protocol.FirstAttempt)
			if err != nil {
				t.Fatal(err)
			}
			r := protocol.AuctionRecord{Open: o, OpenSignature: sig}
			if err := a.SignBid(t.Context(), &clock, sequencer, &r, 0, input); err != nil {
				t.Fatal(err)
			}
			t.Fatal("Bid signature crash point not reached")
		}
		data, err := n.Produce(t.Context(), &clock, validator, sequencer, input)
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(data)
		if err != nil {
			t.Fatal(err)
		}
		n.afterSync = func(stage string) {
			if stage != target {
				return
			}
			hash := r.Header.ExecutionHash
			requests, err := n.readView().ExecutionRequests(hash)
			if stage == "published" {
				if err != nil || n.CurrentHeader().Hash() != hash {
					t.Fatalf("published execution inaccessible: %v", err)
				}
			} else if err == nil || err.Error() != "execution block outside published history" || requests != nil || n.GetHeaderByHash(hash) != nil {
				t.Fatal("unpublished execution visible at " + stage)
			}
			switch stage {
			case "execution", "consensus", "published":
				txHash := crypto.Keccak256Hash(input.Transactions[0])
				tx, blockHash, e, _ := rawdb.ReadCanonicalTransaction(n.el, txHash)
				if tx == nil || blockHash != hash || e != r.Open.Parent.E+1 || !rawdb.HasReceipts(n.el, hash, e) {
					t.Fatal("hook did not reach the indexed EL transaction and receipts")
				}
				view := n.InstalledView()
				pinned := func() *chainview.View { return view }
				pool, err := txpool.New(pinned, nil)
				if err != nil {
					t.Fatal(err)
				}
				server, err := metisrpc.NewServer(pinned, pool, nil)
				if err != nil {
					t.Fatal(err)
				}
				client := gethrpc.DialInProc(server)
				var blockReceipts []*metisrpc.FeeReceipt
				var txReceipt *metisrpc.FeeReceipt
				blockErr := client.CallContext(t.Context(), &blockReceipts, "eth_getBlockReceipts", gethrpc.BlockNumberOrHashWithHash(hash, true))
				txErr := client.CallContext(t.Context(), &txReceipt, "eth_getTransactionReceipt", txHash)
				client.Close()
				server.Stop()
				if err := pool.Close(); err != nil {
					t.Fatal(err)
				}
				if blockErr != nil || txErr != nil {
					t.Fatalf("%s receipt RPC errors: %v, %v", stage, blockErr, txErr)
				}
				header := rawdb.ReadHeader(n.el, hash, e)
				if header == nil {
					t.Fatal("hook did not reach the installed EL block")
				}
				flows, flowErr := view.VaultFlows(header)
				if stage == "published" {
					if len(blockReceipts) != len(input.Transactions) || blockReceipts[0] == nil || blockReceipts[0].TransactionHash != txHash ||
						txReceipt == nil || txReceipt.TransactionHash != txHash || txReceipt.BlockHash != hash ||
						txReceipt.DAFee == nil || txReceipt.DAFee.ToInt().Sign() <= 0 || flows == nil || flowErr != nil || flows.OperationsVault.DAFeeWei.Sign() <= 0 {
						t.Fatalf("published fee history inaccessible: %v", flowErr)
					}
				} else if blockReceipts != nil || txReceipt != nil || flows != nil || flowErr == nil || flowErr.Error() != "unpublished execution block" {
					t.Fatalf("%s exposed unpublished receipt or vault flow", stage)
				}
			}
			os.Exit(crashExit)
		}
		if _, err = n.ReplaySigned(t.Context(), storage.SignedReplay{Record: data}, nil, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		t.Fatal("crash point not reached")
	}
	img := testgenesis.Approved(t)
	baseline := installed(t, t.TempDir(), img)
	defer func() {
		if err := baseline.Close(); err != nil {
			t.Error(err)
		}
	}()
	parent := installed(t, t.TempDir(), img)
	t.Cleanup(func() {
		if err := parent.Close(); err != nil {
			t.Error(err)
		}
	})
	validator := validatorSigner(t, t.TempDir(), 1)
	defer func() {
		if err := validator.Close(); err != nil {
			t.Error(err)
		}
	}()
	sequencer := sequencerSigner(t, t.TempDir(), 2)
	defer func() {
		if err := sequencer.Close(); err != nil {
			t.Error(err)
		}
	}()
	clock := testClock(baseline.head.Time)
	want, err := baseline.Produce(t.Context(), &clock, validator, sequencer, workload(t, baseline))
	if err != nil {
		t.Fatal(err)
	}
	if err = baseline.Import(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	wantHead := baseline.Head()
	fees := captureFeeHistory(t, baseline, baseline.CurrentHeader())
	fees.assertTxLookup(t, baseline, true)
	// A signed CL record alone cannot publish a partially installed EL.
	for _, tc := range []struct {
		name   string
		damage func(*Node, protocol.Head)
	}{
		{"canonical", func(n *Node, h protocol.Head) { rawdb.WriteCanonicalHash(n.el, n.head.ExecutionHash, h.E) }},
		{"body", func(n *Node, h protocol.Head) { rawdb.DeleteBody(n.el, h.ExecutionHash, h.E) }},
		{"receipts", func(n *Node, h protocol.Head) { rawdb.DeleteReceipts(n.el, h.ExecutionHash, h.E) }},
		{"access-list", func(n *Node, h protocol.Head) { rawdb.DeleteAccessList(n.el, h.ExecutionHash, h.E) }},
		{"tip", func(n *Node, h protocol.Head) { rawdb.WriteHeadBlockHash(n.el, n.head.ExecutionHash) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			n := installed(t, dir, img)
			before := n.Head()
			n.afterSync = func(stage string) {
				if stage == "consensus" {
					tc.damage(n, wantHead)
				}
			}
			if err := n.Import(t.Context(), want); err == nil || n.Head() != before {
				t.Fatal("published incomplete EL", err)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			n, err := OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := n.Close(); err != nil {
					t.Error(err)
				}
			})
			if n.Head() != wantHead {
				t.Fatal("WAL did not restore the signed successor")
			}
		})
	}
	for _, stage := range []string{"opened", "bid", "bid-intake", "selected", "intent", "signed", "signature", "prepare", "trie", "execution", "consensus", "published"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := img.Install(dir); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInterruptedCommit$")
			cmd.Env = append(os.Environ(), "METIS_COMMIT_CRASH_DIR="+dir, "METIS_COMMIT_CRASH_STAGE="+stage)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != crashExit {
				t.Fatalf("crash %v: %s", err, output)
			}
			installationStage := false
			switch stage {
			case "prepare", "trie", "execution", "consensus", "published":
				installationStage = true
				raw, head := inspectInstall(t, img, dir, stage, 1, &fees)
				if !bytes.Equal(raw, want) || head != wantHead {
					t.Fatal("different durable result")
				}
			default:
				reader, err := pebble.New(filepath.Join(dir, "genesis", "cl"), 16, 16, "", true)
				if err != nil {
					t.Fatal(err)
				}
				published, err := reader.Has([]byte(storage.CommonHeadKey))
				if err = errors.Join(err, reader.Close()); err != nil || published {
					t.Fatal("head visible before installation", err)
				}
			}
			n, err := OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := n.Close(); err != nil {
					t.Error(err)
				}
			}()
			// Only a pending record publishes a new height in the restarted process.
			if advanced := !n.History().LastAdvance().IsZero(); advanced != (installationStage && stage != "published") {
				t.Fatalf("restart after %s reported advance=%t", stage, advanced)
			}
			if installationStage {
				if n.Head() != wantHead {
					t.Fatal("OpenNode did not restore the installed result before signer recovery")
				}
				if pending, err := storage.PendingRecord(n.cl); err != nil || pending != nil {
					t.Fatal("OpenNode did not clear the WAL before reimport", err)
				}
			} else {
				if n.head.H != 0 {
					t.Fatal("signing interruption unexpectedly installed a result")
				}
				s := validatorSigner(t, filepath.Join(dir, "validator"), 1)
				defer func() {
					if err := s.Close(); err != nil {
						t.Error(err)
					}
				}()
				// A deterministic re-sign would give identical bytes. Observe the
				// signing boundary as well to prove reuse of durable responses.
				s.OnSigningStage = func(p protocol.SigningPurpose, event string) {
					if event == "signed" && (p == protocol.OpenSigning || p == protocol.SelectionSigning && stage == "selected" || p == protocol.ResultSigning && stage == "signature") {
						t.Fatalf("signed %s again after %s", p.String(), stage)
					}
				}
				var sealed []byte
				if stage == "opened" || stage == "bid" || stage == "bid-intake" || stage == "selected" {
					seq := sequencerSigner(t, filepath.Join(dir, "sequencer"), 2)
					defer func() {
						if err := seq.Close(); err != nil {
							t.Error(err)
						}
					}()
					resumed := testClock(n.head.Time)
					input := workload(t, n)
					if stage == "selected" {
						resumed += testClock(consensus.BidWindowSeconds)
						input = protocol.Quote{}
					}
					if stage == "bid" || stage == "bid-intake" {
						input.Transactions = nil
						seq.OnSigningStage = func(p protocol.SigningPurpose, event string) {
							if p == protocol.BidSigning && event == "signed" {
								t.Fatal("re-signed stored Bid")
							}
						}
					}
					sealed, err = n.Produce(t.Context(), &resumed, s, seq, input)
				} else {
					sealed, err = n.RecoverResult(t.Context(), s)
				}
				if stage == "bid-intake" {
					// Both roles crashed during collection. A durable Sequencer
					// response cannot establish a complete Validator receipt set.
					if !errors.Is(err, rolesigner.ErrAttemptClosed) || len(sealed) != 0 || n.Halted() || n.Head().H != 0 {
						t.Fatal("interrupted intake did not close safely", err)
					}
					if attempt, err := s.ActiveAttempt(1, protocol.FirstAttempt); err != nil || attempt != 2 {
						t.Fatal("wrong successor attempt", attempt, err)
					}
					if body, _, err := s.Intent(1, protocol.SelectionSigning); err != nil || body != nil {
						t.Fatal("reserved Selection from interrupted intake", err)
					}
					return
				}
				if err != nil || !bytes.Equal(sealed, want) {
					t.Fatalf("recovered different signed result: %v", err)
				}
				r, err := protocol.DecodeRecord(sealed)
				if err != nil {
					t.Fatal(err)
				}
				_, materials, err := s.Intent(1, protocol.ResultSigning)
				if err != nil {
					t.Fatal(err)
				}
				var intent protocol.ResultMaterials
				if err := protocol.UnmarshalSSZ(&intent, materials); err != nil {
					t.Fatal(err)
				}
				if sig, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(&intent.Record), intent.Recovery.RecoveryRound); err != nil || !bytes.Equal(sig, r.Signature) {
					t.Fatalf("retransmit original signature: %v", err)
				}
				conflict := intent.Record
				conflict.Header.Time++
				if _, err = s.SignResult(t.Context(), protocol.SnapshotSignedRecord(&conflict), intent.Recovery.RecoveryRound); err == nil || err.Error() != "conflicting durable signing intent" {
					t.Fatalf("second result for same height: %v", err)
				}
				if err = n.Import(t.Context(), sealed); err != nil {
					t.Fatal(err)
				}
			}
			if n.Head() != wantHead {
				t.Fatal("wrong common head after recovery")
			}
			checkNormalFunds(t, n, 1)
			fees.assertBlock(t, n)
			fees.assertTxLookup(t, n, true)
			if err = n.Import(t.Context(), want); err != nil {
				t.Fatal(err)
			}
			checkNormalFunds(t, n, 1)
			fees.assertBlock(t, n)
			fees.assertTxLookup(t, n, true)
			if pending, err := n.cl.Has([]byte(storage.PendingRecordKey)); err != nil || pending {
				t.Fatal("WAL not cleared", err)
			}
			raw, w, err := n.Export(1)
			if n.Head() != wantHead || err != nil || !bytes.Equal(raw, want) {
				t.Fatalf("recovered head/record mismatch: %v", err)
			}
			parent.runtime.coordinator.Lock()
			defer parent.runtime.coordinator.Unlock()
			if got, err := parent.VerifyWitness(t.Context(), raw, w); err != nil || got != wantHead {
				t.Fatalf("recovered witness: head %v, error %v", got, err)
			}
		})
	}
}

func TestSigningDeadline(t *testing.T) {
	image := testgenesis.Approved(t)
	for _, tc := range []struct {
		name                string
		purpose             protocol.SigningPurpose
		window, expirations uint64
	}{
		{"bid", protocol.BidSigning, consensus.BidWindowSeconds, 1},
		{"repeated bid expiry", protocol.BidSigning, consensus.BidWindowSeconds, 2},
		{"selection", protocol.SelectionSigning, consensus.BidWindowSeconds + consensus.SelectionWindowSeconds, 1},
		{"repeated selection expiry", protocol.SelectionSigning, consensus.BidWindowSeconds + consensus.SelectionWindowSeconds, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Each case ends with a signed, uninstalled Result. Keep the
			// observed Selection with the signer journals that produced it.
			n := installed(t, t.TempDir(), image)
			defer func() {
				if err := n.Close(); err != nil {
					t.Error(err)
				}
			}()
			validator := validatorSigner(t, t.TempDir(), 1)
			defer func() {
				if err := validator.Close(); err != nil {
					t.Error(err)
				}
			}()
			sequencer := sequencerSigner(t, t.TempDir(), 2)
			defer func() {
				if err := sequencer.Close(); err != nil {
					t.Error(err)
				}
			}()
			role := validator
			if tc.purpose == protocol.BidSigning {
				role = sequencer
			}
			clock := testClock(n.head.Time)
			var late testClock
			intentSaved, signed := false, false
			role.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == tc.purpose {
					switch stage {
					case "intent":
						clock = late
						intentSaved = true
					case "signed":
						signed = true
					}
				}
			}
			for attempt := range tc.expirations {
				intentSaved = false
				late = clock + testClock(tc.window) + 1
				_, err := n.Produce(t.Context(), &clock, validator, sequencer, workload(t, n))
				if !errors.Is(err, rolesigner.ErrAttemptClosed) || !intentSaved || signed {
					t.Fatalf("expired attempt %d: intent=%t signed=%t err=%v", attempt+1, intentSaved, signed, err)
				}
			}
			role.OnSigningStage = nil
			raw, err := n.Produce(t.Context(), &clock, validator, sequencer, workload(t, n))
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(raw)
			if err != nil || r.Open.Attempt != tc.expirations+1 {
				t.Fatal("did not recover with a new attempt", err)
			}
		})
	}
}

func TestBlockHashWitness(t *testing.T) {
	t.Parallel()

	image := testgenesis.Approved(t)
	n := installed(t, t.TempDir(), image)
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	replica := installed(t, t.TempDir(), image)
	defer func() {
		if err := replica.Close(); err != nil {
			t.Error(err)
		}
	}()
	validator := validatorSigner(t, t.TempDir(), 1)
	defer func() {
		if err := validator.Close(); err != nil {
			t.Error(err)
		}
	}()
	sequencer := sequencerSigner(t, t.TempDir(), 2)
	defer func() {
		if err := sequencer.Close(); err != nil {
			t.Error(err)
		}
	}()
	clock := testClock(n.head.Time)
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	history := requestHistory{t: t, n: n}
	defer history.vector()
	input := protocol.Quote{BidGwei: n.native.MaxBid}
	for h := uint64(1); h <= 4; h++ {
		if h >= 3 {
			// Store BLOCKHASH(0) in slot zero and ISZERO(BLOCKHASH(NUMBER)) in slot one.
			init := common.FromHex("0x5f405f5543401560015500")
			if h == 4 {
				// A missing read must still be rejected when the contract discards the value.
				init = common.FromHex("0x5f405000")
			}
			tx, err := types.SignNewTx(key, types.LatestSigner(n.config), &types.DynamicFeeTx{
				ChainID: n.config.ChainID, Nonce: h - 3, GasTipCap: big.NewInt(3), GasFeeCap: big.NewInt(2_000_000_000), Gas: 5_000_000, Data: init,
			})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := tx.MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			input.Transactions = [][]byte{raw}
		}
		record, err := n.Produce(t.Context(), &clock, validator, sequencer, input)
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Import(t.Context(), record); err != nil {
			t.Fatal(err)
		}
		_, original, err := n.Export(h)
		if err != nil {
			t.Fatal(err)
		}
		if result, err := replica.VerifyWitness(t.Context(), record, original); err != nil || result != n.Head() {
			t.Fatalf("complete witness at %d: %v", h, err)
		}
		archive, err := n.ExportArchive(t.Context(), h)
		if err != nil {
			t.Fatal(err)
		}
		history.steps = append(history.steps, requestStep{Record: record, Witness: original, Header: archive.Header, AccessList: archive.BAL, Withdrawals: types.Withdrawals{}})
		if h == 2 {
			// No transaction reads Genesis here. Recommit the complete header chain
			// so only the ancestor's nonzero mix invalidates the witness headers.
			var bad consensus.Witness
			if err := rlp.DecodeBytes(original, &bad); err != nil {
				t.Fatal(err)
			}
			ancestor := replica.GetHeaderByNumber(0)
			ancestor.MixDigest[0] = 1
			tip := bad.EL.Headers[0]
			tip.ParentHash = ancestor.Hash()
			bad.EL.Headers = []*types.Header{tip, ancestor}
			bad.Parent.ExecutionHash = tip.Hash()
			raw, err := rlp.EncodeToBytes(&bad)
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeSignedRecord(record)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := replica.replayWitness(t.Context(), &r, raw, bad.Parent, replica.source, replica.frozen, replica.source.parent); err == nil || err.Error() != "witness header chain mismatch" {
				t.Fatalf("nonzero mix on unused ancestor: %v", err)
			}
		}
		if h == 3 {
			st, err := elstate.New(n.head.ExecutionRoot, n.db)
			if err != nil {
				t.Fatal(err)
			}
			address := crypto.CreateAddress(crypto.PubkeyToAddress(key.PublicKey), 0)
			one := common.BigToHash(big.NewInt(1))
			if st.GetState(address, common.Hash{}) != image.Commitments.ExecutionBlockHash || st.GetState(address, one) != one {
				t.Fatal("incorrect BLOCKHASH results for genesis or current block")
			}
		}
		if h == 4 {
			var incomplete consensus.Witness
			if err := rlp.DecodeBytes(original, &incomplete); err != nil {
				t.Fatal(err)
			}
			incomplete.EL.Headers = incomplete.EL.Headers[:1]
			raw, err := rlp.EncodeToBytes(&incomplete)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := replica.VerifyWitness(t.Context(), record, raw); err == nil || err.Error() != "missing BLOCKHASH ancestor in execution witness" {
				t.Fatalf("missing BLOCKHASH ancestry: %v", err)
			}
		}
		if err := replica.Import(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
}

type signerFixture struct {
	key    *ecdsa.PrivateKey
	source rolesigner.FinalizedSource
}

func (f *signerFixture) Confirm(ctx context.Context, a l1source.Anchor) error {
	return f.source.Confirm(ctx, a)
}

var signerFixtures sync.Map

func fixtureAddress(s *rolesigner.Signer) common.Address {
	return crypto.PubkeyToAddress(fixtureFor(s).key.PublicKey)
}
func fixtureFor(s *rolesigner.Signer) *signerFixture {
	value, _ := signerFixtures.Load(s)
	return value.(*signerFixture)
}
