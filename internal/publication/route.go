package publication

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/metisl2/metis/internal/settlementview"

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
)

type Route struct {
	settlementview.Identity
	// Never populate checkpoint verification rules from route JSON, a
	// registration preimage or a publisher's proof witness.
	Rules checkpoint.Rules `json:"-"`
}

func ReadRoute(path string, image *genesis.Image) (Route, error) {
	r, err := jsonfile.Read[Route](path)
	if err != nil {
		return r, err
	}
	return approveRoute(r.Identity, image)
}

func approveRoute(identity settlementview.Identity, image *genesis.Image) (Route, error) {
	r := Route{Identity: identity}
	if err := r.ValidateSettlement(image); err != nil {
		return r, err
	}
	if r.Registry == (common.Address{}) || r.RegistryCodeHash == (common.Hash{}) || r.HistoryInstance == (common.Hash{}) || r.FromBlock == 0 {
		return r, errors.New("incomplete settlement registry and log scan route")
	}
	r.Rules = checkpoint.ApprovedRules(image.SourceAuthority())
	return r, nil
}

func (r Route) Proof(ctx context.Context, el *ethclient.Client, at common.Hash, slots []common.Hash) (proxy checkpoint.AccountOpening, err error) {
	block := rpc.BlockNumberOrHashWithHash(at, true)
	err = l1source.Request(ctx, func(ctx context.Context) error {
		return el.Client().CallContext(ctx, &proxy, "eth_getProof", r.Address, slots, block)
	})
	return proxy, err
}

// SettlementStart returns the first height of the settlement whose Accepted
// record carries commitment and ends at end. The proved storage record
// authenticates the commitment, the commitment authenticates the Batch IDs
// that RangeAccepted names, and the first ID authenticates its Manifest's
// start height. Logs only locate the preimages. The commitment names no Batch,
// also for a settlement of one, so the IDs come from the event: that is two
// searches back through the logs for each record. The first starts at block
// from and the function returns the block it found the event in, so a caller
// that walks the records back searches each stretch of the chain once: the
// settlement before this one was accepted in that block or an earlier one.
func (r Route) SettlementStart(ctx context.Context, el *ethclient.Client, from uint64, accepted, commitment common.Hash, end uint64) (start, block uint64, err error) {
	var ids []common.Hash
	block, found, err := r.findLog(ctx, el, from, func(log types.Log) bool {
		named, err := acceptedBatches(rangeAcceptedEvent, log)
		if err != nil {
			return false
		}
		if got, ok := da.BatchCommitment(named); !ok || got != commitment {
			return false
		}
		ids = named
		return true
	}, rangeAcceptedEvent.ID, accepted, commitment)
	if err != nil {
		return 0, 0, err
	}
	if !found {
		return 0, 0, fmt.Errorf("%w: Batches of the settlement accepted at H%d", l1source.ErrReferencePending, end)
	}
	// A Batch is registered before the settlement that accepts it.
	_, found, err = r.findLog(ctx, el, block, func(log types.Log) bool {
		batch, err := ParseRegistered(log, r)
		if err != nil {
			return false
		}
		// The last Batch of a settlement ends at the Accepted height, and
		// the first is the last only when it is the only one.
		if last := batch.Manifest.EndHeight; len(ids) == 1 && last != end || len(ids) > 1 && last >= end {
			return false
		}
		start = batch.Manifest.StartHeight
		return true
	}, BatchRegistered, ids[0])
	if err != nil {
		return 0, 0, err
	}
	if !found {
		return 0, 0, fmt.Errorf("%w: manifest for first Batch %s of settlement accepted at H%d", l1source.ErrReferencePending, ids[0], end)
	}
	return start, block, nil
}

// findLog searches the settlement's logs with exactly these topics from block
// from back to the route's first block. It returns the block of the first log that
// match accepts, and whether there is one. match is not called again after it
// accepts a log.
func (r Route) findLog(ctx context.Context, el *ethclient.Client, from uint64, match func(types.Log) bool, topics ...common.Hash) (uint64, bool, error) {
	filter := make([][]common.Hash, len(topics))
	for i, topic := range topics {
		filter[i] = []common.Hash{topic}
	}
	for last := from; last >= r.FromBlock; {
		first := last - min(LogWindow-1, last-r.FromBlock)
		query := ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(first), ToBlock: new(big.Int).SetUint64(last),
			Addresses: []common.Address{r.Address}, Topics: filter,
		}
		var logs []types.Log
		err := l1source.Request(ctx, func(ctx context.Context) error {
			var err error
			logs, err = el.FilterLogs(ctx, query)
			return err
		})
		if err != nil {
			return 0, false, err
		}
		for _, log := range logs {
			if log.Removed || log.Address != r.Address || !slices.Equal(log.Topics, topics) {
				continue
			}
			if match(log) {
				return log.BlockNumber, true, nil
			}
		}
		if first == 0 {
			break
		}
		last = first - 1
	}
	return 0, false, nil
}

// Use the version stored when this checkpoint was registered. Neither the
// initial Registry version nor the current implementation selects old rules.
func (r Route) VerifyRegistration(root, id common.Hash, proof checkpoint.RegistryOpening, reg checkpoint.Registration) (checkpoint.Anchor, error) {
	version, err := r.CheckpointVersion(root, id, proof)
	if err != nil || version == 0 {
		return checkpoint.Anchor{}, errors.Join(err, errors.New("missing authenticated HistoryRegistry registration"))
	}
	return r.Anchor(reg, id, version, r.Rules)
}

func RegistryProof(ctx context.Context, client *rpc.Client, hash common.Hash, r checkpoint.RegistryRoute, key common.Hash) (checkpoint.RegistryOpening, error) {
	var p checkpoint.RegistryOpening
	at := rpc.BlockNumberOrHashWithHash(hash, true)
	err := l1source.Request(ctx, func(ctx context.Context) error {
		return client.CallContext(ctx, &p.Proxy, "eth_getProof", r.Registry, []common.Hash{key}, at)
	})
	return p, err
}

type Point struct {
	Number uint64
	Hash   common.Hash
}

func CanonicalOn(ctx context.Context, at Point, refs ...*ethclient.Client) (bool, error) {
	var fetchErr error
	for _, el := range refs {
		h, err := l1source.ExecutionHeader(ctx, el, at.Number)
		if err != nil {
			fetchErr = errors.Join(fetchErr, err)
			continue
		}
		if h.Hash() != at.Hash {
			return false, nil
		}
	}
	return fetchErr == nil, fetchErr
}
