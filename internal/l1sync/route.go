package l1sync

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

var (
	historyRegistryMethod      = abimethod.New("historyRegistry()")
	networkMethod              = abimethod.New("network()")
	settlementInstanceMethod   = abimethod.New("settlementInstance()")
	genesisAnchorMethod        = abimethod.New("genesisAnchor()")
	latestAcceptedHeightMethod = abimethod.New("latestAcceptedHeight()")
	readAcceptedRecordMethod   = abimethod.New("readAcceptedRecord(uint64)")
)

type routeIdentity struct {
	checkpoint.AcceptedRoute
	checkpoint.RegistryRoute
	GenesisHash common.Hash
	FromBlock   uint64 `json:",string"`
}

type route struct {
	routeIdentity
	// Never populate checkpoint verification rules from route JSON, a
	// registration preimage or a publisher's proof witness.
	rules checkpoint.Rules
}

// ValidateRoute checks the configured settlement and registry identities offline.
func ValidateRoute(path string, image *genesis.Image) error {
	_, err := readRoute(path, image)
	return err
}

func readRoute(path string, image *genesis.Image) (route, error) {
	r, err := jsonfile.Read[route](path)
	if err != nil {
		return r, err
	}
	if err := r.validateSettlement(image); err != nil {
		return r, err
	}
	if r.Registry == (common.Address{}) || r.RegistryCodeHash == (common.Hash{}) || r.HistoryInstance == (common.Hash{}) || r.FromBlock == 0 {
		return r, errors.New("incomplete settlement registry and log scan route")
	}
	r.rules = checkpoint.ApprovedRules(image.SourceAuthority())
	return r, nil
}

func (r routeIdentity) validateSettlement(image *genesis.Image) error {
	if r.GenesisHash != image.SourceAuthority().Genesis || r.Network != image.NetworkInstanceID() ||
		r.OutboxDomain != image.FrozenExecution().OutboxDomain {
		return errors.New("settlement route differs from approved Genesis")
	}
	if r.Address == (common.Address{}) || r.ProxyCodeHash == (common.Hash{}) || r.Instance == (common.Hash{}) {
		return errors.New("incomplete settlement route")
	}
	if approved, ok := image.RegistryRoute(); ok && approved != r.RegistryRoute {
		return errors.New("registry route differs from Genesis contract approval")
	}
	if approved, ok := image.AcceptedRoute(); ok && approved != r.AcceptedRoute {
		return errors.New("settlement route differs from Genesis contract approval")
	}
	return nil
}

func call(ctx context.Context, el *ethclient.Client, r route, at common.Hash, method abimethod.Method, words ...common.Hash) ([]byte, error) {
	data := method.ID[:]
	for _, word := range words {
		data = append(data, word[:]...)
	}
	args := map[string]any{"to": r.Address, "data": fmt.Sprintf("0x%x", data)}
	return rpcCall(ctx, el, "eth_call", args, rpc.BlockNumberOrHashWithHash(at, true))
}

func rpcCall(ctx context.Context, el *ethclient.Client, method string, args ...any) (hexutil.Bytes, error) {
	var value hexutil.Bytes
	err := request(ctx, func(ctx context.Context) error {
		return el.Client().CallContext(ctx, &value, method, args...)
	})
	return value, err
}

func atNumber(ctx context.Context, el *ethclient.Client, n uint64) (*types.Header, error) {
	var h *types.Header
	err := request(ctx, func(ctx context.Context) error {
		var err error
		h, err = el.HeaderByNumber(ctx, new(big.Int).SetUint64(n))
		return err
	})
	return h, err
}

func word(n uint64) (w common.Hash) {
	binary.BigEndian.PutUint64(w[24:], n)
	return w
}

func (r route) verify(ctx context.Context, el *ethclient.Client, h *types.Header, head protocol.Head) error {
	at := h.Hash()
	if err := r.verifySettlement(ctx, el, at, head); err != nil {
		return err
	}
	if err := verifyProxy(ctx, el, at, "registry", genesis.BridgeDeployment{Account: r.Registry, CodeHash: r.RegistryCodeHash}); err != nil {
		return err
	}
	registry, err := call(ctx, el, r, at, historyRegistryMethod)
	if err == nil && !bytes.Equal(registry, common.LeftPadBytes(r.Registry[:], common.HashLength)) {
		err = errors.New("settlement route identity differs at historyRegistry()")
	}
	return err
}

// Live reads pin the approved proxy runtime to one canonical EL block. The
// protected ProxyAdmin governs its implementation and storage compatibility.
func verifyProxy(ctx context.Context, el *ethclient.Client, at common.Hash, name string, target genesis.BridgeDeployment) error {
	block := rpc.BlockNumberOrHashWithHash(at, true)
	code, err := rpcCall(ctx, el, "eth_getCode", target.Account, block)
	if err != nil {
		return err
	}
	if len(code) == 0 || crypto.Keccak256Hash(code) != target.CodeHash {
		return fmt.Errorf("%s route code differs at %s", name, target.Account)
	}
	return nil
}

// VerifyDispatcher binds the branch and approved proxy before
// relying on any cache read or first-proof event from this deployment.
func (c CanonicalSettlement) VerifyDispatcher(ctx context.Context, el *ethclient.Client, image *genesis.Image, hash common.Hash) error {
	receiver, _ := image.RefundDispatchers()
	if err := verifyProxy(ctx, el, hash, "dispatcher", receiver); err != nil {
		return err
	}
	registry, _ := image.RegistryRoute()
	for _, b := range []struct {
		address common.Address
		method  abimethod.Method
		want    common.Address
	}{
		{receiver.Account, abimethod.New("settlement()"), c.Address},
		{c.Address, historyRegistryMethod, registry.Registry},
	} {
		out, err := rpcCall(ctx, el, "eth_call", map[string]any{"to": b.address, "data": hexutil.Bytes(b.method.ID[:])}, rpc.BlockNumberOrHashWithHash(hash, true))
		if err != nil {
			return err
		}
		if !bytes.Equal(out, common.LeftPadBytes(b.want[:], common.HashLength)) {
			return fmt.Errorf("wrong bridge binding at %s", b.address)
		}
	}
	return nil
}

func (r route) verifySettlement(ctx context.Context, el *ethclient.Client, at common.Hash, head protocol.Head) error {
	if err := verifyProxy(ctx, el, at, "settlement", genesis.BridgeDeployment{Account: r.Address, CodeHash: r.ProxyCodeHash}); err != nil {
		return err
	}
	anchor := make([]byte, 0, 4*common.HashLength)
	for _, hash := range []common.Hash{head.BlockID, head.ConsensusRoot, head.ExecutionHash, head.ExecutionRoot} {
		anchor = append(anchor, hash[:]...)
	}
	for _, check := range []struct {
		method abimethod.Method
		want   []byte
	}{
		{networkMethod, r.Network[:]}, {settlementInstanceMethod, r.Instance[:]},
		{genesisAnchorMethod, anchor},
	} {
		got, err := call(ctx, el, r, at, check.method)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, check.want) {
			return fmt.Errorf("settlement route identity differs at %s", check.method.Signature)
		}
	}
	return nil
}

func (r route) accepted(ctx context.Context, el *ethclient.Client, at common.Hash) (checkpoint.VerifiedAccepted, common.Hash, error) {
	var record checkpoint.VerifiedAccepted
	raw, err := call(ctx, el, r, at, latestAcceptedHeightMethod)
	if err != nil {
		return record, common.Hash{}, err
	}
	h := new(big.Int).SetBytes(raw)
	if len(raw) != common.HashLength || !h.IsUint64() {
		return record, common.Hash{}, errors.New("invalid Accepted height response")
	}
	if h.Sign() == 0 {
		return record, common.Hash{}, nil
	}
	return r.acceptedAt(ctx, el, at, h.Uint64())
}
func (r route) acceptedAt(ctx context.Context, el *ethclient.Client, at common.Hash, height uint64) (checkpoint.VerifiedAccepted, common.Hash, error) {
	var record checkpoint.VerifiedAccepted
	raw, err := call(ctx, el, r, at, readAcceptedRecordMethod, word(height))
	if err != nil {
		return record, common.Hash{}, err
	}
	var words [12]common.Hash
	if len(raw) != (len(words)+1)*common.HashLength {
		return record, common.Hash{}, errors.New("invalid Accepted record response")
	}
	for i := range words {
		copy(words[i][:], raw[i*common.HashLength:])
	}
	id := common.BytesToHash(raw[len(words)*common.HashLength:])
	record, err = checkpoint.VerifyAcceptedRecord(r.AcceptedRoute, height, id, words)
	return record, id, err
}

func (r route) proof(ctx context.Context, el *ethclient.Client, at common.Hash, slots []common.Hash) (proxy checkpoint.AccountOpening, err error) {
	block := rpc.BlockNumberOrHashWithHash(at, true)
	err = request(ctx, func(ctx context.Context) error {
		return el.Client().CallContext(ctx, &proxy, "eth_getProof", r.Address, slots, block)
	})
	return proxy, err
}

// settlementStart returns the first height of the settlement whose Accepted
// record carries commitment and ends at end. The proved storage record
// authenticates the commitment, the commitment authenticates the Batch IDs
// that RangeAccepted names, and the first ID authenticates its Manifest's
// start height. Logs only locate the preimages. The commitment names no Batch,
// also for a settlement of one, so the IDs come from the event: that is two
// searches back through the logs for each record. The first starts at block
// from and the function returns the block it found the event in, so a caller
// that walks the records back searches each stretch of the chain once: the
// settlement before this one was accepted in that block or an earlier one.
func (r route) settlementStart(ctx context.Context, el *ethclient.Client, from uint64, accepted, commitment common.Hash, end uint64) (start, block uint64, err error) {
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
		batch, err := parseRegistered(log, r)
		if err != nil {
			return false
		}
		// The last Batch of a settlement ends at the Accepted height, and
		// the first is the last only when it is the only one.
		if last := batch.manifest.EndHeight; len(ids) == 1 && last != end || len(ids) > 1 && last >= end {
			return false
		}
		start = batch.manifest.StartHeight
		return true
	}, batchRegistered, ids[0])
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
func (r route) findLog(ctx context.Context, el *ethclient.Client, from uint64, match func(types.Log) bool, topics ...common.Hash) (uint64, bool, error) {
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
		err := request(ctx, func(ctx context.Context) error {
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
