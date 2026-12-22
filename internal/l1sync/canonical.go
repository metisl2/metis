package l1sync

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

type CanonicalSettlement struct {
	ExecutionHead *types.Header
	checkpoint.AcceptedRoute
	GenesisHash common.Hash
	ChainID     string
	Execution   string
	Anchor      protocol.StateAnchor
	Accepted    checkpoint.VerifiedAccepted
	AcceptedID  common.Hash
	FromBlock   uint64
}

func (c CanonicalSettlement) Target() da.SettlementTarget {
	return da.SettlementTarget{ChainID: c.ChainID, GenesisHash: c.GenesisHash, Address: c.Address, Instance: c.Instance}
}

// ReadCanonicalSettlement selects the configured CL/EL pair's live canonical
// execution view for submission.
func ReadCanonicalSettlement(ctx context.Context, path string, image *genesis.Image) (CanonicalSettlement, error) {
	var cut CanonicalSettlement
	config, err := jsonfile.Read[struct {
		routeIdentity
		Beacon, Execution string
	}](path)
	if err != nil {
		return cut, err
	}
	r := route{routeIdentity: config.routeIdentity}
	if err := r.validateSettlement(image); err != nil {
		return cut, err
	}
	c := image.Commitments
	genesisHead := protocol.Head{E: image.Execution.Number, BlockID: c.GenesisBlockID, ConsensusRoot: c.ConsensusStateRoot,
		ExecutionHash: c.ExecutionBlockHash, ExecutionRoot: c.ExecutionStateRoot}
	ref := l1source.Reference{BeaconURL: config.Beacon, ExecutionURL: config.Execution}
	return readCanonicalSettlement(ctx, r, ref, image.SourceAuthority(), genesisHead)
}

func readCanonicalSettlement(ctx context.Context, r route, ref l1source.Reference, authority l1source.Authority, genesisHead protocol.Head) (CanonicalSettlement, error) {
	var cut CanonicalSettlement
	if ref.BeaconURL == "" || ref.ExecutionURL == "" {
		return cut, errors.New("settlement route requires Beacon and Execution endpoints")
	}
	el, err := openExecution(ctx, ref)
	if err != nil {
		return cut, err
	}
	defer el.Close()
	var chain *big.Int
	err = request(ctx, func(ctx context.Context) error {
		var err error
		chain, err = el.ChainID(ctx)
		return err
	})
	if err != nil {
		return cut, err
	}
	chainID := authority.Chain.ChainID
	if chain.Cmp(chainID) != 0 {
		return cut, errors.New("wrong Ethereum settlement chain ID")
	}
	header, err := ref.SettlementHead(ctx, el, authority, false)
	if err != nil {
		return cut, err
	}
	if header.Number.Uint64() < r.FromBlock {
		return cut, fmt.Errorf("%w: settlement deployment is ahead of the execution head", l1source.ErrReferencePending)
	}
	at := header.Hash()
	var record checkpoint.VerifiedAccepted
	var id common.Hash
	readErr := r.verifySettlement(ctx, el, at, genesisHead)
	if readErr == nil {
		record, id, readErr = r.accepted(ctx, el, at)
	}
	// The pinned read can fail immediately if the endpoint observes the reorg
	// before it executes an EIP-1898 call.
	if _, rpcFailure := errors.AsType[rpc.Error](readErr); readErr != nil && !rpcFailure {
		return cut, readErr
	}
	canonical, err := atNumber(ctx, el, header.Number.Uint64())
	if errors.Is(err, ethereum.NotFound) || (err == nil && canonical.Hash() != at) {
		return cut, fmt.Errorf("%w: settlement head reorganized during read", l1source.ErrReferencePending)
	}
	if readErr != nil || err != nil {
		return cut, errors.Join(readErr, err)
	}
	head := record.StateAnchor
	if head.H == 0 {
		head = genesisHead.Anchor(protocol.OutboxCheckpoint{})
	}
	return CanonicalSettlement{header, r.AcceptedRoute, r.GenesisHash, chainID.String(), ref.ExecutionURL, head, record, id, r.FromBlock}, nil
}

// Recheck distinguishes a proved absence from a failed RPC call. The stored
// consensusHeight is zero for an unoccupied Accepted mapping entry.
func (c CanonicalSettlement) Recheck(ctx context.Context, el *ethclient.Client, height uint64, id common.Hash) (bool, error) {
	if height > c.Accepted.H {
		return false, c.Canonical(ctx, el)
	}
	if height == c.Accepted.H {
		return height != 0 && c.AcceptedID == id, c.Canonical(ctx, el)
	}
	key := checkpoint.AcceptedHeightSlot(height)
	at := c.ExecutionHead.Hash()
	raw, err := rpcCall(ctx, el, "eth_getStorageAt", c.Address, key, rpc.BlockNumberOrHashWithHash(at, true))
	if err != nil {
		return false, err
	}
	if len(raw) != 32 {
		return false, errors.New("invalid Accepted endpoint slot")
	}
	if common.Hash(raw) == (common.Hash{}) {
		return false, c.Canonical(ctx, el)
	}
	if common.Hash(raw) != word(height) {
		return false, errors.New("invalid stored endpoint height")
	}
	_, found, err := c.Record(ctx, el, height)
	if err != nil {
		return false, err
	}
	return found == id, c.Canonical(ctx, el)
}

// Record reads an exact, recomputed record in the same canonical view as the head.
func (c CanonicalSettlement) Record(ctx context.Context, el *ethclient.Client, height uint64) (checkpoint.VerifiedAccepted, common.Hash, error) {
	var r route
	r.AcceptedRoute = c.AcceptedRoute
	return r.acceptedAt(ctx, el, c.ExecutionHead.Hash(), height)
}

// Current checks that no later acceptance has superseded this publication decision.
// An ordinary extension without a new endpoint leaves it valid.
func (c CanonicalSettlement) Current(ctx context.Context, el *ethclient.Client) error {
	if err := c.Canonical(ctx, el); err != nil {
		return err
	}
	tip, err := el.HeaderByNumber(ctx, nil)
	if err != nil {
		return err
	}
	if tip.Hash() == c.ExecutionHead.Hash() {
		return nil
	}
	var r route
	r.AcceptedRoute = c.AcceptedRoute
	_, id, err := r.accepted(ctx, el, tip.Hash())
	if err != nil {
		return err
	}
	if id != c.AcceptedID {
		return l1source.ErrReferencePending
	}
	return nil
}

func (c CanonicalSettlement) Canonical(ctx context.Context, el *ethclient.Client) error {
	current, err := atNumber(ctx, el, c.ExecutionHead.Number.Uint64())
	if err != nil {
		return err
	}
	if current.Hash() != c.ExecutionHead.Hash() {
		return l1source.ErrReferencePending
	}
	return nil
}
