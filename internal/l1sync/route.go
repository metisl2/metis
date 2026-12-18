package l1sync

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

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
	settlementProfileMethod    = abimethod.New("settlementProfile()")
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
}

func readRoute(path string, image *genesis.Image) (route, error) {
	r, err := jsonfile.Read[route](path)
	if err != nil {
		return r, err
	}
	if err := r.validateSettlement(image); err != nil {
		return r, err
	}
	if u := r.RegistryUpgrade; u != (checkpoint.RegistryUpgrade{}) && (u.ActivationBlock == 0 || u.Implementation == (common.Address{}) || u.CodeHash == (common.Hash{}) || u.Implementation == r.RegistryImplementation) {
		return r, errors.New("invalid historical registry deployment")
	}
	if r.Registry == (common.Address{}) || r.RegistryCodeHash == (common.Hash{}) || r.RegistryImplementation == (common.Address{}) || r.RegistryImplementationCodeHash == (common.Hash{}) || r.HistoryProfile == (common.Hash{}) || r.HistoryInstance == (common.Hash{}) || r.FromBlock == 0 {
		return r, errors.New("incomplete settlement registry and log scan route")
	}
	return r, nil
}

func (r routeIdentity) validateSettlement(image *genesis.Image) error {
	if r.GenesisHash != image.SourceAuthority().Genesis || r.Network != image.ConsensusProfile().Instance ||
		r.OutboxSchedule != image.FrozenExecution().OutboxSchedule {
		return errors.New("settlement route differs from approved Genesis")
	}
	if r.Address == (common.Address{}) || r.Implementation == (common.Address{}) ||
		r.ProxyCodeHash == (common.Hash{}) || r.ImplementationCodeHash == (common.Hash{}) ||
		r.Instance == (common.Hash{}) || r.SettlementProfile == (common.Hash{}) {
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
	r.RegistryRoute = r.At(h.Number.Uint64())
	if err := r.verifySettlement(ctx, el, at, head); err != nil {
		return err
	}
	if err := verifyProxy(ctx, el, at, "registry", genesis.BridgeProxy{
		Proxy:          genesis.BridgeDeployment{Account: r.Registry, CodeHash: r.RegistryCodeHash},
		Implementation: genesis.BridgeDeployment{Account: r.RegistryImplementation, CodeHash: r.RegistryImplementationCodeHash},
	}); err != nil {
		return err
	}
	registry, err := call(ctx, el, r, at, historyRegistryMethod)
	if err == nil && !bytes.Equal(registry, common.LeftPadBytes(r.Registry[:], common.HashLength)) {
		err = errors.New("settlement route identity differs at historyRegistry()")
	}
	return err
}

func verifyProxy(ctx context.Context, el *ethclient.Client, at common.Hash, name string, target genesis.BridgeProxy) error {
	block := rpc.BlockNumberOrHashWithHash(at, true)
	for _, d := range []genesis.BridgeDeployment{target.Proxy, target.Implementation} {
		code, err := rpcCall(ctx, el, "eth_getCode", d.Account, block)
		if err != nil {
			return err
		}
		if len(code) == 0 || crypto.Keccak256Hash(code) != d.CodeHash {
			return fmt.Errorf("%s route code differs at %s", name, d.Account)
		}
	}
	slot, err := rpcCall(ctx, el, "eth_getStorageAt", target.Proxy.Account, checkpoint.ImplementationSlot, block)
	if err != nil {
		return err
	}
	if !bytes.Equal(slot, common.LeftPadBytes(target.Implementation.Account[:], common.HashLength)) {
		return fmt.Errorf("%s proxy implementation differs", name)
	}
	return nil
}

// VerifyDispatcher binds the branch and approved implementation before
// relying on any cache read or first-proof event from this deployment.
func (c CanonicalSettlement) VerifyDispatcher(ctx context.Context, el *ethclient.Client, image *genesis.Image, n uint64, hash common.Hash) error {
	receiver := image.ReceiverAt(n)
	if err := verifyProxy(ctx, el, hash, "dispatcher", receiver); err != nil {
		return err
	}
	registry, _ := image.RegistryRoute()
	for _, b := range []struct {
		address common.Address
		method  abimethod.Method
		want    common.Address
	}{
		{receiver.Proxy.Account, abimethod.New("settlement()"), c.Address},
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
	if err := verifyProxy(ctx, el, at, "settlement", genesis.BridgeProxy{
		Proxy:          genesis.BridgeDeployment{Account: r.Address, CodeHash: r.ProxyCodeHash},
		Implementation: genesis.BridgeDeployment{Account: r.Implementation, CodeHash: r.ImplementationCodeHash},
	}); err != nil {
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
		{networkMethod, r.Network[:]}, {settlementInstanceMethod, r.Instance[:]}, {settlementProfileMethod, r.SettlementProfile[:]},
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

func (r route) proofs(ctx context.Context, el *ethclient.Client, at common.Hash, slots []common.Hash) (proxy, implementation checkpoint.AccountOpening, err error) {
	block := rpc.BlockNumberOrHashWithHash(at, true)
	err = request(ctx, func(ctx context.Context) error {
		return el.Client().CallContext(ctx, &proxy, "eth_getProof", r.Address, slots, block)
	})
	if err != nil {
		return proxy, implementation, err
	}
	err = request(ctx, func(ctx context.Context) error {
		return el.Client().CallContext(ctx, &implementation, "eth_getProof", r.Implementation, []common.Hash{}, block)
	})
	return proxy, implementation, err
}

// The proved Accepted storage record authenticates BatchID, which in turn
// authenticates the Manifest's start height. Logs only locate its preimage.
func (r route) batchStart(ctx context.Context, el *ethclient.Client, at l1Point, id common.Hash, end uint64) (uint64, error) {
	for last := at.Number; last >= r.FromBlock; {
		first := last - min(LogWindow-1, last-r.FromBlock)
		query := ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(first), ToBlock: new(big.Int).SetUint64(last),
			Addresses: []common.Address{r.Address}, Topics: [][]common.Hash{{batchRegistered}, {id}},
		}
		var logs []types.Log
		err := request(ctx, func(ctx context.Context) error {
			var err error
			logs, err = el.FilterLogs(ctx, query)
			return err
		})
		if err != nil {
			return 0, err
		}
		for _, log := range logs {
			if log.Removed || log.Address != r.Address || len(log.Topics) != 2 || log.Topics[1] != id {
				continue
			}
			batch, err := parseRegistered(log, r)
			if err == nil && batch.manifest.EndHeight == end {
				return batch.manifest.StartHeight, nil
			}
		}
		last = first - 1
	}
	return 0, fmt.Errorf("%w: manifest for Accepted batch %s", l1source.ErrReferencePending, id)
}
