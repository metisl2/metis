package main

import (
	"compress/gzip"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

func TestAccountingHistory(t *testing.T) {
	contract := common.HexToAddress("0x42")
	receipts := types.Receipts{{Status: 1, Logs: []*types.Log{{Address: contract, Topics: []common.Hash{{1}}, Data: []byte{1}}, {Address: contract, Topics: []common.Hash{{1}}, Data: []byte{2}}}}}
	receipts[0].Bloom = types.CreateBloom(receipts[0])
	first := &types.Header{Number: big.NewInt(41), Difficulty: new(big.Int), ReceiptHash: types.EmptyReceiptsHash}
	last := &types.Header{Number: big.NewInt(42), Difficulty: new(big.Int), ParentHash: first.Hash(), Bloom: receipts[0].Bloom, ReceiptHash: types.DeriveSha(receipts, trie.NewStackTrie(nil))}
	path := filepath.Join(t.TempDir(), "receipts.json.gz")
	request := scan{Head: last.Hash(), Height: 42, From: 41, Anchors: []anchor{{41, first.Hash()}}, Contracts: []common.Address{contract}, Archive: path}
	save := func(blocks ...opening) {
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		w := gzip.NewWriter(f)
		enc := json.NewEncoder(w)
		for _, b := range blocks {
			if err := enc.Encode(b); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	save(opening{last, receipts}, opening{first, nil})
	logs, err := request.run(t.Context())
	if err != nil || len(logs) != 2 || logs[0].Data[0] != 1 || logs[1].Index != 1 || logs[1].Data[0] != 2 || logs[1].BlockHash != last.Hash() {
		t.Fatal(logs, err)
	}
	fail := func(msg string) {
		t.Helper()
		if _, err := request.run(t.Context()); err == nil || !strings.Contains(err.Error(), msg) {
			t.Fatalf("want %q, got %v", msg, err)
		}
	}
	request.Anchors[0].Hash = last.Hash()
	fail("projection differs")
	request.Anchors[0].Height = 43
	fail("projection outside")
	request.Anchors = nil
	save(opening{last, receipts})
	fail("incomplete bridge history")
	save(opening{last, nil}, opening{first, nil})
	fail("receipt trie root mismatch")
	receipts[0].Logs[0].Data[0]++
	save(opening{last, receipts}, opening{first, nil})
	fail("receipt trie root mismatch")
}
