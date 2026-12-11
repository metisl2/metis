package rpc

import (
	"context"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/protocol"
)

var (
	ownerMethod        = abimethod.New("owner()")
	pendingOwnerMethod = abimethod.New("pendingOwner()")
	executorMethod     = abimethod.New("executor()")
	allocatedMethod    = abimethod.New("allocated()")
	exportedMethod     = abimethod.New("exported()")
	latestOriginMethod = abimethod.New("latest()")
)

type FeeVaults struct {
	InstalledAt, CommonHead               protocol.Head
	Safe, Accepted, Finalized             bool
	Flows                                 *execution.VaultFlows
	BlockHash                             common.Hash
	Treasury, DAVault, DARegistry         common.Address
	TreasuryBalanceWei, DAVaultBalanceWei *hexutil.Big
	Owner, PendingOwner                   common.Address
	TreasuryOwner, TreasuryPendingOwner   common.Address
}

// Resolve the tag against the same settlement view used for the vault coverage flags.
func vaultBlock(ref *gethrpc.BlockNumberOrHash, view protocol.SettlementView) (gethrpc.BlockNumberOrHash, error) {
	block := blockOrLatest(ref)
	tag, ok := block.Number()
	if !ok || (tag != gethrpc.SafeBlockNumber && tag != gethrpc.FinalizedBlockNumber) {
		return block, nil
	}
	anchor := view.ExecutionAnchor(tag == gethrpc.FinalizedBlockNumber)
	if anchor == nil {
		return block, errors.New(tag.String() + " execution anchor not reached")
	}
	return gethrpc.BlockNumberOrHashWithHash(anchor.ExecutionHash, true), nil
}

func (a *nativeAPI) GetFeeVaults(ctx context.Context, ref *gethrpc.BlockNumberOrHash) (*FeeVaults, error) {
	node, closeView := a.openState()
	defer closeView()
	chain := node.ExecutionChain()
	view, err := node.SettlementView()
	if err != nil {
		return nil, err
	}
	block, err := vaultBlock(ref, view)
	if err != nil {
		return nil, err
	}
	h, db, err := rpcState(chain, block)
	if err != nil {
		return nil, err
	}
	treasury, vault, registry := genesis.FeeVaultAddresses()
	result := FeeVaults{BlockHash: h.Hash(), Treasury: treasury, DAVault: vault, DARegistry: registry, TreasuryBalanceWei: (*hexutil.Big)(db.GetBalance(treasury).ToBig()), DAVaultBalanceWei: (*hexutil.Big)(db.GetBalance(vault).ToBig())}
	var height uint64
	if h.Number.Uint64() != chain.GenesisHeight() {
		if h.SlotNumber == nil {
			return nil, errors.New("missing execution slot")
		}
		height = *h.SlotNumber
	}
	result.CommonHead = node.Head()
	result.InstalledAt, err = node.InstalledHeadAt(height)
	if err != nil {
		return nil, err
	}
	if result.InstalledAt.ExecutionHash != result.BlockHash || result.InstalledAt.ExecutionRoot != h.Root {
		return nil, errors.New("vault block differs from installed execution anchor")
	}
	safe := view.ExecutionAnchor(false)
	result.Safe = safe != nil && height <= safe.H
	result.Finalized = view.Finalized != nil && height <= view.Finalized.H
	// A remote Accepted tip beyond CommonHead has no locally matched identity yet.
	result.Accepted = result.Finalized || (view.Accepted != nil && height <= view.Accepted.H && view.Accepted.H <= result.CommonHead.H)
	for _, field := range []struct {
		contract common.Address
		method   abimethod.Method
		address  *common.Address
	}{{registry, ownerMethod, &result.Owner}, {registry, pendingOwnerMethod, &result.PendingOwner}, {treasury, ownerMethod, &result.TreasuryOwner}, {treasury, pendingOwnerMethod, &result.TreasuryPendingOwner}} {
		word, err := registryWord(ctx, chain, h, db, field.contract, field.method)
		if err != nil {
			return nil, err
		}
		*field.address = common.BytesToAddress(word[:])
	}
	if err := db.Error(); err != nil {
		return nil, err
	}
	result.Flows, err = node.VaultFlows(h)
	return &result, err
}

func registryWord(ctx context.Context, chain execution.Chain, h *types.Header, db *state.StateDB, address common.Address, method abimethod.Method) (common.Hash, error) {
	value, err := readContract(ctx, chain, h, db, address, method)
	if err != nil {
		return common.Hash{}, err
	}
	if len(value) != common.HashLength {
		return common.Hash{}, errors.New("invalid registry result for " + method.Signature)
	}
	return common.BytesToHash(value), nil
}

type Executor struct {
	BlockHash                               common.Hash
	Registry, Owner, PendingOwner, Executor common.Address
}

// GetExecutor reads the executor authorization at one installed execution block.
func (a *nativeAPI) GetExecutor(ctx context.Context, ref *gethrpc.BlockNumberOrHash) (*Executor, error) {
	view, closeView := a.openState()
	defer closeView()
	chain := view.ExecutionChain()
	h, db, err := rpcState(chain, blockOrLatest(ref))
	if err != nil {
		return nil, err
	}
	result := Executor{BlockHash: h.Hash(), Registry: genesis.ExecutorRegistryAddress()}
	for _, field := range []struct {
		method abimethod.Method
		dst    *common.Address
	}{
		{ownerMethod, &result.Owner}, {pendingOwnerMethod, &result.PendingOwner}, {executorMethod, &result.Executor},
	} {
		word, err := registryWord(ctx, chain, h, db, result.Registry, field.method)
		if err != nil {
			return nil, err
		}
		*field.dst = common.BytesToAddress(word[:])
	}
	return &result, nil
}

// RequestQueue binds the Hub's execution cursors to the native consumption height.
type RequestQueue struct {
	Head                          protocol.Head
	Hub, Owner, PendingOwner      common.Address
	Allocated, Exported, Consumed hexutil.Uint64
}

func (a *nativeAPI) GetRequestQueue(ctx context.Context, height *hexutil.Uint64) (*RequestQueue, error) {
	node, closeView := a.openState()
	defer closeView()
	head, native, err := node.NativeStateAt(heightOrLatest(node, height))
	if err != nil {
		return nil, err
	}
	chain := node.ExecutionChain()
	h, db, err := rpcState(chain, gethrpc.BlockNumberOrHashWithHash(head.ExecutionHash, true))
	if err != nil {
		return nil, err
	}
	result := RequestQueue{Head: head, Hub: genesis.RequestHubAddress(), Consumed: hexutil.Uint64(native.ConsumedSequence)}
	for _, field := range []struct {
		method abimethod.Method
		dst    *hexutil.Uint64
	}{{allocatedMethod, &result.Allocated}, {exportedMethod, &result.Exported}} {
		word, err := registryWord(ctx, chain, h, db, result.Hub, field.method)
		if err != nil {
			return nil, err
		}
		*field.dst = hexutil.Uint64(word.Big().Uint64())
	}
	for _, field := range []struct {
		method abimethod.Method
		dst    *common.Address
	}{{ownerMethod, &result.Owner}, {pendingOwnerMethod, &result.PendingOwner}} {
		word, err := registryWord(ctx, chain, h, db, result.Hub, field.method)
		if err != nil {
			return nil, err
		}
		*field.dst = common.BytesToAddress(word[:])
	}
	return &result, nil
}

func readContract(ctx context.Context, chain execution.Chain, h *types.Header, db *state.StateDB, address common.Address, method abimethod.Method) ([]byte, error) {
	data := hexutil.Bytes(method.ID[:])
	args := callArgs{To: &address, Input: &data}
	msg, err := args.message(h, chain.Config().ChainID)
	if err != nil {
		return nil, err
	}
	call, err := chain.Call(ctx, h, db.Copy(), msg)
	if err != nil {
		return nil, err
	}
	if call.Err != nil {
		return nil, call.Err
	}
	return call.Return(), nil
}

// AppliedOrigin reads the complete L1Origin tuple from the execution state installed at H.
type AppliedOrigin struct {
	Head                                                                 protocol.Head
	BlockNumber, Timestamp                                               hexutil.Uint64
	BlockHash, StateRoot, EthereumNetworkIdentity, AuthenticationVersion common.Hash
}

func (a *nativeAPI) GetAppliedOrigin(ctx context.Context, height *hexutil.Uint64) (*AppliedOrigin, error) {
	node, closeView := a.openState()
	defer closeView()
	target := heightOrLatest(node, height)
	if target > node.Head().H {
		return nil, nil
	}
	head, err := node.InstalledHeadAt(target)
	if err != nil {
		return nil, err
	}
	chain := node.ExecutionChain()
	header, db, err := rpcState(chain, gethrpc.BlockNumberOrHashWithHash(head.ExecutionHash, true))
	if err != nil {
		return nil, err
	}
	data, err := readContract(ctx, chain, header, db, genesis.OriginAddress(), latestOriginMethod)
	if err != nil {
		return nil, err
	}
	if len(data) != 6*common.HashLength {
		return nil, errors.New("invalid L1Origin projection")
	}
	return &AppliedOrigin{Head: head, BlockNumber: hexutil.Uint64(binary.BigEndian.Uint64(data[24:32])), Timestamp: hexutil.Uint64(binary.BigEndian.Uint64(data[56:64])), BlockHash: common.Hash(data[64:96]), StateRoot: common.Hash(data[96:128]), EthereumNetworkIdentity: common.Hash(data[128:160]), AuthenticationVersion: common.Hash(data[160:192])}, nil
}
