// Package storage owns the persistent indexes used to serve installed chain history.
package storage

import (
	"encoding/binary"
	"errors"
	"fmt"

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
	b, err := ReadRequired(s.cl, feePriceKey(block))
	if err != nil && !errors.Is(err, ErrMissingRow) {
		return 0, fmt.Errorf("read DA price for %s: %w", block, err)
	}
	if len(b) != 8 {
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

// ErrMissingExecutionHeader reports an installed block whose header row is
// gone. It is missing history, unlike a header that does not hash to the block
// it is stored under.
var ErrMissingExecutionHeader = fmt.Errorf("%w: execution header", ErrMissingRow)

// headerKey is the key geth keeps a header under: the prefix "h", the number
// as eight big-endian bytes, and the hash.
func headerKey(number uint64, block common.Hash) []byte {
	return append(binary.BigEndian.AppendUint64([]byte("h"), number), block.Bytes()...)
}

// RequireExecutionHeader reads the header of an installed block and the RLP
// it is stored as, in one read. A header whose row is gone is missing history;
// a stored header that is not the block's, and a failing database, are their
// own errors. Only a caller that knows the block is installed may use this.
func RequireExecutionHeader(db ethdb.Reader, block common.Hash, number uint64) (*types.Header, []byte, error) {
	raw := rawdb.ReadHeaderRLP(db, block, number)
	if len(raw) == 0 {
		// ReadHeaderRLP folds a failed read into an empty header too, so the
		// row is read again: a failing database is returned as is.
		if _, err := ReadRequired(db, headerKey(number, block)); err != nil {
			if errors.Is(err, ErrMissingRow) {
				return nil, nil, fmt.Errorf("%w of block %d", ErrMissingExecutionHeader, number)
			}
			return nil, nil, fmt.Errorf("execution header of block %d: %w", number, err)
		}

		return nil, nil, fmt.Errorf("execution header of block %d unreadable", number)
	}

	h := new(types.Header)
	if err := rlp.DecodeBytes(raw, h); err != nil {
		return nil, nil, fmt.Errorf("execution header of block %d: %w", number, err)
	}
	if h.Hash() != block {
		return nil, nil, fmt.Errorf("execution header of block %d is not the header of %x", number, block)
	}
	if h.MixDigest != (common.Hash{}) {
		return nil, nil, fmt.Errorf("execution header of block %d has a mix digest", number)
	}

	return h, raw, nil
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
	return &ReceiptRecord{Header: header, TxIndex: index, Tx: tx, Receipt: receipt, GasUsed: position.GasUsed, FirstLogIndex: position.LogIndex}, nil
}

func PutDAPrice(rows ethdb.KeyValueWriter, block common.Hash, price uint64) error {
	return rows.Put(feePriceKey(block), binary.BigEndian.AppendUint64(nil, price))
}

// ArchiveExecution stores block-scoped Metis inputs with the signed CL record.
func ArchiveExecution(rows ethdb.KeyValueWriter, block *types.Block, requests [][]byte, price uint64) error {
	if err := ArchiveRequests(rows, block.Hash(), requests); err != nil {
		return err
	}
	if len(block.Transactions()) != 0 {
		return PutDAPrice(rows, block.Hash(), price)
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

// ErrMissingCanonicalHash reports an installed block whose canonical hash
// mapping is gone. It is missing history, unlike a mapping that names another
// block.
var ErrMissingCanonicalHash = fmt.Errorf("%w: canonical hash", ErrMissingRow)

// ErrMissingReverseIndex reports an installed block whose hash-to-number
// mapping is gone.
var ErrMissingReverseIndex = fmt.Errorf("%w: block number", ErrMissingRow)

// headerNumberKey is the key geth keeps the number of a block hash under: the
// prefix "H" and the hash.
func headerNumberKey(block common.Hash) []byte {
	return append([]byte("H"), block.Bytes()...)
}

// canonicalHashKey is the key geth keeps the canonical hash of a number under:
// the prefix "h", the number as eight big-endian bytes, and "n".
func canonicalHashKey(number uint64) []byte {
	return append(binary.BigEndian.AppendUint64([]byte("h"), number), 'n')
}

// RequireReverseIndex reports an installed block whose hash-to-number mapping
// is gone as missing history. An unpublished block has no mapping either, so
// only a caller that knows the block is installed may use this.
func (s Execution) RequireReverseIndex(block common.Hash) error {
	if _, ok := rawdb.ReadHeaderNumber(s.el, block); ok {
		return nil
	}
	if _, err := ReadRequired(s.el, headerNumberKey(block)); err != nil {
		if errors.Is(err, ErrMissingRow) {
			return fmt.Errorf("%w of block %x", ErrMissingReverseIndex, block)
		}
		return fmt.Errorf("block number of %x: %w", block, err)
	}
	return fmt.Errorf("block number of %x unreadable", block)
}

func (s Execution) Requests(block common.Hash, published uint64) ([][]byte, error) {
	height, ok := rawdb.ReadHeaderNumber(s.el, block)
	// A block without its hash-to-number row is unpublished here. Callers that
	// know the block is installed check that row with RequireReverseIndex first.
	if !ok {
		return nil, errors.New("execution block outside published history")
	}
	if height > published {
		return nil, errors.New("execution block outside published history")
	}
	if canonical := rawdb.ReadCanonicalHash(s.el, height); canonical != block {
		// A zero hash is a missing canonical mapping; another hash names a
		// block that is not the published one.
		if canonical == (common.Hash{}) {
			// ReadCanonicalHash folds a failed read into a zero hash too, so
			// the mapping is read again: a failing database is returned as
			// is, and only an absent mapping is missing history.
			if _, err := ReadRequired(s.el, canonicalHashKey(height)); err != nil {
				if errors.Is(err, ErrMissingRow) {
					return nil, fmt.Errorf("%w of block %d", ErrMissingCanonicalHash, height)
				}
				return nil, fmt.Errorf("canonical hash of block %d: %w", height, err)
			}
			return nil, fmt.Errorf("canonical hash of block %d unreadable", height)
		}
		return nil, errors.New("execution block outside published history")
	}
	b, err := ReadRequired(s.cl, requestsKey(block))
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
