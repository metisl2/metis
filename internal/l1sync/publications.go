package l1sync

import (
	"bytes"
	"context"
	"errors"
	"slices"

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
	daPublished        = crypto.Keccak256Hash([]byte("DAPublished(bytes32,bytes32,uint32,bytes32[])"))
	publicationDomain  = crypto.Keccak256Hash([]byte("METIS_PUBLICATION_V1"))
	manifestLogArgs    = abiArgs("bytes")
	publicationLogArgs = abiArgs("uint32", "bytes32[]")
	publicationIDArgs  = abiArgs("bytes32", "bytes32", "bytes32", "uint32", "bytes32[]")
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

const l1LogWindow = 2048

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
	if err != nil || id != log.Topics[1] || m.NetworkInstanceID != r.Network || m.SettlementProfileID != r.SettlementProfile ||
		m.StartHeight == 0 || m.StartHeight > m.EndHeight || len(m.BlobVersionedHashes) == 0 || len(m.BlobVersionedHashes) > da.MaxBatchBlobs {
		return nil, errors.New("registered batch differs from settlement manifest")
	}
	return &batch{id: id, manifest: m}, nil
}

type publication struct {
	log   types.Log
	start uint32
	count int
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
	err = request(ctx, func(ctx context.Context) error {
		var err error
		opened.block, err = r.el.BlockByHash(ctx, log.BlockHash)
		return err
	})
	if err != nil {
		return opened, err
	}
	err = request(ctx, func(ctx context.Context) error {
		var err error
		opened.receipts, err = r.el.BlockReceipts(ctx, rpc.BlockNumberOrHashWithHash(log.BlockHash, true))
		return err
	})
	if err != nil {
		return opened, err
	}
	if err := verifyExecutionBlock(h, opened); err != nil {
		return opened, err
	}
	r.blocks[log.BlockHash] = opened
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

func (b *batch) publicationSlice(log types.Log) (uint32, []common.Hash, error) {
	hashes := b.manifest.BlobVersionedHashes
	if len(log.Topics) != 3 || log.Topics[0] != daPublished || log.Topics[1] != b.id {
		return 0, nil, errors.New("invalid DA publication topics")
	}
	values, err := publicationLogArgs.Unpack(log.Data)
	if err != nil {
		return 0, nil, err
	}
	start, slice := values[0].(uint32), values[1].([][32]byte)
	if len(slice) == 0 || uint64(start)+uint64(len(slice)) > uint64(len(hashes)) {
		return 0, nil, nil
	}
	published := hashes[int(start) : int(start)+len(slice)]
	if !slices.EqualFunc(slice, published, func(a [32]byte, b common.Hash) bool { return a == b }) {
		return 0, nil, nil
	}
	return start, published, nil
}

type l1Event struct {
	l1Point
	Transaction common.Hash
	Index       uint
}

func eventPoint(log types.Log) l1Event {
	return l1Event{logPoint(log), log.TxHash, log.Index}
}

// coverBatch finds one complete non-overlapping partition of the ordered hashes.
func coverBatch(starts [][]publication) []l1Event {
	type step struct {
		previous int
		event    l1Event
		reached  bool
	}
	path := make([]step, len(starts)+1)
	path[0].reached = true
	for i, options := range starts {
		if path[i].reached {
			for _, chunk := range options {
				end := i + chunk.count
				if !path[end].reached {
					path[end] = step{i, eventPoint(chunk.log), true}
				}
			}
		}
	}
	if !path[len(starts)].reached {
		return nil
	}
	var events []l1Event
	for i := len(starts); i > 0; i = path[i].previous {
		events = append(events, path[i].event)
	}
	slices.Reverse(events)
	return events
}

func logPoint(log types.Log) l1Point { return l1Point{log.BlockNumber, log.BlockHash} }
