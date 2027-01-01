package rpc

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/filtermaps"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/nodeversion"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/txpool"
)

type Pool interface {
	Submit([]byte) (common.Hash, error)
	PooledTransactionAt(common.Hash, protocol.Head) (*types.Transaction, bool)
	PendingAccount(common.Address) (nextNonce uint64, ready, queued types.Transactions, err error)

	Estimate(context.Context, txpool.View, common.Address, []byte, uint64) (protocol.BuildContext, *execution.FeeEstimate, error)
}

// historyView excludes state acquisition and ledger replay. It remains usable
// while the node drains readers of the previous state generation.
type historyView interface {
	Head() protocol.Head
	ExecutionHistory() execution.History
	SettlementView() (protocol.SettlementView, error)
	NewLogMatcher() filtermaps.MatcherBackend
	InstalledHeadAt(uint64) (protocol.Head, error)
	InstalledReplay(uint64) (protocol.ReplayRecord, error)
	ExecutionRequests(common.Hash) ([][]byte, error)
	InstalledRecord(uint64) ([]byte, error)
	PublishedAnchorAt(uint64, common.Hash) (*protocol.SourcePublication, error)
	ReplayInput(context.Context, uint64) (*chainview.ReplayInput, error)
	ReplayWitnessPart(ctx context.Context, height, offset, size uint64) ([]byte, error)
}

// InstalledView pins both state domains until the caller releases its read.
type InstalledView interface {
	historyView
	txpool.View
	ExecutionWitness(context.Context, *types.Header) (*stateless.ExtWitness, error)
	TransactionPrefixWitness(context.Context, *types.Header, uint64) (*execution.TransactionInterval, error)
	SystemCalls(context.Context, uint64) (*execution.SystemCalls, error)
	TraceTransaction(context.Context, common.Hash, *tracing.Hooks) error
	ReplayTransactions(context.Context, *types.Header, *uint64, execution.TransactionTrace) (*elstate.StateDB, error)
	VaultFlows(*types.Header) (*execution.VaultFlows, error)
	DAFeeConfig(uint64) (*protocol.DAFeeConfig, error)
	LedgerStateAt(context.Context, uint64) (protocol.Head, state.BidState, error)
	NativeStateAt(uint64) (protocol.Head, state.BidState, error)
	PublicKey(protocol.KeyRecord) ([]byte, error)
	ReplayParent(context.Context, uint64) (*chainview.ReplayParent, error)
}

// OpenState waits for a readable state generation and pins it until release.
type OpenState func(context.Context) (InstalledView, func(), error)

type Clock interface{ Now() uint64 }

type ethAPI struct {
	openState  OpenState
	read       func() historyView
	pool       Pool
	oracle     *execution.GasPriceOracle
	traceSlots traceSlots
}
type metisAPI struct {
	eth   *ethAPI
	clock Clock
}

// NewServer serves views whose backing stores stay open for the server lifetime.
func NewServer(view func() *chainview.View, pool Pool, clock Clock, opts ...Option) (*rpc.Server, error) {
	s := rpc.NewServer()
	s.SetBatchLimits(node.DefaultConfig.BatchRequestLimit, node.DefaultConfig.BatchResponseMaxSize)
	openState := func(ctx context.Context) (InstalledView, func(), error) {
		return view().WithContext(ctx), func() {}, nil
	}
	err := node.RegisterApis(APIs(view, openState, pool, clock, nil, opts...), nil, s)
	return s, err
}

// APIs constructs the services once so all transports share execution resources.
func APIs(view func() *chainview.View, openState OpenState, pool Pool, clock Clock, events *Subscriptions, opts ...Option) []rpc.API {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	read := func() historyView { return view() }
	eth := &ethAPI{openState: openState, read: read, pool: pool, oracle: execution.NewGasPriceOracle(read().ExecutionHistory().Config()), traceSlots: make(traceSlots, maxConcurrentTraces)}
	native := newNativeAPI(func(ctx context.Context) historyView { return view().WithContext(ctx) }, openState)
	native.replayConfig = o.replayConfig
	apis := []rpc.API{
		{Namespace: "eth", Service: eth},
		{Namespace: "net", Service: (*netAPI)(eth)},
		{Namespace: "web3", Service: web3API{version: "Metis/" + nodeversion.Current.Version}},
		{Namespace: "txpool", Service: &poolAPI{eth}},
		{Namespace: "debug", Service: &debugAPI{openState: openState, slots: eth.traceSlots}},
		{Namespace: "metis", Service: native},
	}
	if events != nil {
		apis = append(apis, rpc.API{Namespace: "eth", Service: &subscriptionAPI{read, events}})
	}
	if pool != nil {
		apis = append(apis, rpc.API{Namespace: "metis", Service: &metisAPI{eth, clock}})
	}
	return apis
}

type netAPI ethAPI

func (a *netAPI) Version() string { return (*ethAPI)(a).ChainId().ToInt().String() }

type web3API struct{ version string }

func (a web3API) ClientVersion() string { return a.version }

func (a *ethAPI) SendRawTransaction(raw hexutil.Bytes) (common.Hash, error) {
	return a.pool.Submit(raw)
}
func (a *ethAPI) GetTransactionReceipt(hash common.Hash) (*FeeReceipt, error) {
	return ReadReceipt(a.read().ExecutionHistory(), hash)
}
func (a *metisAPI) EstimateTransactionFees(ctx context.Context, from common.Address, raw hexutil.Bytes) (*FeeEstimate, error) {
	view, closeView, err := a.eth.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	open, e, err := a.eth.pool.Estimate(ctx, view, from, raw, a.clock.Now())
	if revert, ok := errors.AsType[execution.FeeRevert](err); ok {
		return nil, callRevert{revert.Data}
	}
	if err != nil {
		return nil, err
	}
	return &FeeEstimate{
		EstimatedOpenTime: hexutil.Uint64(open.OpenTime), ProductionSource: e.ProductionSource, Coinbase: e.Coinbase, Parent: open.Parent.BlockID, Height: hexutil.Uint64(open.Height), ExecutionTime: hexutil.Uint64(open.ExecutionTime), ProtocolVersion: hexutil.Uint64(open.ProtocolVersion),
		Gas: hexutil.Uint64(e.Gas), ExecutionBudget: (*hexutil.Big)(e.ExecutionBudget),
		DAGasUsed: hexutil.Uint64(e.DAGasUsed), DAGasPrice: hexutil.Uint64(e.DAGasPrice), DAFee: (*hexutil.Big)(e.DAFee),
		Total: (*hexutil.Big)(e.Total), Required: (*hexutil.Big)(e.Required),
	}, nil
}

type FeeEstimate struct {
	EstimatedOpenTime hexutil.Uint64 `json:"estimatedOpenTime"`
	ProductionSource  string         `json:"productionSource"`
	Coinbase          common.Address `json:"coinbase"`
	Parent            common.Hash    `json:"parentBlockId"`
	Height            hexutil.Uint64 `json:"height"`
	ExecutionTime     hexutil.Uint64 `json:"executionTime"`
	ProtocolVersion   hexutil.Uint64 `json:"protocolVersion"`
	Gas               hexutil.Uint64 `json:"gas"`
	ExecutionBudget   *hexutil.Big   `json:"executionFeeBudget"`
	DAGasUsed         hexutil.Uint64 `json:"daGasUsed"`
	DAGasPrice        hexutil.Uint64 `json:"daGasPrice"`
	DAFee             *hexutil.Big   `json:"daFee"`
	Total             *hexutil.Big   `json:"estimatedTotalNetworkFee"`
	Required          *hexutil.Big   `json:"requiredBalance"`
}
