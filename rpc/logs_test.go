package rpc

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/filtermaps"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/storage"
)

type logHistoryDB struct {
	ethdb.Database
	receiptReads  atomic.Uint64
	receiptChecks atomic.Uint64
}

func receiptKey(key []byte) bool {
	// Geth stores receipt lists at 'r' + uint64 height + block hash.
	return len(key) == 1+8+common.HashLength && key[0] == 'r'
}

func (db *logHistoryDB) Get(key []byte) ([]byte, error) {
	if receiptKey(key) {
		db.receiptReads.Add(1)
	}
	return db.Database.Get(key)
}

func (db *logHistoryDB) Has(key []byte) (bool, error) {
	if receiptKey(key) {
		db.receiptChecks.Add(1)
	}
	return db.Database.Has(key)
}

type logHistory struct {
	execution.PublishedHeaders
	db   *logHistoryDB
	head uint64
}

func (h *logHistory) Config() *params.ChainConfig { return params.AllEthashProtocolChanges }
func (h *logHistory) ExecutionHeight() uint64     { return h.head }
func (h *logHistory) GetHeader(hash common.Hash, e uint64) *types.Header {
	return rawdb.ReadHeader(h.db, hash, e)
}
func (h *logHistory) GetHeaderByNumber(e uint64) *types.Header {
	return h.GetHeader(h.GetCanonicalHash(e), e)
}
func (h *logHistory) GetCanonicalHash(e uint64) common.Hash {
	return rawdb.ReadCanonicalHash(h.db, e)
}
func (h *logHistory) GetRawReceipts(hash common.Hash, e uint64) types.Receipts {
	receipts, _, _ := h.chain().RawBlockReceipts(h.GetHeader(hash, e))
	return receipts
}
func (h *logHistory) GetReceiptsByHash(hash common.Hash) types.Receipts {
	e, _ := rawdb.ReadHeaderNumber(h.db, hash)
	receipts, _, _ := h.chain().BlockReceipts(h.GetHeader(hash, e))
	return receipts
}
func (h *logHistory) chain() execution.Chain {
	return execution.NewChain(h, storage.NewExecution(h.db, nil), nil, 0, testkeys.Schedule)
}

type logRPCView struct {
	historyView
	chain   execution.Chain
	matcher func() filtermaps.MatcherBackend
}

func (v logRPCView) ExecutionHistory() execution.History { return v.chain.History }
func (v logRPCView) NewLogMatcher() filtermaps.MatcherBackend {
	if v.matcher == nil {
		return nil
	}
	return v.matcher()
}

func logFixture(t testing.TB, head, stride uint64) (*logHistory, filters.FilterCriteria) {
	t.Helper()
	db := &logHistoryDB{Database: rawdb.NewMemoryDatabase()}
	t.Cleanup(func() { _ = db.Close() })
	addresses := []common.Address{{1}, {2}}
	topics := []common.Hash{{1}, {2}}
	var parent common.Hash
	for e := uint64(0); e <= head; e++ {
		header := &types.Header{Number: new(big.Int).SetUint64(e), ParentHash: parent, Difficulty: new(big.Int), Time: e + 100}
		var body types.Body
		var receipts types.Receipts
		if e > 0 {
			var hit common.Address
			if e%stride == 1 {
				hit = addresses[0]
			}
			if e%stride == 0 {
				hit = addresses[1]
			}
			for tx := range 2 {
				body.Transactions = append(body.Transactions, types.NewTx(&types.LegacyTx{Nonce: e*2 + uint64(tx), To: &addresses[0]}))
			}
			receipts = types.Receipts{
				{Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{{Address: addresses[0], Topics: topics[:1]}}},
				{Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{{Address: hit, Topics: []common.Hash{{3}, topics[e%2]}, Data: []byte{byte(e)}}}},
			}
			for _, receipt := range receipts {
				receipt.Bloom = types.CreateBloom(receipt)
			}
		}
		block := types.NewBlock(header, &body, receipts, trie.NewStackTrie(nil))
		parent = block.Hash()
		rawdb.WriteBlock(db, block)
		rawdb.WriteCanonicalHash(db, parent, e)
		rawdb.WriteReceipts(db, parent, e, receipts)
	}
	return &logHistory{db: db, head: head}, filters.FilterCriteria{
		FromBlock: big.NewInt(1), ToBlock: new(big.Int).SetUint64(head), Addresses: addresses,
		Topics: [][]common.Hash{nil, topics},
	}
}

func (h *logHistory) startIndex(t testing.TB, cutoff, head uint64) *filtermaps.FilterMaps {
	t.Helper()
	view := filtermaps.NewChainView(h, head, h.GetCanonicalHash(head))
	index, err := filtermaps.NewFilterMaps(h.db, view, cutoff, 0, filtermaps.DefaultParams, filtermaps.Config{})
	if err != nil {
		t.Fatal(err)
	}
	index.Start()
	t.Cleanup(index.Stop)
	index.WaitIdle()
	return index
}

type logSyncProbe struct {
	filtermaps.MatcherBackend
	syncs      int
	afterFirst func(filtermaps.SyncRange)
	update     func(filtermaps.SyncRange) filtermaps.SyncRange
}

func (m *logSyncProbe) SyncLogIndex(ctx context.Context) (filtermaps.SyncRange, error) {
	coverage, err := m.MatcherBackend.SyncLogIndex(ctx)
	m.syncs++
	if err == nil {
		switch {
		case m.syncs == 1 && m.afterFirst != nil:
			m.afterFirst(coverage)
		case m.syncs == 2 && m.update != nil:
			coverage = m.update(coverage)
		}
	}
	return coverage, err
}

func TestFilterMapsLogs(t *testing.T) {
	history, criteria := logFixture(t, 8, 3)
	view := logRPCView{chain: history.chain()}
	api := ethAPI{read: func() historyView { return view }}
	want, err := api.GetLogs(t.Context(), criteria)
	if err != nil || len(want) != 5 {
		t.Fatalf("scan results: %+v (%v)", want, err)
	}
	for i, block := range []uint64{1, 3, 4, 6, 7} {
		log := want[i]
		hash := history.GetCanonicalHash(block)
		tx := rawdb.ReadBody(history.db, hash, block).Transactions[1].Hash()
		expected := &types.Log{
			Address: criteria.Addresses[0], Topics: []common.Hash{{3}, criteria.Topics[1][block%2]}, Data: []byte{byte(block)},
			BlockNumber: block, BlockHash: hash, BlockTimestamp: block + 100, TxHash: tx, TxIndex: 1, Index: 1,
		}
		if block%3 == 0 {
			expected.Address = criteria.Addresses[1]
		}
		if !reflect.DeepEqual(log, expected) {
			t.Fatalf("log %d: %+v, want %+v", i, log, expected)
		}
	}

	// The index covers [3, 6]. Matching blocks 1 and 7 require the scan.
	index := history.startIndex(t, 2, 6)
	otherHistory, _ := logFixture(t, 6, 4)
	for _, tc := range []struct {
		name   string
		update func(filtermaps.SyncRange) filtermaps.SyncRange
	}{
		{name: "mixed coverage"},
		{name: "coverage invalidated", update: func(r filtermaps.SyncRange) filtermaps.SyncRange {
			r.ValidBlocks = common.NewRange[uint64](4, 3)
			return r
		}},
		{name: "different canonical hash", update: func(r filtermaps.SyncRange) filtermaps.SyncRange {
			r.IndexedView = filtermaps.NewChainView(otherHistory, 6, otherHistory.GetCanonicalHash(6))
			return r
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			matcher := &logSyncProbe{MatcherBackend: index.NewMatcherBackend(), update: tc.update}
			view.matcher = func() filtermaps.MatcherBackend { return matcher }
			history.db.receiptReads.Store(0)
			got, err := api.GetLogs(t.Context(), criteria)
			if err != nil || !reflect.DeepEqual(got, want) || matcher.syncs != 2 {
				t.Fatalf("results %+v (%v), syncs %d", got, err, matcher.syncs)
			}
			if reads := history.db.receiptReads.Load(); (reads < history.head) != (tc.update == nil) {
				t.Fatalf("unexpected scan coverage: %d receipt reads", reads)
			}
		})
	}

	view.matcher = func() filtermaps.MatcherBackend { return index.NewMatcherBackend() }
	for _, topic := range []common.Hash{{2}, {99}} {
		query := criteria
		query.Addresses = nil
		query.Topics = [][]common.Hash{nil, {topic}}
		want, err := scanLogs(t.Context(), view.chain.History, 1, 8, []*types.Log{}, query)
		if err != nil {
			t.Fatal(err)
		}
		got, err := api.GetLogs(t.Context(), query)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("topic %s: %+v, want %+v (%v)", topic, got, want, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	view.matcher = func() filtermaps.MatcherBackend {
		return &logSyncProbe{MatcherBackend: index.NewMatcherBackend(), update: func(r filtermaps.SyncRange) filtermaps.SyncRange {
			cancel()
			return r
		}}
	}
	if got, err := api.GetLogs(ctx, criteria); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled search returned %+v (%v)", got, err)
	}

	view.matcher = func() filtermaps.MatcherBackend { return index.NewMatcherBackend() }
	for _, block := range []uint64{3, 8} {
		hash := history.GetCanonicalHash(block)
		receipts := rawdb.ReadRawReceipts(history.db, hash, block)
		rawdb.DeleteReceipts(history.db, hash, block)
		if got, err := api.GetLogs(t.Context(), criteria); got != nil || err == nil || !strings.Contains(err.Error(), "receipts unavailable") {
			t.Fatalf("missing receipts at %d returned %+v (%v)", block, got, err)
		}
		rawdb.WriteReceipts(history.db, hash, block, receipts)
	}
	rawdb.DeleteHeader(history.db, history.GetCanonicalHash(8), 8)
	if got, err := api.GetLogs(t.Context(), criteria); got != nil || err == nil || !strings.Contains(err.Error(), "header unavailable") {
		t.Fatalf("missing header returned %+v (%v)", got, err)
	}
}

func TestFilterMapsMissingBody(t *testing.T) {
	history, criteria := logFixture(t, 4, 3)
	rawdb.DeleteBody(history.db, history.GetCanonicalHash(3), 3)
	index := history.startIndex(t, 0, 4)
	view := logRPCView{
		chain:   history.chain(),
		matcher: func() filtermaps.MatcherBackend { return index.NewMatcherBackend() },
	}
	api := ethAPI{read: func() historyView { return view }}
	if got, err := api.GetLogs(t.Context(), criteria); got != nil || err == nil || !strings.Contains(err.Error(), "receipts unavailable") {
		t.Fatalf("missing block body returned %+v (%v)", got, err)
	}
}

func TestFilterMapsMissingNonmatchingBlock(t *testing.T) {
	history, criteria := logFixture(t, 8, 3)
	index := history.startIndex(t, 0, 8)
	view := logRPCView{
		chain:   history.chain(),
		matcher: func() filtermaps.MatcherBackend { return index.NewMatcherBackend() },
	}
	api := ethAPI{read: func() historyView { return view }}
	criteria.Addresses = []common.Address{{99}}
	criteria.Topics = nil
	if logs, err := api.GetLogs(t.Context(), criteria); err != nil || logs == nil || len(logs) != 0 {
		t.Fatalf("nonmatching query returned %+v (%v)", logs, err)
	}

	const height = 5
	hash := history.GetCanonicalHash(height)
	header := history.GetHeader(hash, height)
	body := rawdb.ReadBody(history.db, hash, height)
	receipts := rawdb.ReadRawReceipts(history.db, hash, height)
	for _, tc := range []struct {
		name    string
		remove  func()
		restore func()
		want    string
	}{
		{"header", func() { rawdb.DeleteHeader(history.db, hash, height) }, func() { rawdb.WriteHeader(history.db, header) }, "header unavailable"},
		{"body", func() { rawdb.DeleteBody(history.db, hash, height) }, func() { rawdb.WriteBody(history.db, hash, height, body) }, "receipts unavailable"},
		{"receipts", func() { rawdb.DeleteReceipts(history.db, hash, height) }, func() { rawdb.WriteReceipts(history.db, hash, height, receipts) }, "receipts unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.remove()
			defer tc.restore()
			if logs, err := api.GetLogs(t.Context(), criteria); logs != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("missing %s returned %+v (%v), want %s", tc.name, logs, err, tc.want)
			}
		})
	}
}

func TestFilterMapsPublicationInvalidatesCoverage(t *testing.T) {
	const oldHead = 6
	history, criteria := logFixture(t, 8, 3)
	criteria.ToBlock = nil
	index := history.startIndex(t, 0, oldHead)
	pinned := *history
	pinned.head = oldHead
	view := logRPCView{chain: pinned.chain()}
	api := ethAPI{read: func() historyView { return view }}
	want, err := api.GetLogs(t.Context(), criteria)
	if err != nil || len(want) != 4 || want[3].BlockNumber != oldHead {
		t.Fatalf("old view logs: %+v (%v)", want, err)
	}

	matcher := &logSyncProbe{
		MatcherBackend: index.NewMatcherBackend(),
		afterFirst: func(r filtermaps.SyncRange) {
			if r.IndexedBlocks.AfterLast() != oldHead+1 {
				t.Fatalf("initial coverage %v", r.IndexedBlocks)
			}
			// Appending a block replaces Geth's mutable head map while
			// this matcher still holds coverage for the old map.
			next := filtermaps.NewChainView(history, history.head, history.GetCanonicalHash(history.head))
			index.SetTarget(next, 0, 0)
			index.WaitIdle()
		},
		update: func(r filtermaps.SyncRange) filtermaps.SyncRange {
			if r.IndexedBlocks.AfterLast() != history.head+1 || !r.ValidBlocks.IsEmpty() {
				t.Fatalf("expected replacement coverage and invalidated old map: %+v", r)
			}
			return r
		},
	}
	view.matcher = func() filtermaps.MatcherBackend { return matcher }
	history.db.receiptReads.Store(0)
	got, err := api.GetLogs(t.Context(), criteria)
	if err != nil || !reflect.DeepEqual(got, want) || matcher.syncs != 2 || history.db.receiptReads.Load() < oldHead {
		t.Fatalf("old query did not scan on invalidation: %+v (%v), syncs %d, reads %d", got, err, matcher.syncs, history.db.receiptReads.Load())
	}

	view.chain = history.chain()
	view.matcher = func() filtermaps.MatcherBackend { return index.NewMatcherBackend() }
	got, err = api.GetLogs(t.Context(), criteria)
	if err != nil || len(got) != len(want)+1 || !reflect.DeepEqual(got[:len(want)], want) || got[len(want)].BlockNumber != 7 {
		t.Fatalf("new query omitted or duplicated a log: %+v (%v)", got, err)
	}
}

func BenchmarkSelectiveGetLogs(b *testing.B) {
	const blocks = 10_000
	history, criteria := logFixture(b, blocks, 1_000)
	index := history.startIndex(b, 0, blocks)
	for _, indexed := range []bool{false, true} {
		name := "scan"
		view := logRPCView{chain: history.chain()}
		if indexed {
			name = "filtermaps"
			view.matcher = func() filtermaps.MatcherBackend { return index.NewMatcherBackend() }
		}
		b.Run(name, func(b *testing.B) {
			api := ethAPI{read: func() historyView { return view }}
			b.ReportAllocs()
			history.db.receiptReads.Store(0)
			history.db.receiptChecks.Store(0)
			for b.Loop() {
				logs, err := api.GetLogs(b.Context(), criteria)
				if err != nil || len(logs) != 20 {
					b.Fatalf("expected 20 logs, got %d (%v)", len(logs), err)
				}
			}
			reads := history.db.receiptReads.Load()
			if indexed && reads >= uint64(b.N)*blocks {
				b.Fatal("indexed queries did not reduce receipt reads")
			}
			b.ReportMetric(float64(reads)/float64(b.N), "receipt-reads/op")
			b.ReportMetric(float64(history.db.receiptChecks.Load())/float64(b.N), "receipt-presence-checks/op")
		})
	}
}
