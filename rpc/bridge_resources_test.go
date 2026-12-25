package rpc_test

import (
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

// Match the signed candidate and the Amsterdam block access list to each
// priced receipt export from TestBridgeLiveStep. Run alongside signed replay,
// which authenticates the chain of records and reproduces the EVM execution.
func TestBridgeResourceArchive(t *testing.T) {
	work := os.Getenv("METIS_BRIDGE_RUN")
	if work == "" {
		t.Skip("requires a bridge lifecycle archive")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) []byte { t.Helper(); b, err := os.ReadFile(name); check(err); return b }
	headers, err := filepath.Glob(filepath.Join(work, "history", "*.header.rlp"))
	check(err)
	blocks := make(map[common.Hash]string)
	for _, path := range headers {
		var header types.Header
		check(rlp.DecodeBytes(read(path), &header))
		blocks[header.Hash()] = strings.TrimSuffix(path, ".header.rlp")
	}
	exports, err := filepath.Glob(filepath.Join(work, "*.receipts.json"))
	check(err)
	if len(exports) == 0 {
		t.Fatal("missing priced receipt archives")
	}
	for _, file := range exports {
		priced, err := jsonfile.Read[[]execution.TransactionReceipt](file)
		check(err)
		if len(priced) == 0 || priced[0].Receipt == nil {
			t.Fatal("empty receipt archive", file)
		}
		base, ok := blocks[priced[0].Receipt.BlockHash]
		if !ok {
			t.Fatal("missing block for", file)
		}
		var header types.Header
		check(rlp.DecodeBytes(read(base+".header.rlp"), &header))
		record, err := protocol.DecodeRecord(read(base + ".ssz"))
		check(err)
		var input protocol.CandidateInput
		check(protocol.UnmarshalSSZ(&input, record.OriginalInput))
		if record.Header.ExecutionHash != header.Hash() || len(input.Transactions) != len(priced) {
			t.Fatal("signed record differs", file)
		}
		raw := read(base + ".bal.rlp")
		if header.BlockAccessListHash == nil || *header.BlockAccessListHash != crypto.Keccak256Hash(raw) {
			t.Fatal("access list differs", file)
		}
		var access bal.BlockAccessList
		check(rlp.DecodeBytes(raw, &access))
		reads, writes := 0, 0
		for _, a := range access {
			reads += len(a.StorageReads)
			writes += len(a.StorageChanges)
		}
		t.Logf("%s H=%s E=%s block=%s accounts=%d readOnlySlots=%d changedSlots=%d BAL=%d witness=%d", filepath.Base(file), filepath.Base(base), header.Number, header.Hash(), len(access), reads, writes, len(raw), len(read(base+".witness.rlp")))
		txs := make(types.Transactions, len(priced))
		receipts := make(types.Receipts, len(priced))
		var gas uint64
		for i, p := range priced {
			tx := new(types.Transaction)
			check(tx.UnmarshalBinary(input.Transactions[i]))
			r := p.Receipt
			if r == nil || tx.Hash() != r.TxHash || r.BlockHash != header.Hash() || r.TransactionIndex != uint(i) || r.Status != types.ReceiptStatusSuccessful || r.CumulativeGasUsed <= gas || r.GasUsed != r.CumulativeGasUsed-gas {
				t.Fatal("receipt differs", file, i)
			}
			gas = r.CumulativeGasUsed
			price, err := tx.EffectiveGasTip(header.BaseFee)
			check(err)
			price.Add(price, header.BaseFee)
			da := new(big.Int).Mul(new(big.Int).SetUint64(p.DAGasPrice), new(big.Int).SetUint64(p.DAGasUsed))
			fee := new(big.Int).Mul(new(big.Int).SetUint64(r.GasUsed), price)
			if price.Cmp(r.EffectiveGasPrice) != 0 || da.Cmp(p.DAFee) != 0 || fee.Add(fee, da).Cmp(p.TotalNetworkFee) != 0 {
				t.Fatal("network fee differs", file, i)
			}
			data := tx.Data()
			t.Logf("tx=%d %s selector=%x calldata=%d signed=%d gas=%d da=%s logs=%d", i, r.TxHash, data[:min(4, len(data))], len(data), len(input.Transactions[i]), r.GasUsed, da, len(r.Logs))
			txs[i], receipts[i] = tx, r
		}
		if types.DeriveSha(txs, trie.NewStackTrie(nil)) != header.TxHash || types.DeriveSha(receipts, trie.NewStackTrie(nil)) != header.ReceiptHash {
			t.Fatal("transaction or receipt root differs", file)
		}
	}
}
