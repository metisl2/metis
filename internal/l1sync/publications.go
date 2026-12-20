package l1sync

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/l1source"
)

var (
	batchRegistered    = crypto.Keccak256Hash([]byte("BatchRegistered(bytes32,bytes)"))
	daPublished        = crypto.Keccak256Hash([]byte("DAPublished(bytes32,uint32,uint32)"))
	manifestLogArgs    = abiArgs("bytes")
	publicationLogArgs = abiArgs("uint32", "uint32")
)

func abiArgs(names ...string) abi.Arguments {
	args := make(abi.Arguments, len(names))
	for i, name := range names {
		arg, err := abi.NewType(name, "", nil)
		if err != nil {
			panic(err)
		}
		args[i].Type = arg
	}
	return args
}

// LogWindow bounds settlement log queries in blocks.
const LogWindow = 2048

// LogQueryTooLarge identifies provider limits that a shorter range can resolve.
// Transport errors and unavailable history still need failover and backoff.
func LogQueryTooLarge(err error) bool {
	msg := strings.ToLower(err.Error())
	rangeLimit := strings.Contains(msg, "block range") && (strings.Contains(msg, "limit") ||
		strings.Contains(msg, "exceed") || strings.Contains(msg, "maximum") || strings.Contains(msg, "too large") || strings.Contains(msg, "too wide"))
	return rangeLimit || strings.Contains(msg, "response size exceeded") ||
		strings.Contains(msg, "response too large") || strings.Contains(msg, "too many results") ||
		strings.Contains(msg, "query returned more than")
}

type batch struct {
	id       common.Hash
	manifest da.BatchManifest
}

func parseRegistered(log types.Log, r route) (*batch, error) {
	if len(log.Topics) != 2 || log.Topics[0] != batchRegistered {
		return nil, errors.New("invalid settlement log topics")
	}
	values, err := manifestLogArgs.Unpack(log.Data)
	if err != nil {
		return nil, err
	}
	m, err := da.DecodeManifest(values[0].([]byte))
	if err != nil {
		return nil, err
	}
	id, err := m.ID()
	if err != nil || id != log.Topics[1] || m.NetworkInstanceID != r.Network ||
		m.StartHeight == 0 || m.StartHeight > m.EndHeight || m.BlobCount() == 0 || m.DACodecVersion != da.DevelopmentCodecVersion || m.BlobHashesRoot == (common.Hash{}) || m.AuthListCommitment == (common.Hash{}) {
		return nil, errors.New("registered batch differs from settlement manifest")
	}
	return &batch{id: id, manifest: m}, nil
}

type executionBlock struct {
	block    *types.Block
	receipts []*types.Receipt
}

type l1LogReader struct {
	el     *ethclient.Client
	blocks map[common.Hash]executionBlock
}

// authenticate checks both transaction and receipt inclusion against their
// canonical execution header. Logs returned by eth_getLogs locate the receipt.
func (r l1LogReader) authenticate(ctx context.Context, log types.Log) (executionBlock, int, error) {
	opened, err := r.blockAt(ctx, log)
	if err != nil {
		return opened, 0, err
	}
	return authenticateLog(opened, log)
}

func authenticateLog(opened executionBlock, log types.Log) (executionBlock, int, error) {
	txs := opened.block.Transactions()
	if log.TxIndex >= uint(len(txs)) || txs[log.TxIndex].Hash() != log.TxHash {
		return opened, 0, errors.New("settlement event transaction differs")
	}
	receipt := opened.receipts[log.TxIndex]
	if receipt.Status != types.ReceiptStatusSuccessful {
		return opened, 0, errors.New("settlement event has an unsuccessful receipt")
	}
	// Log indices are derived metadata, not included in the receipt hash.
	var index uint
	for _, earlier := range opened.receipts[:log.TxIndex] {
		index += uint(len(earlier.Logs))
	}
	for _, entry := range receipt.Logs {
		if index == log.Index && log.Address == entry.Address && slices.Equal(entry.Topics, log.Topics) && bytes.Equal(entry.Data, log.Data) {
			return opened, int(log.TxIndex), nil
		}
		index++
	}
	return opened, 0, errors.New("settlement event is absent from its receipt")
}

func (r l1LogReader) blockAt(ctx context.Context, log types.Log) (executionBlock, error) {
	opened, exists := r.blocks[log.BlockHash]
	if exists {
		return opened, nil
	}
	h, err := atNumber(ctx, r.el, log.BlockNumber)
	if err != nil {
		return opened, err
	}
	if h.Hash() != log.BlockHash {
		return opened, l1source.ErrReferencePending
	}
	opened, err = readExecutionBlock(ctx, r.el, h)
	if err != nil {
		return opened, err
	}
	r.blocks[log.BlockHash] = opened
	return opened, nil
}

func readExecutionBlock(ctx context.Context, el *ethclient.Client, h *types.Header) (executionBlock, error) {
	var opened executionBlock
	hash := h.Hash()
	err := request(ctx, func(ctx context.Context) error {
		var err error
		opened.block, err = el.BlockByHash(ctx, hash)
		return err
	})
	if err != nil {
		return opened, err
	}
	err = request(ctx, func(ctx context.Context) error {
		var err error
		opened.receipts, err = el.BlockReceipts(ctx, rpc.BlockNumberOrHashWithHash(hash, true))
		return err
	})
	if err != nil {
		return opened, err
	}
	if err := verifyExecutionBlock(h, opened); err != nil {
		return opened, err
	}
	return opened, nil
}

func verifyExecutionBlock(h *types.Header, opened executionBlock) error {
	txs := opened.block.Transactions()
	if slices.Contains(txs, nil) || len(opened.receipts) != len(txs) {
		return errors.New("incomplete settlement block body")
	}
	for _, receipt := range opened.receipts {
		if receipt == nil || slices.Contains(receipt.Logs, nil) {
			return errors.New("incomplete settlement receipt")
		}
	}
	if opened.block.Hash() != h.Hash() ||
		types.DeriveSha(txs, trie.NewStackTrie(nil)) != h.TxHash ||
		types.DeriveSha(types.Receipts(opened.receipts), trie.NewStackTrie(nil)) != h.ReceiptHash {
		return errors.New("settlement block transactions or receipts differ from canonical header")
	}
	return nil
}

func (b *batch) publicationSlice(log types.Log) (offset, count int, err error) {
	return publicationExtent(log, b.id, b.manifest.BlobCount())
}

func publicationExtent(log types.Log, id common.Hash, limit int) (offset, count int, err error) {
	if len(log.Topics) != 2 || log.Topics[0] != daPublished || log.Topics[1] != id || len(log.Data) != 2*common.HashLength {
		return 0, 0, errors.New("invalid DA publication log")
	}
	values, err := publicationLogArgs.Unpack(log.Data)
	if err != nil {
		return 0, 0, err
	}
	start, size := values[0].(uint32), values[1].(uint32)
	if size == 0 || int64(start)+int64(size) > int64(limit) {
		return 0, 0, errors.New("DA publication is outside manifest positions")
	}
	return int(start), int(size), nil
}

type l1Event struct {
	l1Point
	Transaction common.Hash
	Index       uint
}

func eventPoint(log types.Log) l1Event {
	return l1Event{logPoint(log), log.TxHash, log.Index}
}

func logPoint(log types.Log) l1Point { return l1Point{log.BlockNumber, log.BlockHash} }
