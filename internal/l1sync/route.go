package l1sync

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"net/url"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

type routeIdentity struct {
	checkpoint.AcceptedRoute
	GenesisHash, RegistryCodeHash common.Hash
	Registry                      common.Address
	FromBlock                     uint64 `json:",string"`
}

type route struct {
	routeIdentity
	Archives []string
}

func readRoute(path string, image *genesis.Image) (route, error) {
	r, err := jsonfile.Read[route](path)
	if err != nil {
		return r, err
	}
	var zero common.Hash
	var noAddress common.Address
	if r.GenesisHash != image.SourceAuthority().Genesis || r.Network != image.ConsensusProfile().Instance ||
		r.OutboxSchedule != image.FrozenExecution().OutboxSchedule {
		return r, errors.New("settlement route differs from approved Genesis")
	}
	if r.Address == noAddress || r.Implementation == noAddress || r.Registry == noAddress ||
		r.ProxyCodeHash == zero || r.ImplementationCodeHash == zero || r.RegistryCodeHash == zero ||
		r.Instance == zero || r.SettlementProfile == zero || r.FromBlock == 0 {
		return r, errors.New("incomplete settlement route")
	}
	if approved, ok := image.AcceptedRoute(); ok && approved != r.AcceptedRoute {
		return r, errors.New("settlement route differs from Genesis contract approval")
	}
	for _, archive := range r.Archives {
		u, err := url.Parse(archive)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
			return r, errors.New("invalid settlement Blob archive URL")
		}
	}
	return r, nil
}

func call(ctx context.Context, el *ethclient.Client, r route, at common.Hash, method string, words ...common.Hash) ([]byte, error) {
	data := crypto.Keccak256([]byte(method))[:4:4]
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

func (r route) verify(ctx context.Context, el *ethclient.Client, h *types.Header, genesis protocol.Head) error {
	at := h.Hash()
	for _, item := range []struct {
		account common.Address
		hash    common.Hash
	}{
		{r.Address, r.ProxyCodeHash}, {r.Implementation, r.ImplementationCodeHash}, {r.Registry, r.RegistryCodeHash},
	} {
		code, err := rpcCall(ctx, el, "eth_getCode", item.account, rpc.BlockNumberOrHashWithHash(at, true))
		if err != nil {
			return err
		}
		if len(code) == 0 || crypto.Keccak256Hash(code) != item.hash {
			return fmt.Errorf("settlement route code differs at %s", item.account)
		}
	}
	slot, err := rpcCall(ctx, el, "eth_getStorageAt", r.Address, checkpoint.ImplementationSlot, rpc.BlockNumberOrHashWithHash(at, true))
	if err != nil {
		return err
	}
	if len(slot) != common.HashLength || common.BytesToHash(slot) != common.BytesToHash(r.Implementation[:]) {
		return errors.New("settlement proxy implementation differs")
	}
	anchor := make([]byte, 0, 4*common.HashLength)
	for _, hash := range []common.Hash{genesis.BlockID, genesis.ConsensusRoot, genesis.ExecutionHash, genesis.ExecutionRoot} {
		anchor = append(anchor, hash[:]...)
	}
	for _, check := range []struct {
		method string
		want   []byte
	}{
		{"network()", r.Network[:]}, {"settlementInstance()", r.Instance[:]}, {"settlementProfile()", r.SettlementProfile[:]},
		{"genesisAnchor()", anchor}, {"historyRegistry()", common.LeftPadBytes(r.Registry[:], common.HashLength)},
	} {
		got, err := call(ctx, el, r, at, check.method)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, check.want) {
			return fmt.Errorf("settlement route identity differs at %s", check.method)
		}
	}
	return nil
}

func (r route) accepted(ctx context.Context, el *ethclient.Client, at common.Hash) (checkpoint.VerifiedAccepted, common.Hash, error) {
	var record checkpoint.VerifiedAccepted
	raw, err := call(ctx, el, r, at, "latestAcceptedHeight()")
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
	raw, err = call(ctx, el, r, at, "readAcceptedRecord(uint64)", word(h.Uint64()))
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
	record, err = checkpoint.VerifyAcceptedRecord(r.AcceptedRoute, h.Uint64(), id, words)
	return record, id, err
}
