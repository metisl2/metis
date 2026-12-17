package txmanager

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

type retainedChain struct {
	Chain
	first, consumed uint64
	heights         map[common.Hash]uint64
	tx              *types.Transaction
}

func (c retainedChain) HeaderByNumber(_ context.Context, n *big.Int) (*types.Header, error) {
	h := &types.Header{Number: n}
	c.heights[h.Hash()] = n.Uint64()
	return h, nil
}

func (c retainedChain) NonceAtHash(_ context.Context, _ common.Address, hash common.Hash) (uint64, error) {
	height := c.heights[hash]
	if height < c.first {
		return 0, errors.New("state pruned")
	}
	if height >= c.consumed {
		return 8, nil
	}
	return 7, nil
}

func (c retainedChain) BlockByNumber(_ context.Context, n *big.Int) (*types.Block, error) {
	b := types.NewBlockWithHeader(&types.Header{Number: n})
	if n.Uint64() == c.consumed && c.tx != nil {
		b = b.WithBody(types.Body{Transactions: []*types.Transaction{c.tx}})
	}
	return b, nil
}

func TestExternalNonceRetainedWindow(t *testing.T) {
	const height = 10_000_000
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	d := Domain{Sender: crypto.PubkeyToAddress(key.PublicKey), ChainID: big.NewInt(123), GenesisHeight: 100}
	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(d.ChainID), &types.DynamicFeeTx{Nonce: 7, ChainID: d.ChainID, To: &d.Sender})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		age, window uint64
	}{
		{"recent", 1, 128},
		{"exponential probe crosses cutoff", 10, 11},
		{"at head", 0, 1},
		{"first retained block", 10, 10},
		{"after genesis", height - 101, height - 100},
		{"older in window", 94, 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := retainedChain{tx: tx, first: height - tc.window, consumed: height - tc.age, heights: make(map[common.Hash]uint64)}
			m := Manager{chain: c, domain: d}
			block, found, err := m.consumingBlock(t.Context(), View{Block: &types.Header{Number: big.NewInt(height)}}, 7)
			if err != nil || block.NumberU64() != c.consumed || found.Hash() != tx.Hash() {
				t.Fatal("wrong consumption boundary", err)
			}
			if tc.age == 1 && len(c.heights) > 3 {
				t.Fatal("recent transaction required distant history", c.heights)
			}
		})
	}
	t.Run("older than retained history", func(t *testing.T) {
		c := retainedChain{tx: tx, first: height - 10, consumed: height - 11, heights: make(map[common.Hash]uint64)}
		m := Manager{chain: c, domain: d}
		if _, _, err := m.consumingBlock(t.Context(), View{Block: &types.Header{Number: big.NewInt(height)}}, 7); err == nil || !strings.Contains(err.Error(), "state pruned") {
			t.Fatal(err)
		}
	})
}
