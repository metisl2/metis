package node

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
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
	"github.com/metisl2/metis/txpool"
)

type sourceFeeVector struct {
	Record, Witness, Header, BAL hexutil.Bytes
	UpdateInputs, NextInputs     hexutil.Bytes
	UpdateHead, NextHead         protocol.Head
	TotalFees                    [2]hexutil.Uint64
}

func TestSourceUpdateFees(t *testing.T) {
	t.Parallel()

	const (
		vectorPath     = "../spec/testvectors/source-update-fees.json.gz"
		export         = "METIS_SOURCE_FEES_EXPORT"
		units          = 174
		firstFeeHeight = 4
	)
	dir := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, dir)
	signed := installed(t, t.TempDir(), image)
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
		zipped, err := gzip.NewReader(file)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = zipped.Close() }()
		if err := json.NewDecoder(zipped).Decode(&vector); err != nil {
			t.Fatal(err)
		}
	}

	pool, err := txpool.New(signed.InstalledView, common.Address{})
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
		return state.GetBalance(n.frozen.DAVault).Uint64()
	}
	cases := [...]struct {
		parentAnchor uint64
		publishes    bool
		price, fee   uint64
		inputs       *hexutil.Bytes
		head         *protocol.Head
		txHash       common.Hash
	}{
		{63, true, 224, 38_976, &vector.UpdateInputs, &vector.UpdateHead, common.Hash{}},
		{95, false, 5, 870, &vector.NextInputs, &vector.NextHead, common.Hash{}},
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
			raw, err = signed.Produce(t.Context(), &clock, validator, sequencer, protocol.Input{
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
			if signed.source.parent.Number != check.parentAnchor || publishes != check.publishes {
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
			domain := protocol.BlockIDDomain(image.ConsensusProfile().BlockDomain)
			manifest, blobs, err := da.BuildBatch([][]byte{raw}, domain)
			if err != nil {
				t.Fatal(err)
			}
			recovered, err := da.RecoverBatch(manifest, blobs, domain)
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
		if signed.head != *check.head || signed.source.parent.Number != 95 || vault(signed)-before != check.fee {
			t.Fatalf("H%d head, installed source or vault credit differs from the vector", height)
		}
		block := signed.ExecutionChain().GetBlock(signed.head.ExecutionHash, signed.head.E)
		if block == nil || len(block.Transactions()) != 1 {
			t.Fatalf("H%d must execute exactly one fee-paying transaction", height)
		}
		check.txHash = block.Transactions()[0].Hash()

		view := signed.InstalledView()
		trace, err := view.ReplayTransactions(t.Context(), block.Header(), new(uint64(1)), nil)
		if err != nil || trace.GetBalance(signed.frozen.DAVault).Uint64() != before+check.fee {
			t.Fatalf("H%d historical execution used the wrong DA price: %v", height, err)
		}
	}

	for i, check := range cases {
		height := i + firstFeeHeight
		var receipt *metisrpc.FeeReceipt
		if err := client.CallContext(t.Context(), &receipt, "eth_getTransactionReceipt", check.txHash); err != nil {
			t.Fatal(err)
		}
		recovered, err := metisrpc.ReadReceipt(unsigned.ExecutionChain(), check.txHash)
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
		archive, err := signed.ExportArchive(5)
		if err != nil {
			t.Fatal(err)
		}
		vector.BAL = archive.BAL
		var packed bytes.Buffer
		zipped := gzip.NewWriter(&packed)
		if err := json.NewEncoder(zipped).Encode(vector); err != nil {
			t.Fatal(err)
		}
		if err := zipped.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(output, packed.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
