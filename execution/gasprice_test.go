package execution

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/storage"
)

type gasPriceHeaders struct {
	PublishedHeaders
	head *types.Header
}

func (h gasPriceHeaders) CurrentHeader() *types.Header { return h.head }
func (h gasPriceHeaders) ExecutionHeight() uint64      { return h.head.Number.Uint64() }

func TestGasPricePinnedFallback(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	t.Cleanup(func() { _ = db.Close() })
	config := params.AllDevChainProtocolChanges
	oldHead := &types.Header{Number: new(big.Int), BaseFee: big.NewInt(100)}
	newHead := &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(200), ParentHash: oldHead.Hash()}
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	tip := big.NewInt(17)
	tx, err := types.SignNewTx(key, types.MakeSigner(config, newHead.Number, newHead.Time), &types.DynamicFeeTx{
		ChainID: config.ChainID, Gas: params.TxGas, GasFeeCap: big.NewInt(1000), GasTipCap: tip, To: &common.Address{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	block := types.NewBlockWithHeader(newHead).WithBody(types.Body{Transactions: []*types.Transaction{tx}})
	rawdb.WriteBlock(db, block)
	rawdb.WriteCanonicalHash(db, block.Hash(), block.NumberU64())
	last := newHead
	for _, height := range []int64{2, 3} {
		last = &types.Header{Number: big.NewInt(height), BaseFee: big.NewInt(300), ParentHash: last.Hash()}
		block := types.NewBlockWithHeader(last)
		rawdb.WriteBlock(db, block)
		rawdb.WriteCanonicalHash(db, block.Hash(), block.NumberU64())
	}

	store := storage.NewExecution(db, db)
	old := NewChain(gasPriceHeaders{head: oldHead}, store, nil, 0, testkeys.Schedule)
	newer := NewChain(gasPriceHeaders{head: newHead}, store, nil, 0, testkeys.Schedule)
	oldPrice := new(big.Int).Add(oldHead.BaseFee, big.NewInt(1_000_000))
	newPrice := new(big.Int).Add(newHead.BaseFee, tip)
	forward := NewChain(gasPriceHeaders{head: last}, store, nil, 0, testkeys.Schedule)
	forwardPrice := new(big.Int).Add(last.BaseFee, tip)
	for _, warm := range []bool{false, true} {
		name := "cold"
		if warm {
			name = "warm"
		}
		t.Run(name, func(t *testing.T) {
			oracle := NewGasPriceOracle(config)
			check := func(chain Chain, want *big.Int) {
				t.Helper()
				got, err := oracle.GasPrice(t.Context(), chain.History)
				if err != nil || got.Cmp(want) != 0 {
					t.Fatalf("gas price at E%d: got %v, want %v (%v)", chain.ExecutionHeight(), got, want, err)
				}
			}
			if warm {
				check(old, oldPrice)
			}
			// The old view was captured before publication, but the new quote finishes first.
			check(newer, newPrice)
			check(old, oldPrice)
			check(forward, forwardPrice)
		})
	}
}
