package execution

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

type PublishedHeaders interface {
	consensus.ChainHeaderReader
	ExecutionHeight() uint64
	RecoverDAPrice(context.Context, *types.Header) (uint64, error)
	SettlementView() (protocol.SettlementView, error)
	ExecutionAnchors() (protocol.ExecutionAnchors, error)
}

// History can read permanent execution records without a state database.
type History struct {
	PublishedHeaders
	store    storage.Execution
	genesis  uint64
	schedule protocol.Schedule
}

// Chain also has access to the state generation pinned by its caller.
type Chain struct {
	History
	stateAt func(context.Context, common.Hash) (*state.StateDB, error)
}

func NewChain(headers PublishedHeaders, store storage.Execution, stateAt func(context.Context, common.Hash) (*state.StateDB, error), genesis uint64, schedule protocol.Schedule) Chain {
	return Chain{History{headers, store, genesis, schedule}, stateAt}
}
func (c History) GenesisHeight() uint64 { return c.genesis }

// InstalledHeader distinguishes heights outside the published range from missing local history.
// The chain reader determines the published history visible to the caller.
func (c History) InstalledHeader(height uint64) (*types.Header, error) {
	header := c.GetHeaderByNumber(height)
	if header == nil && height >= c.genesis && height <= c.ExecutionHeight() {
		return nil, storage.ErrHeaderUnavailable
	}
	return header, nil
}
func (c History) CanonicalHeaderByHash(hash common.Hash) (*types.Header, error) {
	return c.store.CanonicalHeaderByHash(hash, c.ExecutionHeight())
}
func (c History) PublishedTransaction(hash common.Hash) (*types.Transaction, *types.Header, uint64, error) {
	return c.store.Transaction(hash, c.ExecutionHeight())
}

// TransactionSender uses the included transaction's fork rules, or the pool signer for a pending transaction.
func (c History) TransactionSender(tx *types.Transaction, header *types.Header) (common.Address, error) {
	signer := types.LatestSigner(c.Config())
	if header != nil {
		signer = types.MakeSigner(c.Config(), header.Number, header.Time)
	}
	return types.Sender(signer, tx)
}

func (c History) CurrentBlock() *types.Header { return c.CurrentHeader() }
func (c History) GetBlock(hash common.Hash, height uint64) *types.Block {
	if height < c.genesis || height > c.ExecutionHeight() {
		return nil
	}
	return c.store.Block(hash, height)
}

// BlockAccessListRLP reads the stored BAL for a header resolved in this view.
func (c History) BlockAccessListRLP(header *types.Header) rlp.RawValue {
	if header.Number.Uint64() > c.ExecutionHeight() {
		return nil
	}
	return c.store.BlockAccessListRLP(header.Hash(), header.Number.Uint64())
}

func (c Chain) StateAt(root common.Hash, number *big.Int, _ uint64) (*state.StateDB, error) {
	return c.StateAtContext(context.Background(), root, number)
}

// StateAtContext permits historical state acquisition to honor request deadlines.
func (c Chain) StateAtContext(ctx context.Context, root common.Hash, number *big.Int) (*state.StateDB, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if number != nil && number.Uint64() > c.ExecutionHeight() {
		return nil, errors.New("unpublished execution block")
	}
	if history, ok := c.PublishedHeaders.(interface{ EarliestExecutionState() uint64 }); ok && number != nil {
		if from := history.EarliestExecutionState(); number.Uint64() < from {
			return nil, HistoryUnavailable("execution state", "E", from)
		}
	}
	return c.stateAt(ctx, root)
}

type unavailableHistory struct {
	kind, unit string
	from       uint64
}

func (e unavailableHistory) Error() string {
	return fmt.Sprintf("%s history unavailable before %s %d", e.kind, e.unit, e.from)
}

func (e unavailableHistory) ErrorCode() int { return storage.HistoryUnavailableCode }
func (e unavailableHistory) ErrorData() any {
	return struct {
		Unit     string `json:"unit"`
		Earliest uint64 `json:"earliest"`
	}{e.unit, e.from}
}

// MissingHistory reports a missing row without claiming a continuous history floor.
type MissingHistory struct {
	Kind, Unit string
	Height     uint64
}

func (e *MissingHistory) Error() string {
	return fmt.Sprintf("%s history unavailable at %s %d", e.Kind, e.Unit, e.Height)
}
func (*MissingHistory) ErrorCode() int { return storage.HistoryUnavailableCode }

func HistoryUnavailable(kind, unit string, from uint64) error {
	return unavailableHistory{kind, unit, from}
}

// The geth estimator asks the engine for the installed execution header's author.
func (Chain) Engine() consensus.Engine { return beacon.New(ethash.NewFaker()) }
