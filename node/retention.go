package node

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/core/rawdb"
)

const transactionIndexBatch = 32

// MaintainTransactionIndex moves the persisted lookup tail for published blocks.
// The caller holds the coordinator. Installation always indexes the new head.
func (n *Node) MaintainTransactionIndex(window uint64) (changed, more bool, err error) {
	first := n.image.Execution.Number + 1
	if n.historyBase != nil {
		first = n.historyBase.Head.E + 1
	}
	want := first
	if window > 0 && n.head.E >= window {
		want = max(first, n.head.E-window+1)
	}
	tail := first
	if saved := rawdb.ReadTxIndexTail(n.el); saved != nil {
		tail = *saved
	}
	if tail == want {
		return false, false, nil
	}

	batch := n.el.NewBatch()
	defer batch.Close()
	pruning := want > tail
	from, to := min(tail, want), max(tail, want)
	if pruning {
		to = from + min(to-from, transactionIndexBatch)
		tail = to
	} else {
		from = to - min(to-from, transactionIndexBatch)
		tail = from
	}
	for height := from; height < to; height++ {
		header := n.GetHeaderByNumber(height)
		if header == nil {
			return false, false, fmt.Errorf("transaction index source header %d unavailable", height)
		}
		block := rawdb.ReadBlock(n.el, header.Hash(), height)
		if block == nil {
			return false, false, fmt.Errorf("transaction index source body %d unavailable", height)
		}
		if pruning {
			for _, tx := range block.Transactions() {
				rawdb.DeleteTxLookupEntry(batch, tx.Hash())
			}
		} else {
			rawdb.WriteTxLookupEntriesByBlock(batch, block)
		}
	}
	rawdb.WriteTxIndexTail(batch, tail)
	if err := batch.Write(); err != nil {
		return false, false, err
	}
	return true, tail != want, n.el.SyncKeyValue()
}

type HistoryRanges struct {
	CLStateFrom, ELStateFrom, ProofFrom, TraceFrom uint64
	TransactionIndexFrom                           uint64
	LogIndexFrom, LogIndexTo                       *uint64
	FirstRecord, WitnessPrunedThrough              uint64
	SignaturePrunedThrough, HistoryPrunedThrough   uint64
}

func (n *History) StateScheme() string { return n.trie.Scheme() }

// Ranges reads the permanent CL/EL stores and the published state
// boundary. It needs neither the coordinator nor the retiring state trie.
func (n *History) Ranges() HistoryRanges {
	r := HistoryRanges{ELStateFrom: n.image.Execution.Number, ProofFrom: n.image.Execution.Number,
		TransactionIndexFrom: n.image.Execution.Number + 1, TraceFrom: n.image.Execution.Number + 1,
		FirstRecord: n.Records().FirstRecord()}
	if n.base != nil {
		r.CLStateFrom, r.ELStateFrom, r.ProofFrom, r.TraceFrom = n.base.Head.H, n.base.Head.E, n.base.Head.E, n.base.Head.E+1
	}
	if n.historyBase != nil {
		r.TransactionIndexFrom = n.historyBase.Head.E + 1
	}
	if tail := rawdb.ReadTxIndexTail(n.el); tail != nil {
		r.TransactionIndexFrom = *tail
	}
	if matcher := n.readView().NewLogMatcher(); matcher != nil {
		defer matcher.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if coverage, err := matcher.SyncLogIndex(ctx); err == nil && !coverage.IndexedBlocks.IsEmpty() {
			first, last := coverage.IndexedBlocks.First(), coverage.IndexedBlocks.Last()
			if first <= n.head.E {
				last = min(last, n.head.E)
				r.LogIndexFrom, r.LogIndexTo = &first, &last
			}
		}
	}
	if progress, err := n.HistoryProgress(); err == nil {
		r.HistoryPrunedThrough = progress.Through
	}
	if progress, err := n.SignatureProgress(); err == nil {
		r.SignaturePrunedThrough = progress.Through
	}
	if progress, err := n.WitnessPruneProgress(); err == nil {
		r.WitnessPrunedThrough = progress.Through
	}
	return r
}
