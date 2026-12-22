package execution

import (
	"context"
	"errors"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/gasprice"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/gethconfig"
	"github.com/metisl2/metis/storage"
)

const tipCacheSize = 32

type GasPriceOracle struct {
	oracle *gasprice.Oracle
	reader feeHistoryReader

	tipMu     sync.Mutex
	tipHeight uint64
	tips      *lru.Cache[common.Hash, *big.Int]
}

func NewGasPriceOracle(config *params.ChainConfig) *GasPriceOracle {
	reader := feeHistoryReader{config}
	return &GasPriceOracle{
		oracle: reader.newOracle(),
		reader: reader,
		tips:   lru.NewCache[common.Hash, *big.Int](tipCacheSize),
	}
}

type feeHistoryChainKey struct{}

func (o *GasPriceOracle) SuggestTipCap(ctx context.Context, c History) (*big.Int, error) {
	return o.suggestTipCap(ctx, c, c.CurrentHeader())
}

func (o *GasPriceOracle) suggestTipCap(ctx context.Context, c History, head *types.Header) (*big.Int, error) {
	if head == nil {
		return nil, storage.ErrHeaderUnavailable
	}
	hash, height := head.Hash(), head.Number.Uint64()
	if tip, ok := o.tips.Get(hash); ok {
		return new(big.Int).Set(tip), nil
	}
	o.tipMu.Lock()
	defer o.tipMu.Unlock()
	if tip, ok := o.tips.Get(hash); ok {
		return new(big.Int).Set(tip), nil
	}

	// Keep geth's rolling fallback for forward quotes. An uncached older view
	// uses the default seed, independent of any quotes from its descendants.
	sampler := o.oracle
	if height < o.tipHeight {
		sampler = o.reader.newOracle()
	}
	tip, err := sampler.SuggestTipCap(context.WithValue(ctx, feeHistoryChainKey{}, c))
	if err != nil {
		return nil, err
	}
	o.tipHeight = max(o.tipHeight, height)
	o.tips.Add(hash, tip)
	return new(big.Int).Set(tip), nil
}

func (o *GasPriceOracle) GasPrice(ctx context.Context, c History) (*big.Int, error) {
	head := c.CurrentHeader()
	tip, err := o.suggestTipCap(ctx, c, head)
	if err != nil {
		return nil, err
	}
	return tip.Add(tip, head.BaseFee), nil
}

func (o *GasPriceOracle) FeeHistory(ctx context.Context, c History, blocks uint64, last rpc.BlockNumber, percentiles []float64) (*big.Int, [][]*big.Int, []*big.Int, []float64, []*big.Int, []float64, error) {
	return o.oracle.FeeHistory(context.WithValue(ctx, feeHistoryChainKey{}, c), blocks, last, percentiles)
}

// The geth oracle passes the request context to its parallel history readers.
type feeHistoryReader struct {
	config *params.ChainConfig
}

func (r feeHistoryReader) newOracle() *gasprice.Oracle {
	return gasprice.NewOracle(r, gethconfig.GasPriceOracle, gethconfig.GasPriceFallback)
}

func (r feeHistoryReader) HeaderByNumber(ctx context.Context, number rpc.BlockNumber) (*types.Header, error) {
	c := ctx.Value(feeHistoryChainKey{}).(History)
	if number == rpc.LatestBlockNumber {
		return c.CurrentHeader(), nil
	}
	if number < 0 {
		return nil, errors.New("expected an installed execution height")
	}
	return c.InstalledHeader(uint64(number))
}

func (r feeHistoryReader) BlockByNumber(ctx context.Context, number rpc.BlockNumber) (*types.Block, error) {
	if number < 0 {
		return nil, errors.New("expected an installed execution height")
	}
	c := ctx.Value(feeHistoryChainKey{}).(History)
	height := uint64(number)
	if height < c.GenesisHeight() || height > c.ExecutionHeight() {
		return nil, nil
	}
	block := c.store.CanonicalBlock(height)
	if block == nil {
		return nil, storage.ErrBodyUnavailable
	}
	return block, nil
}

func (r feeHistoryReader) GetReceipts(ctx context.Context, hash common.Hash) (types.Receipts, error) {
	c := ctx.Value(feeHistoryChainKey{}).(History)
	h := c.GetHeaderByHash(hash)
	if h == nil {
		return nil, errors.New("unknown execution block")
	}
	receipts, _, err := c.BlockReceipts(h)
	return receipts, err
}

func (r feeHistoryReader) ChainConfig() *params.ChainConfig { return r.config }

// The tip oracle samples installed blocks and keys its cached price by head hash.
func (feeHistoryReader) SubscribeChainHeadEvent(chan<- core.ChainHeadEvent) event.Subscription {
	return nil
}
func (feeHistoryReader) Pending() (*types.Block, types.Receipts, *state.StateDB) {
	return nil, nil, nil
}
