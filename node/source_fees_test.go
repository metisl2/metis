package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rlp"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

type sourceFeeVector struct {
	Record, Witness, Header, BAL hexutil.Bytes
	UpdateInputs, NextInputs     hexutil.Bytes
	UpdateHead, NextHead         protocol.Head
	TotalFees                    [2]hexutil.Uint64
}

func assertSingleTxReceipts(t *testing.T, client *gethrpc.Client, want *metisrpc.FeeReceipt, phase string) {
	t.Helper()
	var tx *metisrpc.FeeReceipt
	if err := client.CallContext(t.Context(), &tx, "eth_getTransactionReceipt", want.TransactionHash); err != nil || !reflect.DeepEqual(tx, want) {
		t.Fatalf("%s transaction receipt: %+v, %v", phase, tx, err)
	}
	ref := gethrpc.BlockNumberOrHashWithHash(want.BlockHash, true)
	var block []*metisrpc.FeeReceipt
	if err := client.CallContext(t.Context(), &block, "eth_getBlockReceipts", ref); err != nil || !reflect.DeepEqual(block, []*metisrpc.FeeReceipt{want}) {
		t.Fatalf("%s block receipts: %+v, %v", phase, block, err)
	}
}

func assertReceiptRPCError(t *testing.T, client *gethrpc.Client, receipt *metisrpc.FeeReceipt, code int, message string) {
	t.Helper()
	for _, call := range []struct {
		method string
		arg    common.Hash
	}{
		{"eth_getTransactionReceipt", receipt.TransactionHash},
		{"eth_getBlockReceipts", receipt.BlockHash},
	} {
		var got json.RawMessage
		err := client.CallContext(t.Context(), &got, call.method, call.arg)
		rpcErr, ok := errors.AsType[gethrpc.Error](err)
		if !ok || rpcErr.ErrorCode() != code || err.Error() != message {
			t.Fatalf("%s returned %s, %v, want %d %q", call.method, got, err, code, message)
		}
	}
}

func checkReceiptCommitment(t *testing.T, n *Node, client *gethrpc.Client, head protocol.Head, want *metisrpc.FeeReceipt) {
	t.Helper()
	priceKey := archivedDAPriceKey(want.BlockHash)
	price, err := n.cl.Get(priceKey)
	if err != nil {
		t.Fatal(err)
	}
	key := storage.CommitKey(head.H)
	id, err := n.cl.Get(key)
	if err != nil || !bytes.Equal(id, head.BlockID[:]) {
		t.Fatal("unexpected installed commitment", err)
	}
	t.Cleanup(func() {
		if err := errors.Join(n.cl.Put(key, id), n.cl.Put(priceKey, price)); err != nil {
			t.Error(err)
		}
	})
	if err := errors.Join(n.cl.Delete(priceKey), n.cl.Delete(key)); err != nil {
		t.Fatal(err)
	}
	if head == n.Head() {
		assertSingleTxReceipts(t, client, want, "pinned CommonHead without CommitKey")
		return
	}
	assertReceiptRPCError(t, client, want, -32001, "historical DA price unavailable")
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"short", id[1:]},
		// Truncating to the last 32 bytes would silently accept this row.
		{"long_with_correct_suffix", append([]byte{0xff}, id...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := n.cl.Put(key, tc.raw); err != nil {
				t.Fatal(err)
			}
			assertReceiptRPCError(t, client, want, -32000, "invalid installed BlockID length")
		})
	}
}

func TestSourceUpdateFees(t *testing.T) {
	t.Parallel()

	const (
		vectorPath     = "../spec/testvectors/source-update-fees.json"
		export         = "METIS_SOURCE_FEES_EXPORT"
		units          = 174
		firstFeeHeight = 4
	)
	dir := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, dir)
	signedDir := t.TempDir()
	signed := installed(t, signedDir, image)
	unsigned := installed(t, t.TempDir(), image)
	t.Cleanup(func() { _ = signed.Close(); _ = unsigned.Close() })

	var vector sourceFeeVector
	output := os.Getenv(export)
	if output == "" {
		file, err := os.Open(vectorPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = file.Close() }()
		if err := json.NewDecoder(file).Decode(&vector); err != nil {
			t.Fatal(err)
		}
	}

	pool, err := txpool.New(signed.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	server, err := metisrpc.NewServer(signed.InstalledView, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	client := gethrpc.DialInProc(server)
	t.Cleanup(client.Close)

	vault := func(n *Node) uint64 {
		t.Helper()
		state, err := n.openExecutionState(n.head.ExecutionRoot)
		if err != nil {
			t.Fatal(err)
		}
		return state.GetBalance(n.frozen.OperationsVault).Uint64()
	}
	// Base fees 35,497,794 and 13,939,841 with blob base fee 1 give ceil(1 + base/1000).
	cases := [...]struct {
		parentAnchor uint64
		publishes    bool
		price, fee   uint64
		inputs       *hexutil.Bytes
		head         *protocol.Head
		txHash       common.Hash
	}{
		{25, true, 35_499, 6_176_826, &vector.UpdateInputs, &vector.UpdateHead, common.Hash{}},
		{32, false, 13_941, 2_425_734, &vector.NextInputs, &vector.NextHead, common.Hash{}},
	}
	facts := l1source.ArchivedFacts{image.Anchor().Finality: image.Anchor()}
	for height := uint64(1); height <= 5; height++ {
		path := filepath.Join(dir, strconv.FormatUint(height, 10))
		if height <= 2 {
			history, err := jsonfile.Read[l1source.History](path + ".history.json")
			if err != nil {
				t.Fatal(err)
			}
			anchor, err := l1source.Authenticate(image.SourceAuthority(), history.Evidence)
			if err != nil {
				t.Fatal(err)
			}
			facts[anchor.Finality] = anchor
			for _, n := range []*Node{signed, unsigned} {
				if err := n.StageHistory(&history); err != nil {
					t.Fatal(err)
				}
			}
		}
		before := vault(signed)
		var raw []byte
		switch {
		case height < 5:
			raw, err = os.ReadFile(path + ".ssz")
		case output == "":
			raw = vector.Record
		default:
			validator := validatorSigner(t, t.TempDir(), 1)
			sequencer := sequencerSigner(t, t.TempDir(), 3)
			t.Cleanup(func() { _ = validator.Close(); _ = sequencer.Close() })
			fixtureFor(validator).source, fixtureFor(sequencer).source = facts, facts
			clock := testClock(signed.head.Time + 1)
			raw, err = signed.Produce(t.Context(), &clock, validator, sequencer, protocol.Quote{
				BidGwei:      50,
				Transactions: [][]byte{originReader(t, signed, sequencer, 2)},
			})
		}
		if err != nil {
			t.Fatal(err)
		}
		record, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := record.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		wire, err := protocol.MarshalSSZ(&inputs)
		if err != nil {
			t.Fatal(err)
		}
		if height >= firstFeeHeight {
			check := &cases[height-firstFeeHeight]
			publishes := record.Open.PublicationPlan != signed.source.parentRoot
			if inputs.DAGasPrice != check.price || signed.source.parent.Number != check.parentAnchor || publishes != check.publishes {
				t.Fatalf("H%d has unexpected parent or publication plan", height)
			}
			if output != "" {
				*check.inputs = wire
			}
			if !bytes.Equal(wire, *check.inputs) {
				t.Fatalf("H%d unsigned record differs from shared vector", height)
			}
		}
		if err := signed.Import(t.Context(), raw); err != nil {
			t.Fatalf("signed H%d: %v", height, err)
		}
		var decoded protocol.ReplayRecord
		if height >= firstFeeHeight {
			schedule := image.Schedule
			manifest, blobs, err := da.BuildBatch([][]byte{raw}, schedule, unsigned.source.parentRoot, signed.SourceInput)
			if err != nil {
				t.Fatal(err)
			}
			recovered, err := da.RecoverBatch(manifest, blobs, schedule, unsigned.source.parentRoot)
			if err != nil || len(recovered) != 1 {
				t.Fatalf("H%d DA recovery: %d records, %v", height, len(recovered), err)
			}
			decoded = recovered[0]
		} else if err := protocol.UnmarshalSSZ(&decoded, wire); err != nil {
			t.Fatal(err)
		}
		if err := unsigned.ApplyAcceptedReplay(t.Context(), &decoded); err != nil {
			t.Fatalf("unsigned H%d: %v", height, err)
		}
		if signed.head != unsigned.head || vault(signed) != vault(unsigned) {
			t.Fatalf("signed and unsigned replay differ at H%d", height)
		}
		if height < firstFeeHeight {
			continue
		}
		check := &cases[height-firstFeeHeight]
		if output != "" {
			*check.head = signed.head
		}
		if signed.head != *check.head || signed.source.parent.Number != 32 || vault(signed)-before != check.fee {
			t.Fatalf("H%d head, installed source or vault credit differs from the vector", height)
		}
		block := signed.ExecutionChain().GetBlock(signed.head.ExecutionHash, signed.head.E)
		if block == nil || len(block.Transactions()) != 1 {
			t.Fatalf("H%d must execute exactly one fee-paying transaction", height)
		}
		check.txHash = block.Transactions()[0].Hash()

		view := signed.InstalledView()
		trace, err := view.ReplayTransactions(t.Context(), block.Header(), new(uint64(1)), nil)
		if err != nil || trace.GetBalance(signed.frozen.OperationsVault).Uint64() != before+check.fee {
			t.Fatalf("H%d historical execution used the wrong DA price: %v", height, err)
		}
	}

	for i, check := range cases {
		height := i + firstFeeHeight
		var receipt *metisrpc.FeeReceipt
		if err := client.CallContext(t.Context(), &receipt, "eth_getTransactionReceipt", check.txHash); err != nil {
			t.Fatal(err)
		}
		recovered, err := metisrpc.ReadReceipt(t.Context(), unsigned.ExecutionChain(), check.txHash)
		if err != nil || !reflect.DeepEqual(recovered, receipt) {
			t.Fatalf("H%d unsigned recovery receipt differs from signed RPC: %v", height, err)
		}
		fee := new(big.Int).SetUint64(check.fee)
		if receipt == nil || receipt.Status != 1 || uint64(receipt.DAGasUsed) != units || uint64(receipt.DAGasPrice) != check.price ||
			receipt.DAFee == nil || receipt.DAFee.ToInt().Cmp(fee) != 0 || receipt.TotalNetworkFee == nil || receipt.EffectiveGasPrice == nil {
			t.Fatalf("H%d RPC DA fee differs: %+v", height, receipt)
		}
		execution := new(big.Int).Mul(receipt.EffectiveGasPrice.ToInt(), new(big.Int).SetUint64(uint64(receipt.GasUsed)))
		if receipt.TotalNetworkFee.ToInt().Cmp(execution.Add(execution, fee)) != 0 {
			t.Fatalf("H%d RPC total network fee differs", height)
		}
		if output != "" {
			vector.TotalFees[i] = hexutil.Uint64(execution.Uint64())
		}
		if execution.Cmp(new(big.Int).SetUint64(uint64(vector.TotalFees[i]))) != 0 {
			t.Fatalf("H%d total network fee differs from the shared vector", height)
		}
		t.Run("receipt_commitment/H"+strconv.Itoa(height), func(t *testing.T) {
			checkReceiptCommitment(t, signed, client, *check.head, receipt)
		})
	}

	if output != "" {
		vector.Record, vector.Witness, err = signed.Export(5)
		if err != nil {
			t.Fatal(err)
		}
		vector.Header, err = rlp.EncodeToBytes(signed.CurrentHeader())
		if err != nil {
			t.Fatal(err)
		}
		archive, err := signed.ExportArchive(t.Context(), 5)
		if err != nil {
			t.Fatal(err)
		}
		vector.BAL = archive.BAL
		data, err := json.MarshalIndent(vector, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(output, append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("historical_fee_rpc", func(t *testing.T) {
		check := cases[0]
		key := archivedDAPriceKey(check.head.ExecutionHash)
		price, err := signed.cl.Get(key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := signed.cl.Put(key, price); err != nil {
				t.Error(err)
			}
		})
		var want *metisrpc.FeeReceipt
		if err := client.CallContext(t.Context(), &want, "eth_getTransactionReceipt", check.txHash); err != nil || want == nil ||
			want.TransactionHash != check.txHash || want.BlockHash != check.head.ExecutionHash {
			t.Fatal("invalid baseline RPC receipt", err)
		}
		for _, tc := range []struct {
			name string
			edit func() error
		}{
			{"missing", func() error { return signed.cl.Delete(key) }},
			{"short", func() error { return signed.cl.Put(key, []byte{1}) }},
			{"long", func() error { return signed.cl.Put(key, make([]byte, 9)) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if err := tc.edit(); err != nil {
					t.Fatal(err)
				}
				assertSingleTxReceipts(t, client, want, "authenticated fallback")
				replayKey := storage.ReplayKey(check.head.H)
				original, err := signed.cl.Get(replayKey)
				if err != nil {
					t.Fatal(err)
				}
				if err := signed.cl.Delete(replayKey); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := signed.cl.Put(replayKey, original); err != nil {
						t.Error(err)
					}
				})
				assertReceiptRPCError(t, client, want, -32001, "historical DA price unavailable")
				if err := signed.cl.Put(key, price); err != nil {
					t.Fatal(err)
				}
				assertSingleTxReceipts(t, client, want, "restored index")
			})
		}
		var unknown json.RawMessage
		if err := client.CallContext(t.Context(), &unknown, "eth_getTransactionReceipt", common.Hash{}); err != nil || string(unknown) != "null" {
			t.Fatalf("unknown transaction receipt: %s, %v", unknown, err)
		}
	})

	t.Run("witness_pruning", func(t *testing.T) {
		history := make([]feeHistory, 0, len(cases))
		for _, check := range cases {
			history = append(history, captureFeeHistory(t, signed, signed.GetHeaderByNumber(check.head.E)))
			if witness, err := storage.ReadWitness(t.Context(), signed.cl, check.head.H); err != nil || len(witness) == 0 {
				t.Fatalf("missing pre-prune witness H%d: %v", check.head.H, err)
			}
		}
		if err := signed.PruneWitnesses(cases[0].head.H, cases[len(cases)-1].head.H); err != nil {
			t.Fatal(err)
		}
		checkPruned := func() {
			t.Helper()
			for i, check := range cases {
				rows := signed.cl.NewIterator(storage.WitnessKey(check.head.H), nil)
				present, err := rows.Next(), rows.Error()
				rows.Release()
				if present || err != nil {
					t.Fatalf("H%d witness rows remain after pruning: present %v, %v", check.head.H, present, err)
				}
				history[i].assertBlock(t, signed)
				history[i].assertTxLookup(t, signed, true)
			}
		}
		checkPruned()
		if err := signed.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := OpenNode(signedDir, image)
		if err != nil {
			t.Fatal(err)
		}
		signed = reopened
		checkPruned()
	})
}
