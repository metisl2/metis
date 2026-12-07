package l1sync

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum"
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

func (scan *daScan) through(ctx context.Context, el *ethclient.Client, route route, safe l1Point) error {
	from := max(route.FromBlock, scan.cursor.Origin.Number)
	if tip := scan.tip(); !zeroPoint(tip) {
		if tip.Number >= safe.Number {
			return nil
		}
		from = tip.Number + 1
	}
	for from <= safe.Number {
		last := from + min(l1LogWindow-1, safe.Number-from)
		if err := scan.readWindow(ctx, el, route, from, last, safe); err != nil {
			return err
		}
		if last == safe.Number {
			break
		}
		from = last + 1
	}
	return nil
}

func (scan *daScan) readWindow(ctx context.Context, el *ethclient.Client, route route, from, last uint64, safe l1Point) error {
	end, err := atNumber(ctx, el, last)
	if err != nil {
		return err
	}
	query := ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from), ToBlock: end.Number,
		Addresses: []common.Address{route.Address}, Topics: [][]common.Hash{{batchRegistered, daPublished}},
	}
	var logs []types.Log
	err = request(ctx, func(ctx context.Context) error {
		var err error
		logs, err = el.FilterLogs(ctx, query)
		return err
	})
	if err != nil {
		return err
	}
	ok, err := canonicalOn(ctx, point(end), el)
	if err != nil {
		return err
	}
	if !ok || last == safe.Number && end.Hash() != safe.Hash {
		return l1source.ErrReferencePending
	}
	if previous := scan.tip(); !zeroPoint(previous) {
		ok, err := canonicalOn(ctx, previous, el)
		if err != nil {
			return err
		}
		if !ok {
			return l1source.ErrReferencePending
		}
	}
	return scan.append(route, daWindow{From: from, End: point(end), Seen: time.Now(), Logs: logs})
}

func (scan *daScan) append(route route, window daWindow) error {
	raw, err := json.Marshal(window)
	if err != nil {
		return err
	}
	if err := scan.add(window.Logs, route, window.From, window.End.Number); err != nil {
		return err
	}
	err = scan.db.Put(windowKey(window.End.Number), raw)
	if err == nil {
		err = scan.db.SyncKeyValue()
	}
	if err != nil {
		return errors.Join(err, scan.rebuild(route))
	}
	scan.windows = append(scan.windows, window)
	return nil
}

type batch struct {
	id           common.Hash
	manifest     da.BatchManifest
	registration types.Log
	publications []types.Log
}

func (scan *daScan) add(logs []types.Log, r route, from, last uint64) error {
	registered := make(map[common.Hash]*batch)
	for _, log := range logs {
		if log.Removed || log.Address != r.Address || len(log.Topics) == 0 || log.BlockNumber < from || log.BlockNumber > last {
			return errors.New("invalid settlement log response")
		}
		if log.Topics[0] == daPublished && len(log.Topics) == 3 {
			continue
		}
		b, err := parseRegistered(log, r)
		if err != nil {
			return err
		}
		if scan.items[b.id] == nil {
			registered[b.id] = b
		}
	}
	if scan.items == nil {
		scan.items = make(map[common.Hash]*batch)
	}
	maps.Copy(scan.items, registered)
	for _, log := range logs {
		if log.Topics[0] == daPublished {
			if b := scan.items[log.Topics[1]]; b != nil {
				b.publications = append(b.publications, log)
			}
		}
	}
	return nil
}

func parseRegistered(log types.Log, r route) (*batch, error) {
	if log.Topics[0] != batchRegistered || len(log.Topics) != 2 {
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
	return &batch{id: id, manifest: m, registration: log}, nil
}

type publication struct {
	log    types.Log
	start  uint32
	count  int
	offset int // first Blob's position in its Beacon block
	header *types.Header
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
	txs := opened.block.Transactions()
	if slices.Contains(txs, nil) || len(opened.receipts) != len(txs) {
		return opened, errors.New("incomplete settlement block body")
	}
	for _, receipt := range opened.receipts {
		if receipt == nil || slices.Contains(receipt.Logs, nil) {
			return opened, errors.New("incomplete settlement receipt")
		}
	}
	if opened.block.Hash() != log.BlockHash ||
		types.DeriveSha(txs, trie.NewStackTrie(nil)) != h.TxHash ||
		types.DeriveSha(types.Receipts(opened.receipts), trie.NewStackTrie(nil)) != h.ReceiptHash {
		return opened, errors.New("settlement block transactions or receipts differ from canonical header")
	}
	r.blocks[log.BlockHash] = opened
	return opened, nil
}

type batchCoverage struct {
	copies  [][]publication
	events  []l1Event
	missing *uint32
}

func (b *batch) coverage(ctx context.Context, s *Sync, logs l1LogReader, safe l1Point) (batchCoverage, error) {
	if _, _, err := logs.authenticate(ctx, b.registration); err != nil {
		return batchCoverage{}, err
	}
	hashes := b.manifest.BlobVersionedHashes
	n, err := call(ctx, logs.el, s.route, safe.Hash, "batchBlobCount(bytes32)", b.id)
	if err != nil {
		return batchCoverage{}, err
	}
	count := word(uint64(len(hashes)))
	if !bytes.Equal(n, count[:]) {
		return batchCoverage{}, errors.New("official batch blob count differs")
	}
	positions := make([][]publication, len(hashes))
	starts := make([][]publication, len(hashes))
	var unavailable error
	for _, log := range b.publications {
		p, err := b.openPublication(ctx, s.route, logs, safe, log)
		if err != nil {
			if ctx.Err() != nil {
				return batchCoverage{}, err
			}
			unavailable = cmp.Or(unavailable, err)
			continue
		}
		if p.count == 0 {
			continue
		}
		starts[p.start] = append(starts[p.start], p)
		for i := int(p.start); i < int(p.start)+p.count; i++ {
			positions[i] = append(positions[i], p)
		}
	}
	cover := coverBatch(starts)
	if len(cover) != 0 {
		return batchCoverage{copies: positions, events: cover}, nil
	}
	if unavailable != nil {
		return batchCoverage{}, unavailable
	}
	for i, refs := range positions {
		if len(refs) == 0 {
			index := uint32(i) // bounded by MaxBatchBlobs
			return batchCoverage{missing: &index}, nil
		}
	}
	return batchCoverage{}, nil
}

func (b *batch) openPublication(ctx context.Context, r route, logs l1LogReader, safe l1Point, log types.Log) (publication, error) {
	start, published, err := b.publicationSlice(log)
	if err != nil || len(published) == 0 {
		return publication{}, err
	}
	input, err := publicationIDArgs.Pack(publicationDomain, r.Instance, b.id, start, published)
	if err != nil || crypto.Keccak256Hash(input) != log.Topics[2] {
		return publication{}, errors.New("incorrect publication identity")
	}
	registered, err := call(ctx, logs.el, r, safe.Hash, "publications(bytes32)", log.Topics[2])
	if err != nil {
		return publication{}, err
	}
	yes := word(1)
	if !bytes.Equal(registered, yes[:]) {
		return publication{}, errors.New("publication absent from official contract")
	}
	block, txIndex, err := logs.authenticate(ctx, log)
	if err != nil {
		return publication{}, err
	}
	txs := block.block.Transactions()
	if !slices.Equal(txs[txIndex].BlobHashes(), published) {
		return publication{}, errors.New("publication hashes differ from its blob transaction")
	}
	var offset int
	for _, tx := range txs[:txIndex] {
		offset += len(tx.BlobHashes())
	}
	return publication{log, start, len(published), offset, block.block.Header()}, nil
}

func (b *batch) publicationSlice(log types.Log) (uint32, []common.Hash, error) {
	hashes := b.manifest.BlobVersionedHashes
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
	return events
}

func logPoint(log types.Log) l1Point { return l1Point{log.BlockNumber, log.BlockHash} }

func invalidBatch(id common.Hash, err error) error { return fmt.Errorf("DA batch %s: %w", id, err) }
