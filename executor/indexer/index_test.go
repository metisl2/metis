package indexer

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
)

func TestMissingFinalityCannotAdvanceIndex(t *testing.T) {
	x, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	var missing l1sync.FinalizedAccepted
	if _, err = x.SyncAccepted(t.Context(), nil, missing); err == nil || errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatalf("missing evidence must not authorize catch-up or freeze publication: %v", err)
	}
	if err = (Snapshot{}).MatchFinalized(missing); err == nil || errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatalf("empty evidence matched a snapshot or reported a finality conflict: %v", err)
	}
}

type receiptCase struct {
	metisOutbox
	root, leaf common.Hash
	base       position
	block      func(common.Hash) *metisrpc.OutboxBlock
}

func indexCase(t *testing.T) receiptCase {
	t.Helper()
	b, err := os.ReadFile("../../spec/testvectors/bridge/generic.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Canonical hexutil.Bytes
		Event     struct {
			Data   hexutil.Bytes
			Topics []common.Hash
		}
	}
	if err = json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	hash := func(n int64) common.Hash { return common.BigToHash(big.NewInt(n)) }
	domain := bridge.SourceDomain{SourceChainId: big.NewInt(1), TargetChainId: big.NewInt(3), SourceNetworkInstanceId: hash(2), TargetNetworkInstanceId: hash(4), OutboxInstanceId: hash(5), BridgeVersion: 1, Direction: bridge.MetisToEthereum}
	id, err := domain.Hash()
	if err != nil {
		t.Fatal(err)
	}
	// Reuse the cross-language M→E envelope, now at the first nonce.
	raw := cases[1].Canonical

	_, _, commit, err := bridge.DecodeGeneric(domain, 0, raw)
	if err != nil {
		t.Fatal(err)
	}
	data := cases[1].Event.Data

	outbox := common.HexToAddress("0x01")
	receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{{Address: outbox, Topics: []common.Hash{bridge.MessageAppendedID, commit.MessageID, {}, cases[1].Event.Topics[3]}, Data: data}}}
	rawReceipt, err := receipt.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	root := commit.Leaf

	var base position
	base.Head = protocol.Head{ExecutionHash: hash(42)}
	tx := types.NewTx(&types.LegacyTx{Gas: 21000})
	txBytes, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	getBlock := func(checkpointRoot common.Hash) *metisrpc.OutboxBlock {
		req := make([]byte, 97)
		req[0] = protocol.OutboxRequestType
		copy(req[1:], id[:])
		copy(req[33:], checkpointRoot[:])
		binary.BigEndian.PutUint64(req[89:], 1)
		requests := [][]byte{req}
		requestsHash := types.CalcRequestsHash(requests)
		header := &types.Header{Number: big.NewInt(1), ParentHash: base.Head.ExecutionHash, TxHash: types.DeriveSha(types.Transactions{tx}, trie.NewStackTrie(nil)), ReceiptHash: types.DeriveSha(types.Receipts{receipt}, trie.NewStackTrie(nil)), RequestsHash: &requestsHash}
		return &metisrpc.OutboxBlock{Head: protocol.Head{H: 1, E: 1, ExecutionHash: header.Hash()}, Parent: base.Head, Header: header, Receipts: []hexutil.Bytes{rawReceipt}, Transactions: []hexutil.Bytes{txBytes}, Requests: requests}
	}
	return receiptCase{metisOutbox{domain: domain, id: id, capacity: 3, outbox: outbox}, root, commit.Leaf, base, getBlock}
}

func TestAtomicReceiptIndex(t *testing.T) {
	f := indexCase(t)
	id, root, base, getBlock := f.id, f.root, f.base, f.block
	dir := t.TempDir()
	x, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = x.save(base); err != nil {
		t.Fatal(err)
	}
	// Recommit changed requests so the semantic checks run after the header check.
	withRequests := func(requests [][]byte) *metisrpc.OutboxBlock {
		b := getBlock(root)
		b.Requests = requests
		*b.Header.RequestsHash = types.CalcRequestsHash(requests)
		b.Head.ExecutionHash = b.Header.Hash()
		return b
	}
	for _, tc := range []struct {
		name, reason string
		block        func() *metisrpc.OutboxBlock
	}{
		{"wrong execution height", "execution header differs", func() *metisrpc.OutboxBlock { b := getBlock(root); b.Head.E++; return b }},
		{"wrong execution root", "execution header differs", func() *metisrpc.OutboxBlock { b := getBlock(root); b.Head.ExecutionRoot[0] ^= 1; return b }},
		{"wrong execution hash", "execution header differs", func() *metisrpc.OutboxBlock { b := getBlock(root); b.Header.Time++; return b }},
		{"wrong root", "checkpoint root/count mismatch", func() *metisrpc.OutboxBlock { return getBlock(common.HexToHash("0x63")) }},
		{"missing receipt", "receipt trie root mismatch", func() *metisrpc.OutboxBlock { b := getBlock(root); b.Receipts = nil; return b }},
		{"missing transaction", "transaction trie mismatch", func() *metisrpc.OutboxBlock { b := getBlock(root); b.Transactions = nil; return b }},
		{"wrong request", "execution request opening mismatch", func() *metisrpc.OutboxBlock { b := getBlock(root); b.Requests = nil; return b }},
		{"wrong domain", "invalid Outbox checkpoint request", func() *metisrpc.OutboxBlock {
			requests := getBlock(root).Requests
			requests[0][1] ^= 1
			return withRequests(requests)
		}},
		{"missing checkpoint", "missing Outbox checkpoint", func() *metisrpc.OutboxBlock { return withRequests(nil) }},
		{"skipped height", "noncontiguous common head", func() *metisrpc.OutboxBlock { b := getBlock(root); b.Head.H++; return b }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := x.apply(base, tc.block(), f.metisOutbox, nil); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatal(err)
			}
			p, err := x.cursor()
			if err != nil || p != base {
				t.Fatal("failure advanced index", err)
			}
			if _, err = x.Envelope(id, 0); !errors.Is(err, pebble.ErrNotFound) {
				t.Fatal("failure persisted envelope", err)
			}
			if _, err = x.Message(f.leaf); !errors.Is(err, pebble.ErrNotFound) {
				t.Fatal("failure exposed source receipt", err)
			}
			if _, err = x.get(append([]byte("tree/receipt/"), f.leaf[:]...)); !errors.Is(err, pebble.ErrNotFound) {
				t.Fatal("failure persisted source receipt", err)
			}
		})
	}
	block := getBlock(root)
	accepted := protocol.OutboxCheckpoint{Present: true, Identity: id, Count: 1, Root: root}
	wrong := accepted
	wrong.Root[0] ^= 1
	rejectMismatch := func(parent position, b *metisrpc.OutboxBlock) {
		t.Helper()
		if err := x.apply(parent, b, f.metisOutbox, &wrong); err == nil || !strings.Contains(err.Error(), "differs from Accepted") {
			t.Fatal("wrong Accepted checkpoint", err)
		}
		if p, err := x.cursor(); err != nil || p != parent {
			t.Fatal("checkpoint mismatch advanced cursor", err)
		}
		if _, err := x.At(b.Head.H); !errors.Is(err, pebble.ErrNotFound) {
			t.Fatal("checkpoint mismatch persisted snapshot", err)
		}
	}
	rejectMismatch(base, block)
	if _, err = x.Envelope(id, 0); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("checkpoint mismatch persisted envelope", err)
	}
	if err = x.apply(base, block, f.metisOutbox, &accepted); err != nil {
		t.Fatal(err)
	}
	if err = x.Close(); err != nil {
		t.Fatal(err)
	}
	x, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	p, err := x.cursor()
	if err != nil || p.Head != block.Head || p.Root.Root != root {
		t.Fatal(p, err)
	}
	msg, err := x.Message(f.leaf)
	if err != nil || msg.MessageID != f.leaf || msg.SourceDomain != id || msg.SourceNonce != 0 {
		t.Fatal("missing indexed source message after reopen", msg, err)
	}
	tx := types.NewTx(&types.LegacyTx{Gas: 21000})
	if r := msg.Receipt; r.BlockHash != block.Head.ExecutionHash || r.TransactionHash != tx.Hash() || r.TransactionIndex != 0 || r.LogIndex != 0 || r.FeeVersion != 9 || r.FeeAmount.Cmp(big.NewInt(10)) != 0 {
		t.Fatal("wrong source occurrence or charge", r)
	}
	nodes, err := x.Tile(id, 0, 1, 0, 0)
	if err != nil || !bytes.Equal(nodes, f.leaf[:]) {
		t.Fatal(nodes, err)
	}
	old, err := x.At(1)
	if err != nil || old != p.Snapshot {
		t.Fatal(old, err)
	}
	for _, height := range []uint64{1, 2, math.MaxUint64} {
		r, at, err := x.EpochAt(id, 0, height)
		if err != nil || r != p.Root || at != 1 {
			t.Fatal("indexed append height", height, r, at, err)
		}
	}
	if _, _, err = x.EpochAt(id, 0, 0); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("opened unpublished future epoch", err)
	}
	cl := &metisrpc.OutboxBlock{Head: p.Head, Parent: p.Head}
	cl.Head.H++
	changed := *cl
	changed.Head.ExecutionRoot[0] ^= 1
	if err = x.apply(p, &changed, f.metisOutbox, &accepted); err == nil || !strings.Contains(err.Error(), "CL-only Outbox changed") {
		t.Fatal("CL-only block changed the inherited execution root", err)
	}
	rejectMismatch(p, cl)
	if err = x.apply(p, cl, f.metisOutbox, &accepted); err != nil {
		t.Fatal(err)
	}
	next, err := x.At(2)
	if err != nil || next.Checkpoint != p.Checkpoint || next.Root != old.Root {
		t.Fatal(next, err)
	}
}

// RPC may return a header with a truncated receipt list after pruning.
type receiptRPC struct{ block *metisrpc.OutboxBlock }

func (r receiptRPC) GetCommonHead(hexutil.Uint64) protocol.Head          { return r.block.Head }
func (r receiptRPC) GetOutboxBlock(hexutil.Uint64) *metisrpc.OutboxBlock { return r.block }

func TestIncompletePrimaryReceiptRecoveredFromArchive(t *testing.T) {
	f := indexCase(t)
	complete := f.block(f.root)
	complete.Header.Difficulty = new(big.Int)
	complete.Head.ExecutionHash = complete.Header.Hash()
	serve := func(b *metisrpc.OutboxBlock) *gethrpc.Client {
		server := gethrpc.NewServer()
		if err := server.RegisterName("metis", receiptRPC{b}); err != nil {
			t.Fatal(err)
		}
		client := gethrpc.DialInProc(server)
		t.Cleanup(server.Stop)
		t.Cleanup(client.Close)
		return client
	}
	for _, tc := range []struct {
		name     string
		truncate func(*metisrpc.OutboxBlock)
	}{
		{"receipts", func(b *metisrpc.OutboxBlock) { b.Receipts = nil }},
		{"parent", func(b *metisrpc.OutboxBlock) { b.Parent = protocol.Head{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			partial := *complete
			tc.truncate(&partial)
			x, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = x.Close() }()
			if err = x.save(f.base); err != nil {
				t.Fatal(err)
			}
			s := commonSource{primary: serve(&partial), tip: complete.Head}
			install := func() error {
				return s.install(t.Context(), 1, func(b *metisrpc.OutboxBlock) error {
					return x.apply(f.base, b, f.metisOutbox, nil)
				})
			}
			if err = install(); !errors.Is(err, errIncompleteBlock) {
				t.Fatal(err)
			}
			if p, e := x.cursor(); e != nil || p != f.base {
				t.Fatal("truncated response advanced cursor", e)
			}
			s.archive = serve(complete)
			if err = install(); err != nil {
				t.Fatal(err)
			}
			if p, e := x.cursor(); e != nil || p.Head != complete.Head || p.Root.Root != f.root {
				t.Fatal("archive did not restore the authenticated root", e)
			}
		})
	}
}

func TestIndexedReceiptPositions(t *testing.T) {
	f := indexCase(t)
	b := f.block(f.root)
	receipts, txs, err := blockContents(b)
	if err != nil {
		t.Fatal(err)
	}
	first := receipts[0].Logs[0]
	// RPC metadata is outside the trie. Reconstruct every coordinate from
	// authenticated order, counting logs from other contracts too.
	first.BlockHash, first.TxHash, first.Index, first.TxIndex = common.Hash{1}, common.Hash{2}, 99, 99
	_, _, envelope, err := bridge.DecodeAppendLog(f.domain, first.Topics, first.Data)
	if err != nil {
		t.Fatal(err)
	}
	_, next, err := bridge.DecodeAppended(f.domain, 1, envelope)
	if err != nil {
		t.Fatal(err)
	}
	second := *first
	second.Topics = append([]common.Hash(nil), first.Topics...)
	second.Topics[1] = next.MessageID
	second.Topics[2][31] = 1
	second.Data = bytes.Clone(first.Data)
	second.Data[95] = 10 // a new fee version can make the service free
	clear(second.Data[96:128])
	receipts[0].Logs = append(receipts[0].Logs, &second)
	receipts = append(types.Receipts{{Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{{Address: common.Address{1}}}}}, receipts...)
	txs = append(types.Transactions{types.NewTx(&types.LegacyTx{Gas: 30000})}, txs...)
	b.Header.TxHash = types.DeriveSha(txs, trie.NewStackTrie(nil))
	b.Header.ReceiptHash = types.DeriveSha(receipts, trie.NewStackTrie(nil))
	events := receiptBlock{b.Header.Hash(), txs, receipts}

	x, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	index := func() error {
		batch := x.db.NewBatch()
		defer func() { _ = batch.Close() }()
		if err := appendReceipts(batch, new(bridge.RootIdentity), new(imt.Frontier), events, f.domain, f.id, f.capacity, f.outbox, 1); err != nil {
			return err
		}
		return batch.Commit(pebble.Sync)
	}
	receipts[1].Status = types.ReceiptStatusFailed
	if index() == nil {
		t.Fatal("indexed a reverted source transaction")
	}
	receipts[1].Status = types.ReceiptStatusSuccessful
	if err = index(); err != nil {
		t.Fatal(err)
	}
	for i, id := range []common.Hash{f.leaf, next.MessageID} {
		msg, err := x.Message(id)
		if err != nil || msg.SourceNonce != uint64(i) || !bytes.Equal(msg.Envelope, envelope) {
			t.Fatal("source preimage lost", msg, err)
		}
		r := msg.Receipt
		if r.BlockHash != events.hash || r.TransactionHash != txs[1].Hash() || r.TransactionIndex != 1 || r.LogIndex != uint64(i+1) || r.FeeVersion != uint64(9+i) || r.FeeAmount.Cmp(big.NewInt(int64(10-10*i))) != 0 {
			t.Fatal("wrong source occurrence or service charge", r)
		}
	}
}
