// Package storage owns the persistent indexes used to serve installed chain history.
package storage

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
)

const HistoryUnavailableCode = -32001

type historyError string

func (e historyError) Error() string { return string(e) }
func (historyError) ErrorCode() int  { return HistoryUnavailableCode }

const (
	ErrHeaderUnavailable          historyError = "execution header unavailable"
	ErrBodyUnavailable            historyError = "execution body unavailable"
	ErrInstalledHeaderUnavailable historyError = "installed execution header unavailable"
	ErrReceiptsUnavailable        historyError = "installed execution receipts unavailable"
	ErrIndexedTxUnavailable       historyError = "indexed transaction unavailable"
	ErrIndexedReceiptUnavailable  historyError = "indexed receipt unavailable"
	ErrDAPriceUnavailable         historyError = "historical DA price unavailable"
)

type Execution struct {
	el ethdb.Reader
	cl ethdb.KeyValueReader
}

func NewExecution(el ethdb.Reader, cl ethdb.KeyValueReader) Execution {
	return Execution{el: el, cl: cl}
}

func feePriceKey(block common.Hash) []byte {
	return append([]byte("metis/da-price/"), block[:]...)
}

func (s Execution) BlockDAPrice(block common.Hash) (uint64, error) {
	b, err := s.cl.Get(feePriceKey(block))
	if err != nil || len(b) != 8 {
		return 0, ErrDAPriceUnavailable
	}
	return binary.BigEndian.Uint64(b), nil
}

// ReadExecutionHeader checks the stored Metis header against its original hash.
func ReadExecutionHeader(db ethdb.Reader, hash common.Hash, height uint64) *types.Header {
	h := rawdb.ReadHeader(db, hash, height)
	if h == nil || h.MixDigest != (common.Hash{}) || h.Hash() != hash {
		return nil
	}
	return h
}

func (s Execution) CanonicalHeaderByHash(hash common.Hash, published uint64) (*types.Header, error) {
	height, ok := rawdb.ReadHeaderNumber(s.el, hash)
	if !ok || height > published || rawdb.ReadCanonicalHash(s.el, height) != hash {
		return nil, nil
	}
	h := ReadExecutionHeader(s.el, hash, height)
	if h == nil {
		return nil, ErrHeaderUnavailable
	}
	return h, nil
}

func (s Execution) Block(hash common.Hash, height uint64) *types.Block {
	b := rawdb.ReadBlock(s.el, hash, height)
	if b == nil || b.MixDigest() != (common.Hash{}) || b.Hash() != hash {
		return nil
	}
	return b
}

func (s Execution) CanonicalBlock(height uint64) *types.Block {
	return s.Block(rawdb.ReadCanonicalHash(s.el, height), height)
}

func (s Execution) BlockAccessListRLP(hash common.Hash, height uint64) rlp.RawValue {
	return rawdb.ReadAccessListRLP(s.el, hash, height)
}

// HasCanonicalReceiptInputs checks for the canonical header, body and receipt rows.
func (s Execution) HasCanonicalReceiptInputs(height uint64) bool {
	hash := rawdb.ReadCanonicalHash(s.el, height)
	return hash != (common.Hash{}) && rawdb.HasHeader(s.el, hash, height) &&
		rawdb.HasBody(s.el, hash, height) && rawdb.HasReceipts(s.el, hash, height)
}

// RawReceiptsAndTransactions reads the stored receipt rows and their corresponding transaction envelopes.
func (s Execution) RawReceiptsAndTransactions(h *types.Header) (types.Receipts, types.Transactions) {
	hash, height := h.Hash(), h.Number.Uint64()
	receipts := rawdb.ReadRawReceipts(s.el, hash, height)
	if receipts == nil {
		return nil, nil
	}
	body := rawdb.ReadBody(s.el, hash, height)
	if body == nil || len(receipts) != len(body.Transactions) {
		return nil, nil
	}
	return receipts, body.Transactions
}

// Transaction resolves a canonical transaction within the published execution height.
func (s Execution) Transaction(hash common.Hash, published uint64) (*types.Transaction, *types.Header, uint64, error) {
	tx, block, height, index := rawdb.ReadCanonicalTransaction(s.el, hash)
	if tx == nil {
		if indexed := rawdb.ReadTxLookupEntry(s.el, hash); indexed != nil && *indexed <= published {
			canonical := rawdb.ReadCanonicalHash(s.el, *indexed)
			if rawdb.ReadBody(s.el, canonical, *indexed) == nil {
				return nil, nil, 0, ErrIndexedTxUnavailable
			}
			// A retained lookup entry can point to a height whose canonical body omits this hash.
		}
		return nil, nil, 0, nil
	}
	if height > published {
		return nil, nil, 0, nil
	}
	header := ReadExecutionHeader(s.el, block, height)
	if header == nil {
		return nil, nil, 0, ErrIndexedTxUnavailable
	}
	return tx, header, index, nil
}

type ReceiptRecord struct {
	Header        *types.Header
	TxIndex       uint64
	Tx            *types.Transaction
	Receipt       *types.Receipt
	GasUsed       uint64
	FirstLogIndex uint
	DAGasPrice    uint64
}

// Receipt locates the transaction in the canonical block and reads its receipt inputs.
func (s Execution) Receipt(hash common.Hash, published uint64) (*ReceiptRecord, error) {
	tx, header, index, err := s.Transaction(hash, published)
	if err != nil || tx == nil {
		return nil, err
	}
	blockHash := header.Hash()
	receipt, position, err := rawdb.ReadCanonicalRawReceipt(s.el, blockHash, header.Number.Uint64(), index)
	if err != nil {
		return nil, ErrIndexedReceiptUnavailable
	}
	price, err := s.BlockDAPrice(blockHash)
	if err != nil {
		return nil, err
	}
	return &ReceiptRecord{Header: header, TxIndex: index, Tx: tx, Receipt: receipt, GasUsed: position.GasUsed, FirstLogIndex: position.LogIndex, DAGasPrice: price}, nil
}

// ArchiveExecution stores block-scoped Metis inputs with the signed CL record.
func ArchiveExecution(rows ethdb.KeyValueWriter, block *types.Block, requests [][]byte, price uint64) error {
	if err := ArchiveRequests(rows, block.Hash(), requests); err != nil {
		return err
	}
	if len(block.Transactions()) != 0 {
		return rows.Put(feePriceKey(block.Hash()), binary.BigEndian.AppendUint64(nil, price))
	}
	return nil
}

// InstallBlock syncs the geth chain rows and indexes in one EL batch.
func InstallBlock(db ethdb.KeyValueStore, b *types.Block, receipts types.Receipts) error {
	batch := db.NewBatch()
	defer batch.Close()
	rawdb.WriteBlock(batch, b)
	if len(b.Transactions()) != 0 {
		rawdb.WriteTxLookupEntriesByBlock(batch, b)
	}
	rawdb.WriteAccessList(batch, b.Hash(), b.NumberU64(), b.AccessList())
	rawdb.WriteReceipts(batch, b.Hash(), b.NumberU64(), receipts)
	rawdb.WriteCanonicalHash(batch, b.Hash(), b.NumberU64())
	rawdb.WriteHeadBlockHash(batch, b.Hash())
	rawdb.WriteHeadHeaderHash(batch, b.Hash())
	if err := batch.Write(); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

func (s Execution) Requests(block common.Hash, published uint64) ([][]byte, error) {
	height, ok := rawdb.ReadHeaderNumber(s.el, block)
	if !ok || height > published || rawdb.ReadCanonicalHash(s.el, height) != block {
		return nil, errors.New("execution block outside published history")
	}
	b, err := s.cl.Get(requestsKey(block))
	if err != nil {
		return nil, err
	}
	var requests [][]byte
	err = rlp.DecodeBytes(b, &requests)
	return requests, err
}
func ArchiveRequests(rows ethdb.KeyValueWriter, block common.Hash, requests [][]byte) error {
	reqs, err := rlp.EncodeToBytes(requests)
	if err != nil {
		return err
	}
	return rows.Put(requestsKey(block), reqs)
}

func requestsKey(block common.Hash) []byte { return append([]byte("metis/requests/"), block[:]...) }

func (s Execution) ReplayMaterial(hash common.Hash, e, published uint64) (header, bal []byte, err error) {
	if e > published || rawdb.ReadCanonicalHash(s.el, e) != hash {
		return nil, nil, errors.New("execution block outside common history")
	}
	header = rawdb.ReadHeaderRLP(s.el, hash, e)
	bal = s.BlockAccessListRLP(hash, e)
	if len(header) == 0 || len(bal) == 0 {
		return nil, nil, errors.New("missing execution replay material")
	}
	return header, bal, nil
}

func VaultFlowKey(hash common.Hash) []byte { return append([]byte("vault-flow/"), hash[:]...) }
