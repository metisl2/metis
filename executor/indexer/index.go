// Package indexer maintains a contiguous archive of an installed M→E Outbox.
package indexer

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"sync"

	"github.com/cockroachdb/pebble/v2"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
)

type Snapshot struct {
	Head       protocol.Head
	Checkpoint protocol.OutboxCheckpoint
	Root       bridge.RootIdentity
}

type position struct {
	Snapshot
	Frontier imt.Frontier
}

type Index struct {
	readOnly            bool
	db                  *pebble.DB
	metisMu, ethereumMu sync.Mutex
}

func Open(dir string) (*Index, error) {
	db, err := pebble.Open(dir, &pebble.Options{})
	if err != nil {
		return nil, err
	}
	return &Index{db: db}, nil
}

func (x *Index) Close() error { return x.db.Close() }

func (x *Index) get(key []byte) ([]byte, error) {
	raw, closer, err := x.db.Get(key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = closer.Close() }()
	return bytes.Clone(raw), nil
}

var cursorKey = []byte("m2e/cursor")

func heightKey(h uint64) []byte { return binary.BigEndian.AppendUint64([]byte("m2e/height/"), h) }
func domainKey(prefix string, domain common.Hash, n uint64) []byte {
	k := append([]byte(prefix), domain[:]...)
	return binary.BigEndian.AppendUint64(k, n)
}

func (x *Index) At(height uint64) (Snapshot, error) {
	var s Snapshot
	raw, err := x.get(heightKey(height))
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(raw, &s)
	return s, err
}

func (x *Index) Envelope(domain common.Hash, nonce uint64) ([]byte, error) {
	return x.get(domainKey("tree/envelope/", domain, nonce))
}

func tileKey(domain common.Hash, epoch uint64, level uint8, i uint64) []byte {
	k := domainKey("tree/tile/", domain, epoch)
	return binary.BigEndian.AppendUint64(append(k, level), i)
}

// EpochAt returns the latest append root of this tree epoch at or before height,
// including the actual height of that append. Later epochs do not overwrite the historical root.
func (x *Index) EpochAt(domain common.Hash, epoch, height uint64) (bridge.RootIdentity, uint64, error) {
	return epochAt(x.db, domain, epoch, height)
}

func epochAt(reader pebble.Reader, domain common.Hash, epoch, height uint64) (bridge.RootIdentity, uint64, error) {
	prefix := domainKey("tree/epoch/", domain, epoch)
	key := binary.BigEndian.AppendUint64(bytes.Clone(prefix), height)
	i, err := reader.NewIter(&pebble.IterOptions{LowerBound: prefix})
	if err != nil {
		return bridge.RootIdentity{}, 0, err
	}
	defer func() { _ = i.Close() }()
	if !i.SeekLT(append(key, 0)) {
		if err = i.Error(); err != nil {
			return bridge.RootIdentity{}, 0, err
		}
		return bridge.RootIdentity{}, 0, pebble.ErrNotFound
	}
	k := i.Key()
	if len(k) != len(prefix)+8 || !bytes.HasPrefix(k, prefix) {
		return bridge.RootIdentity{}, 0, pebble.ErrNotFound
	}
	var r bridge.RootIdentity
	if err = json.Unmarshal(i.Value(), &r); err != nil {
		return r, 0, err
	}
	return r, binary.BigEndian.Uint64(k[len(prefix):]), nil
}

// DomainAt selects the last epoch present at height, including heights without an append.
func (x *Index) DomainAt(domain common.Hash, height uint64) (bridge.RootIdentity, uint64, error) {
	var root bridge.RootIdentity
	prefix := append([]byte("tree/epoch/"), domain[:]...)
	i, err := x.db.NewIter(&pebble.IterOptions{LowerBound: prefix})
	if err != nil {
		return root, 0, err
	}
	defer func() { _ = i.Close() }()
	end := binary.BigEndian.AppendUint64(bytes.Clone(prefix), math.MaxUint64)
	end = binary.BigEndian.AppendUint64(end, math.MaxUint64)
	if !i.SeekLT(append(end, 0)) {
		if err = i.Error(); err != nil {
			return root, 0, err
		}
		return root, 0, pebble.ErrNotFound
	}
	k := i.Key()
	if len(k) != len(prefix)+16 || !bytes.HasPrefix(k, prefix) {
		return root, 0, pebble.ErrNotFound
	}
	last := binary.BigEndian.Uint64(k[len(k)-8:])
	if last <= height {
		err = json.Unmarshal(i.Value(), &root)
		return root, last, err
	}
	// Epochs begin in chronological order, so historical selection does not scan old leaves.
	lo, hi := uint64(0), binary.BigEndian.Uint64(k[len(prefix):])
	for lo < hi {
		mid := hi - (hi-lo)/2
		_, _, err := x.EpochAt(domain, mid, height)
		switch {
		case errors.Is(err, pebble.ErrNotFound):
			hi = mid - 1
		case err != nil:
			return root, 0, err
		default:
			lo = mid
		}
	}
	return x.EpochAt(domain, lo, height)
}

// Tile reads the stable physical nodes required at the given historical epoch count.
func (x *Index) Tile(domain common.Hash, epoch, count uint64, level uint8, index uint64) ([]byte, error) {
	if count > 1<<imt.Depth || level >= imt.Depth || level%imt.TileHeight != 0 {
		return nil, errors.New("invalid tile coordinate")
	}
	snapshot := x.db.NewSnapshot()
	defer func() { _ = snapshot.Close() }()
	latest, _, err := epochAt(snapshot, domain, epoch, math.MaxUint64)
	if err != nil {
		return nil, err
	}
	if count > latest.EpochCount {
		return nil, errors.New("tile count exceeds indexed epoch")
	}
	n := count >> level
	if n == 0 || index > (n-1)/imt.TileCapacity {
		return nil, errors.New("tile outside historical extent")
	}
	first := index * imt.TileCapacity
	width := min(imt.TileCapacity, n-first)
	raw, closer, err := snapshot.Get(tileKey(domain, epoch, level, index))
	if err != nil {
		return nil, err
	}
	defer func() { _ = closer.Close() }()
	indexedWidth := min(imt.TileCapacity, (latest.EpochCount>>level)-first)
	if len(raw) != int(indexedWidth)*common.HashLength {
		return nil, errors.New("corrupt durable IMT tile width")
	}
	return bytes.Clone(raw[:width*common.HashLength]), nil
}

func (x *Index) cursor() (position, error) {
	var p position
	b, err := x.get(cursorKey)
	if err != nil {
		return p, err
	}
	err = json.Unmarshal(b, &p)
	return p, err
}

func checkRecoveredFrontier(root bridge.RootIdentity, frontier *imt.Frontier) error {
	if root == (bridge.RootIdentity{}) {
		return nil
	}
	if root.BridgeVersion != bridge.Version1 || root.EpochCapacity == 0 || root.EpochCapacity > 1<<imt.Depth || root.EpochCount > root.EpochCapacity || root.EpochCount > root.RootGlobalCount ||
		root.EpochStartNonce != root.RootGlobalCount-root.EpochCount || root.EpochStartNonce/root.EpochCapacity != root.Epoch || root.EpochStartNonce%root.EpochCapacity != 0 ||
		frontier.Root(root.EpochCount) != root.Root {
		return errors.New("durable Outbox frontier mismatch")
	}
	return nil
}

var sealID = crypto.Keccak256Hash([]byte("EpochSealed(uint64,bytes32)"))

// The terminal archive block must match Accepted before either kind of
// block can advance the durable cursor.
func (x *Index) apply(prev position, b *metisrpc.OutboxBlock, source metisOutbox, expected *protocol.OutboxCheckpoint) error {
	checkpoint, err := blockCheckpoint(prev, b, source.id)
	if err != nil {
		return err
	}
	if expected != nil && checkpoint != *expected {
		return errors.New("archive checkpoint differs from Accepted")
	}
	p := prev
	p.Head, p.Checkpoint = b.Head, checkpoint
	if b.Header == nil {
		return x.save(p)
	}
	h := b.Header
	receipts, txs, err := blockContents(b)
	if err != nil {
		return errors.Join(errIncompleteBlock, err)
	}
	batch := x.db.NewBatch()
	defer func() { _ = batch.Close() }()
	if _, err = indexRefunds(batch, h, txs, receipts, source.dispatcher); err != nil {
		return err
	}
	if err := indexAppliedProofs(batch, h, txs, receipts, source.dispatcher); err != nil {
		return err
	}
	if err = appendReceipts(batch, &p.Root, &p.Frontier, receiptBlock{b.Head.ExecutionHash, txs, receipts}, source.domain, source.id, source.capacity, source.outbox, b.Head.H); err != nil {
		return err
	}
	if err = checkCheckpoint(p.Checkpoint, prev.Checkpoint, p.Root); err != nil {
		return err
	}
	blockBytes, err := rlp.EncodeToBytes(struct {
		Header       *types.Header
		Receipts     []hexutil.Bytes
		Transactions []hexutil.Bytes
		Requests     [][]byte
	}{h, b.Receipts, b.Transactions, b.Requests})
	if err != nil {
		return err
	}
	if err = batch.Set(append([]byte("m2e/block/"), b.Head.ExecutionHash[:]...), blockBytes, nil); err != nil {
		return err
	}
	return x.commit(p, batch)
}

func blockCheckpoint(prev position, b *metisrpc.OutboxBlock, domain common.Hash) (protocol.OutboxCheckpoint, error) {
	var empty protocol.OutboxCheckpoint
	if b.Head.H != prev.Head.H+1 || prev.Head.H == math.MaxUint64 {
		return empty, errors.New("noncontiguous common head")
	}
	if b.Parent != prev.Head {
		return empty, errors.Join(errIncompleteBlock, errors.New("outbox parent differs from indexed common head"))
	}
	if b.Head.ExecutionHash == prev.Head.ExecutionHash {
		if b.Header != nil || len(b.Receipts) != 0 || len(b.Transactions) != 0 || len(b.Requests) != 0 {
			return empty, errors.Join(errIncompleteBlock, errors.New("unexpected CL-only execution material"))
		}
		if b.Head.E != prev.Head.E || b.Head.ExecutionRoot != prev.Head.ExecutionRoot {
			return empty, errors.New("CL-only Outbox changed")
		}
		return prev.Checkpoint, nil
	}
	h := b.Header
	if h == nil || h.Number == nil || !h.Number.IsUint64() || h.Number.Uint64() != b.Head.E || h.Hash() != b.Head.ExecutionHash || h.Root != b.Head.ExecutionRoot || h.ParentHash != prev.Head.ExecutionHash || b.Head.E != prev.Head.E+1 {
		return empty, errors.Join(errIncompleteBlock, errors.New("execution header differs from common head"))
	}
	if h.RequestsHash == nil || *h.RequestsHash != types.CalcRequestsHash(b.Requests) {
		return empty, errors.Join(errIncompleteBlock, errors.New("execution request opening mismatch"))
	}
	return protocol.OutboxFromRequests(b.Requests, domain)
}

func checkCheckpoint(c, previous protocol.OutboxCheckpoint, root bridge.RootIdentity) error {
	if c.Present {
		if c.Count != root.RootGlobalCount || c.Root != root.Root {
			return errors.New("outbox checkpoint root/count mismatch")
		}
	} else if root.RootGlobalCount != 0 || previous.Present {
		return errors.New("missing Outbox checkpoint")
	}
	return nil
}

func blockContents(b *metisrpc.OutboxBlock) (types.Receipts, types.Transactions, error) {
	receipts := make(types.Receipts, len(b.Receipts))
	for i, raw := range b.Receipts {
		r := new(types.Receipt)
		if err := r.UnmarshalBinary(raw); err != nil {
			return nil, nil, err
		}
		receipts[i] = r
	}
	if types.DeriveSha(receipts, trie.NewStackTrie(nil)) != b.Header.ReceiptHash {
		return nil, nil, errors.New("receipt trie root mismatch")
	}
	txs := make(types.Transactions, len(b.Transactions))
	for i, raw := range b.Transactions {
		txs[i] = new(types.Transaction)
		if err := txs[i].UnmarshalBinary(raw); err != nil {
			return nil, nil, err
		}
	}
	return receipts, txs, nil
}

// receiptBlock binds raw trie values to their authenticated containing block.
// Log metadata from RPC is not part of the receipt trie.
type receiptBlock struct {
	hash         common.Hash
	transactions types.Transactions
	receipts     types.Receipts
}

type blockTree struct {
	batch         *pebble.Batch
	root          *bridge.RootIdentity
	frontier      *imt.Frontier
	domain        bridge.SourceDomain
	height        uint64
	dirty, sealed bool
}

func (t *blockTree) recordEpoch() error {
	t.root.Root = t.frontier.Root(t.root.EpochCount)
	raw, err := json.Marshal(t.root)
	if err != nil {
		return err
	}
	return t.batch.Set(binary.BigEndian.AppendUint64(domainKey("tree/epoch/", t.root.SourceDomain, t.root.Epoch), t.height), raw, nil)
}
func appendReceipts(batch *pebble.Batch, root *bridge.RootIdentity, frontier *imt.Frontier, events receiptBlock, domain bridge.SourceDomain, id common.Hash, capacity uint64, outbox common.Address, height uint64) error {
	if root.SourceDomain == (common.Hash{}) {
		*root = bridge.RootIdentity{SourceDomain: id, OutboxInstanceId: domain.OutboxInstanceId, BridgeVersion: domain.BridgeVersion, EpochCapacity: capacity}
		*frontier = imt.Frontier{}
		root.Root = frontier.Root(0)
	} else if root.SourceDomain != id || root.OutboxInstanceId != domain.OutboxInstanceId || root.BridgeVersion != domain.BridgeVersion || root.EpochCapacity != capacity {
		return errors.New("indexed Outbox instance changed")
	}
	t := blockTree{batch: batch, root: root, frontier: frontier, domain: domain, height: height}
	var logIndex uint64
	for i, r := range events.receipts {
		for _, log := range r.Logs {
			at := logIndex
			logIndex++
			if log.Address != outbox || len(log.Topics) == 0 {
				continue
			}
			if r.Status != types.ReceiptStatusSuccessful {
				return errors.New("failed transaction emitted an Outbox log")
			}
			var err error
			switch log.Topics[0] {
			case sealID:
				err = t.seal(log)
			case bridge.MessageAppendedID:
				if i >= len(events.transactions) {
					return errors.New("missing Outbox append transaction")
				}
				err = t.append(log, AppendReceipt{
					BlockHash: events.hash, TransactionHash: events.transactions[i].Hash(),
					TransactionIndex: uint64(i), LogIndex: at,
				})
			}
			if err != nil {
				return err
			}
		}
		if t.sealed {
			return errors.New("outbox epoch seal without successor append")
		}
	}
	if t.dirty {
		return t.recordEpoch()
	}
	return nil
}

func (t *blockTree) seal(log *types.Log) error {
	r := t.root
	expected := t.frontier.Root(r.EpochCount)
	if t.sealed || r.EpochCount != r.EpochCapacity || len(log.Topics) != 2 || log.Topics[1] != common.BigToHash(new(big.Int).SetUint64(r.Epoch)) || len(log.Data) != 32 || common.Hash(log.Data) != expected {
		return errors.New("invalid Outbox epoch seal")
	}
	t.sealed = true
	return nil
}

func (t *blockTree) append(log *types.Log, receipt AppendReceipt) error {
	r := t.root
	env, commit, raw, err := bridge.DecodeAppendLog(t.domain, log.Topics, log.Data)
	if err != nil {
		return err
	}
	if env.SourceNonce != r.RootGlobalCount || env.SourceDomain != r.SourceDomain || env.SourceNonce == math.MaxUint64 {
		return errors.New("outbox message identity mismatch")
	}
	if err = t.batch.Set(domainKey("tree/envelope/", r.SourceDomain, env.SourceNonce), raw, nil); err != nil {
		return err
	}
	receipt.FeeVersion, receipt.FeeAmount = env.FeeVersion, env.FeeAmount
	price, err := rlp.EncodeToBytes(receipt)
	if err != nil {
		return err
	}
	if err = t.batch.Set(append([]byte("tree/receipt/"), commit.MessageID[:]...), price, nil); err != nil {
		return err
	}
	loc := binary.BigEndian.AppendUint64(bytes.Clone(r.SourceDomain[:]), env.SourceNonce)
	if err = t.batch.Set(append([]byte("tree/message-id/"), commit.MessageID[:]...), loc, nil); err != nil {
		return err
	}
	if err = t.rollover(env.SourceNonce); err != nil {
		return err
	}
	t.frontier.Append(r.EpochCount, commit.Leaf, func(level uint8, node common.Hash) {
		if err == nil {
			// Pebble's append merger preserves node order within and across commits.
			// A subsequent Accepted count selects its exact historical byte prefix.
			at := (r.EpochCount >> level) / imt.TileCapacity
			err = t.batch.Merge(tileKey(r.SourceDomain, r.Epoch, level, at), node[:], nil)
		}
	})
	if err != nil {
		return err
	}
	r.EpochCount++
	r.RootGlobalCount++
	t.dirty = true
	return nil
}

func (t *blockTree) rollover(nonce uint64) error {
	r := t.root
	if r.EpochCount != r.EpochCapacity {
		return nil
	}
	if !t.sealed {
		return errors.New("missing Outbox epoch seal")
	}
	t.sealed = false
	if t.dirty {
		if err := t.recordEpoch(); err != nil {
			return err
		}
	}
	r.Epoch++
	r.EpochStartNonce = nonce
	r.EpochCount = 0
	*t.frontier = imt.Frontier{}
	return nil
}

func bytesList[T ~[]byte](values []T) [][]byte {
	out := make([][]byte, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func (x *Index) save(p position) error {
	b := x.db.NewBatch()
	defer func() { _ = b.Close() }()
	return x.commit(p, b)
}
func (x *Index) commit(p position, b *pebble.Batch) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err = b.Set(cursorKey, raw, nil); err != nil {
		return err
	}
	raw, err = json.Marshal(p.Snapshot)
	if err != nil {
		return err
	}
	if err = b.Set(heightKey(p.Head.H), raw, nil); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}
