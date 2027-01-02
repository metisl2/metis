package storage

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
)

func TestPublishedReceiptInputs(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer func() { _ = db.Close() }()
	cl := rawdb.NewMemoryDatabase()
	defer func() {
		if err := cl.Close(); err != nil {
			t.Error(err)
		}
	}()
	store := NewExecution(db, cl)
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(1), To: &common.Address{}, Gas: params.TxGas, GasFeeCap: big.NewInt(3), GasTipCap: big.NewInt(1)})
	first := types.NewTx(&types.LegacyTx{Nonce: 1, To: &common.Address{}, Gas: params.TxGas, GasPrice: big.NewInt(3)})
	receipts := types.Receipts{
		{Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: params.TxGas, Logs: []*types.Log{{}, {}}},
		{Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: 2 * params.TxGas},
	}
	block := types.NewBlock(&types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)}, &types.Body{Transactions: types.Transactions{first, tx}}, receipts, trie.NewStackTrie(nil))
	rawdb.WriteBlock(db, block)
	rawdb.WriteCanonicalHash(db, block.Hash(), 1)
	rawdb.WriteTxLookupEntriesByBlock(db, block)
	missing := common.HexToHash("0xbad")
	if got, _, _, err := store.Transaction(missing, 1); got != nil || err != nil {
		t.Fatalf("unknown transaction: %v, %v", got, err)
	}
	rawdb.WriteTxLookupEntries(db, 1, []common.Hash{missing})
	if got, _, _, err := store.Transaction(tx.Hash(), 0); got != nil || err != nil {
		t.Fatalf("unpublished index: %v, %v", got, err)
	}
	if got, _, _, err := store.Transaction(missing, 1); got != nil || err != nil {
		t.Fatalf("dangling published index: %v, %v", got, err)
	}
	if got, err := store.Receipt(tx.Hash(), 0); got != nil || err != nil {
		t.Fatalf("unpublished receipt: %+v, %v", got, err)
	}
	if got, err := store.Receipt(missing, 1); got != nil || err != nil {
		t.Fatalf("unknown receipt: %+v, %v", got, err)
	}
	key := feePriceKey(block.Hash())
	for _, tc := range []struct {
		name        string
		hasReceipts bool
		price       []byte
		want        historyError
		message     string
	}{
		{"missing receipt", false, nil, ErrIndexedReceiptUnavailable, "indexed receipt unavailable"},
		{"missing price", true, nil, ErrDAPriceUnavailable, "historical DA price unavailable"},
		{"invalid price", true, []byte{7}, ErrDAPriceUnavailable, "historical DA price unavailable"},
		{"zero price", true, make([]byte, 8), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.hasReceipts {
				rawdb.WriteReceipts(db, block.Hash(), 1, receipts)
			} else {
				rawdb.DeleteReceipts(db, block.Hash(), 1)
			}
			var err error
			if tc.price == nil {
				err = cl.Delete(key)
			} else {
				err = cl.Put(key, tc.price)
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := store.Receipt(tx.Hash(), 1)
			var price uint64
			if tc.hasReceipts {
				if err != nil || got == nil {
					t.Fatal("missing raw receipt", err)
				}
				price, err = store.BlockDAPrice(block.Hash())
			} else if got != nil {
				t.Fatal("returned missing receipt")
			}
			if tc.want == "" {
				if err != nil || price != 0 {
					t.Fatalf("valid zero price: %d, %v", price, err)
				}
				return
			}
			code, ok := errors.AsType[interface {
				error
				ErrorCode() int
			}](err)
			if !errors.Is(err, tc.want) || err.Error() != tc.message || !ok || code.ErrorCode() != -32001 {
				t.Fatalf("receipt unavailable: %+v, %v", got, err)
			}
		})
	}
	if err := cl.Put(key, []byte{0, 0, 0, 0, 0, 0, 0, 7}); err != nil {
		t.Fatal(err)
	}
	price, err := store.BlockDAPrice(block.Hash())
	if err != nil || price != 7 {
		t.Fatal("big endian price", price, err)
	}
	got, err := store.Receipt(tx.Hash(), 1)
	if err != nil || got == nil || got.TxIndex != 1 || got.FirstLogIndex != 2 || got.Tx.Hash() != tx.Hash() || got.Header.Hash() != block.Hash() || got.GasUsed != params.TxGas {
		t.Fatalf("published receipt inputs: %+v, %v", got, err)
	}
	raw := got.Receipt
	if raw.CumulativeGasUsed != 2*params.TxGas || raw.GasUsed != 0 || raw.EffectiveGasPrice != nil || raw.TxHash != (common.Hash{}) {
		t.Fatalf("expected stored receipt before execution field derivation: %+v", raw)
	}
	// The indexed read only needs receipts through the target position.
	rawdb.WriteReceipts(db, block.Hash(), 1, receipts[:1])
	if got, err := store.Receipt(first.Hash(), 1); err != nil || got == nil || got.TxIndex != 0 || got.FirstLogIndex != 0 || got.GasUsed != params.TxGas {
		t.Fatalf("first receipt without suffix: %+v, %v", got, err)
	}
	if _, err := store.Receipt(tx.Hash(), 1); !errors.Is(err, ErrIndexedReceiptUnavailable) || err.Error() != "indexed receipt unavailable" {
		t.Fatalf("missing second receipt: %v", err)
	}
	if got, _ := store.RawReceiptsAndTransactions(block.Header()); got != nil {
		t.Fatal("block-wide read accepted mismatched receipt count")
	}
}

func TestPublishedExecutionRequests(t *testing.T) {
	el := rawdb.NewMemoryDatabase()
	defer func() {
		if err := el.Close(); err != nil {
			t.Error(err)
		}
	}()
	cl := rawdb.NewMemoryDatabase()
	defer func() {
		if err := cl.Close(); err != nil {
			t.Error(err)
		}
	}()
	store := NewExecution(el, cl)
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1)})
	rawdb.WriteHeader(el, block.Header())
	requests := [][]byte{{1, 2, 3}}
	if err := ArchiveExecution(cl, block, requests, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Requests(block.Hash(), 1); err == nil {
		t.Fatal("returned requests for a noncanonical block")
	}
	rawdb.WriteCanonicalHash(el, block.Hash(), 1)
	if _, err := store.Requests(block.Hash(), 0); err == nil {
		t.Fatal("returned unpublished requests")
	}
	got, err := store.Requests(block.Hash(), 1)
	if err != nil || len(got) != 1 || !bytes.Equal(got[0], requests[0]) {
		t.Fatalf("published requests %x: %v", got, err)
	}
	if ok, err := cl.Has(feePriceKey(block.Hash())); err != nil || ok {
		t.Fatal("unexpected DA price for empty block", err)
	}
}

func TestStoredExecutionEnvironment(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer func() { _ = db.Close() }()
	store := NewExecution(db, db)
	for _, mix := range []common.Hash{{}, {1}, {31: 1}, common.BytesToHash(bytes.Repeat([]byte{0xff}, 32))} {
		block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1), MixDigest: mix})
		rawdb.WriteBlock(db, block)
		rawdb.WriteCanonicalHash(db, block.Hash(), 1)
		header, err := store.CanonicalHeaderByHash(block.Hash(), 1)
		body := store.CanonicalBlock(1)
		if mix == (common.Hash{}) {
			if err != nil || header == nil || body == nil || body.Hash() != block.Hash() {
				t.Fatalf("valid stored block unavailable: %v", err)
			}
		} else if header != nil || !errors.Is(err, ErrHeaderUnavailable) || body != nil {
			t.Fatalf("accepted stored execution data with mix digest %x", mix)
		}
	}
}

// An installed header whose row is gone is missing history. A stored header
// that is not the block's, or that is no Metis header, is a fault of its own.
func TestRequireExecutionHeader(t *testing.T) {
	t.Parallel()
	db := rawdb.NewMemoryDatabase()
	header := &types.Header{Number: big.NewInt(7), Extra: []byte{1}}
	block := header.Hash()

	if _, _, err := RequireExecutionHeader(db, block, 7); !errors.Is(err, ErrMissingExecutionHeader) || !errors.Is(err, ErrMissingRow) {
		t.Fatalf("no header row: %v", err)
	}

	rawdb.WriteHeader(db, header)
	got, raw, err := RequireExecutionHeader(db, block, 7)
	if err != nil || got.Hash() != block || !bytes.Equal(raw, rawdb.ReadHeaderRLP(db, block, 7)) {
		t.Fatalf("stored header: %v", err)
	}

	other := types.CopyHeader(header)
	other.Extra = []byte{2}
	mixed := types.CopyHeader(header)
	mixed.MixDigest = common.Hash{1}
	for want, stored := range map[string]*types.Header{
		"is not the header of": other,
		"has a mix digest":     mixed,
	} {
		// Each is stored under the hash a caller asks for: its own for the
		// header with a mix digest, the block's for the other header.
		hash := block
		if stored == mixed {
			hash = mixed.Hash()
		}
		encoded, err := rlp.EncodeToBytes(stored)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Put(headerKey(7, hash), encoded); err != nil {
			t.Fatal(err)
		}
		_, _, err = RequireExecutionHeader(db, hash, 7)
		if err == nil || errors.Is(err, ErrMissingRow) || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", want, err)
		}
	}
}
