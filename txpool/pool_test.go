package txpool

import (
	"container/heap"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
)

func TestAccountOrderAtEqualTip(t *testing.T) {
	head := func(nonce uint64, data []byte) *accountHead {
		tx := types.NewTx(&types.LegacyTx{Nonce: nonce, Data: data})
		return &accountHead{tx: tx, tip: big.NewInt(3)}
	}
	long := head(0, []byte{1, 2})
	first, second := head(0, nil), head(1, nil)
	if first.tx.Hash().Cmp(second.tx.Hash()) > 0 {
		first, second = second, first
	}
	for _, q := range []accountHeap{{long, second, first}, {first, long, second}, {second, first, long}} {
		heap.Init(&q)
		for _, want := range []*accountHead{first, second, long} {
			if got := heap.Pop(&q).(*accountHead); got != want {
				t.Fatalf("got %s, want %s", got.tx.Hash(), want.tx.Hash())
			}
		}
	}
}
