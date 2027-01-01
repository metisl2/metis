package chainview

import (
	"context"
	"maps"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/filtermaps"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

// Backend supplies reads pinned to the same published head and state generation.
type Backend interface {
	EarliestExecutionState() uint64
	SnapshotHead() (protocol.Head, bool)
	NativeAtHead(protocol.Head) (state.BidState, error)
	ReplayLedger(context.Context, protocol.Head) (protocol.Head, state.BidState, error)
	ReplaySystemCalls(context.Context, *protocol.ReplayRecord) ([]execution.SystemCall, error)
	WitnessPrunedThrough() (uint64, error)
	PublicKey(protocol.KeyRecord) ([]byte, error)
}

type SourceBase struct {
	ExecutionHash, Applied, Root common.Hash
	HistoryRoot                  common.Hash // Publication at the original imported execution block.
	Anchor                       l1source.Anchor
}

type View struct {
	Records
	execution.Chain
	backend  Backend
	native   *state.BidState
	el       ethdb.Reader
	base     *SourceBase
	logIndex *filtermaps.FilterMaps
}

func New(records Records, chain execution.Chain, history Backend, native *state.BidState, el ethdb.Reader, base *SourceBase, index *filtermaps.FilterMaps) *View {
	return &View{Records: records, Chain: chain, backend: history, native: native, el: el, base: base, logIndex: index}
}

// WithContext scopes historical evidence checks to the calling request.
func (v View) WithContext(ctx context.Context) *View {
	v.Records = v.Records.WithContext(ctx)
	return &v
}

func (v *View) PublicKey(key protocol.KeyRecord) ([]byte, error) {
	return v.backend.PublicKey(key)
}

func (v *View) ExecutionHistory() execution.History { return v.History }
func (v *View) ExecutionChain() execution.Chain     { return v.Chain }
func (v *View) EstimateBuild(parent *types.Header, root common.Hash, now uint64) (protocol.BuildContext, error) {
	return consensus.NewBuildContext(v.head, v.native.ValidatorKey, v.image, parent, root, max(now, v.head.Time), v.native.Execution.MaxCandidateBytes)
}

func (v *View) EstimateProducer(local *uint64, openTime uint64) (string, common.Address, error) {
	active, err := v.native.Eligible(openTime)
	if err != nil {
		return "", common.Address{}, err
	}
	if len(active) == 0 {
		return "validator", common.Address(v.native.Validator), nil
	}
	index := active[0]
	if local != nil {
		index = *local
	}
	a, err := v.native.SequencerBeneficiary(index, openTime)
	return "auction", common.Address(a), err
}

func (v *View) EstimateContext() execution.NormalContext {
	frozen := v.image.FrozenExecution()
	frozen.PenaltyGwei = v.native.Custody.PendingPenaltyGwei
	return frozen
}

func (v *View) NextDAPrice(publication *protocol.SourcePublication) uint64 {
	return v.native.DA.Price(publication.BaseFee, publication.BlobBaseFee)
}

// ExecutionRequests returns the canonical EIP-7685 bytes installed with this block.
func (n *View) ExecutionRequests(block common.Hash) ([][]byte, error) {
	return storage.NewExecution(n.el, n.cl).Requests(block, n.head.E)
}

// The tree shares immutable nodes. Members is mutable and belongs to the caller.
func (n *View) currentNative() state.BidState {
	native := *n.native
	native.Members = maps.Clone(native.Members)
	native.Registered = append([]uint64{}, native.Registered...)
	return native
}

// NativeStateAt reads the authenticated state of an installed consensus height.
func (n *View) NativeStateAt(height uint64) (protocol.Head, state.BidState, error) {
	if height == n.head.H {
		return n.head, n.currentNative(), nil
	}
	head, err := n.InstalledHeadAt(height)
	if err != nil {
		return protocol.Head{}, state.BidState{}, err
	}
	native, err := n.backend.NativeAtHead(head)
	return head, native, err
}

// Historical request and retired member leaves can lie outside the compact config snapshot.
func (n *View) LedgerStateAt(ctx context.Context, height uint64) (protocol.Head, state.BidState, error) {
	if err := context.Cause(ctx); err != nil {
		return protocol.Head{}, state.BidState{}, err
	}
	if height == n.head.H {
		return n.head, n.currentNative(), nil
	}
	target, err := n.InstalledHeadAt(height)
	if err != nil {
		return protocol.Head{}, state.BidState{}, err
	}
	return n.backend.ReplayLedger(ctx, target)
}

func (v *View) ExecutionParameters() protocol.ExecutionParameters { return v.native.Execution }
