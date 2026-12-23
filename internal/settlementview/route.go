// Package settlementview authenticates a single canonical Settlement view.
package settlementview

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/abimethod"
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

type Identity struct {
	checkpoint.AcceptedRoute
	checkpoint.RegistryRoute
	GenesisHash common.Hash
	FromBlock   uint64 `json:",string"`
}

func (r Identity) ValidateSettlement(image *genesis.Image) error {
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

func call(ctx context.Context, el *ethclient.Client, r Identity, at common.Hash, method abimethod.Method, words ...common.Hash) ([]byte, error) {
	data := method.ID[:]
	for _, word := range words {
		data = append(data, word[:]...)
	}
	args := map[string]any{"to": r.Address, "data": fmt.Sprintf("0x%x", data)}
	return rpcCall(ctx, el, "eth_call", args, rpc.BlockNumberOrHashWithHash(at, true))
}

func rpcCall(ctx context.Context, el *ethclient.Client, method string, args ...any) (hexutil.Bytes, error) {
	var value hexutil.Bytes
	err := l1source.Request(ctx, func(ctx context.Context) error {
		return el.Client().CallContext(ctx, &value, method, args...)
	})
	return value, err
}

func word(n uint64) (w common.Hash) {
	binary.BigEndian.PutUint64(w[24:], n)
	return w
}

func (r Identity) Verify(ctx context.Context, el *ethclient.Client, h *types.Header, genesisAnchor protocol.BlockAnchor) error {
	at := h.Hash()
	if err := r.verifySettlement(ctx, el, at, genesisAnchor); err != nil {
		return err
	}
	if err := verifyProxy(ctx, el, at, "registry", genesis.BridgeDeployment{Account: r.Registry, CodeHash: r.RegistryCodeHash}); err != nil {
		return err
	}
	return r.VerifyRegistry(ctx, el, at)
}

func (r Identity) VerifyRegistry(ctx context.Context, el *ethclient.Client, at common.Hash) error {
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
func (c View) VerifyDispatcher(ctx context.Context, el *ethclient.Client, image *genesis.Image, hash common.Hash) error {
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

func (r Identity) verifySettlement(ctx context.Context, el *ethclient.Client, at common.Hash, genesisAnchor protocol.BlockAnchor) error {
	if err := verifyProxy(ctx, el, at, "settlement", genesis.BridgeDeployment{Account: r.Address, CodeHash: r.ProxyCodeHash}); err != nil {
		return err
	}
	anchor := make([]byte, 0, 4*common.HashLength)
	for _, hash := range []common.Hash{genesisAnchor.BlockID, genesisAnchor.ConsensusRoot, genesisAnchor.ExecutionHash, genesisAnchor.ExecutionRoot} {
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

func (r Identity) Latest(ctx context.Context, el *ethclient.Client, at common.Hash) (checkpoint.VerifiedAccepted, common.Hash, error) {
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
func (r Identity) acceptedAt(ctx context.Context, el *ethclient.Client, at common.Hash, height uint64) (checkpoint.VerifiedAccepted, common.Hash, error) {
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
