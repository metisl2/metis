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

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/nodeversion"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

type Pool interface {
	Submit([]byte) (common.Hash, error)
	PooledTransactionAt(common.Hash, protocol.Head) (*types.Transaction, bool)
	PendingAccount(common.Address) (nextNonce uint64, ready, queued types.Transactions, err error)

	Estimate(context.Context, common.Address, []byte, uint64) (protocol.BuildContext, *execution.FeeEstimate, error)
}

// InstalledView provides the installed history selected for one RPC request.
type InstalledView interface {
	EstimateContext() execution.NormalContext
	ExecutionParameters() protocol.ExecutionParameters
	SettlementView() (protocol.SettlementView, error)
	ExecutionChain() execution.Chain
	NewLogMatcher() filtermaps.MatcherBackend
	Head() protocol.Head
	ExecutionWitness(context.Context, *types.Header) (*stateless.ExtWitness, error)
	TransactionPrefixWitness(context.Context, *types.Header, uint64) (*execution.TransactionInterval, error)
	SystemCalls(context.Context, uint64) (*execution.SystemCalls, error)
	TraceTransaction(context.Context, common.Hash, *tracing.Hooks) error
	ReplayTransactions(context.Context, *types.Header, *uint64, execution.TransactionTrace) (*elstate.StateDB, error)
	InstalledHeadAt(uint64) (protocol.Head, error)
	InstalledReplay(uint64) (protocol.ReplayRecord, error)
	ExecutionRequests(common.Hash) ([][]byte, error)
	InstalledRecord(uint64) ([]byte, error)
	VaultFlows(*types.Header) (*execution.VaultFlows, error)
	DAFeeConfig(uint64) (*protocol.DAFeeConfig, error)
	PublishedAnchorAt(uint64, common.Hash) (*protocol.SourcePublication, error)
	LedgerStateAt(context.Context, uint64) (protocol.Head, state.BidState, error)
	NativeStateAt(uint64) (protocol.Head, state.BidState, error)
	PublicKey(protocol.KeyRecord) ([]byte, error)
}
type Clock interface{ Now() uint64 }

type ethAPI struct {
	openState  func() (InstalledView, func())
	read       func() InstalledView
	pool       Pool
	oracle     *execution.GasPriceOracle
	traceSlots traceSlots
}
type metisAPI struct {
	eth   *ethAPI
	clock Clock
}

// NewServer serves views whose backing stores stay open for the server lifetime.
func NewServer[V InstalledView](view func() V, pool Pool, clock Clock) (*rpc.Server, error) {
	s := rpc.NewServer()
	s.SetBatchLimits(node.DefaultConfig.BatchRequestLimit, node.DefaultConfig.BatchResponseMaxSize)
	openState := func() (InstalledView, func()) { return view(), func() {} }
	err := node.RegisterApis(APIs(view, openState, pool, clock, nil), nil, s)
	return s, err
}

// APIs constructs the services once so all transports share execution resources.
func APIs[V InstalledView](view func() V, openState func() (InstalledView, func()), pool Pool, clock Clock, events *Subscriptions) []rpc.API {
	read := func() InstalledView { return view() }
	eth := &ethAPI{openState: openState, read: read, pool: pool, oracle: execution.NewGasPriceOracle(read().ExecutionChain().Config()), traceSlots: make(traceSlots, maxConcurrentTraces)}
	apis := []rpc.API{
		{Namespace: "eth", Service: eth},
		{Namespace: "net", Service: (*netAPI)(eth)},
		{Namespace: "web3", Service: web3API{version: "Metis/" + nodeversion.Current.Version}},
		{Namespace: "txpool", Service: &poolAPI{eth}},
		{Namespace: "debug", Service: &debugAPI{openState: openState, slots: eth.traceSlots}},
		{Namespace: "metis", Service: &nativeAPI{openState: openState, read: read}},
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
	return ReadReceipt(a.read().ExecutionChain(), hash)
}
func (a *metisAPI) EstimateTransactionFees(ctx context.Context, from common.Address, raw hexutil.Bytes) (*FeeEstimate, error) {
	open, e, err := a.eth.pool.Estimate(ctx, from, raw, a.clock.Now())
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
