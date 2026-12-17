package indexer

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

// HubOpening supplies the canonical proof arrays accepted by the L2 dispatcher.
type HubOpening struct {
	ProxyAccount, ImplementationSlot, ImplementationAccount [][]byte
	CountProof, RootProof                                   [][]byte
}

func hubKeys(domain common.Hash) (common.Hash, common.Hash) {
	slot := bridge.OutboxTreeSlot(domain)
	return slot, bridge.OutboxRootSlot(slot, 0, false)
}

func hubOpening(proxy, impl checkpoint.AccountOpening, count, root common.Hash) (HubOpening, error) {
	o := HubOpening{ProxyAccount: bytesList(proxy.AccountProof), ImplementationAccount: bytesList(impl.AccountProof)}
	for _, s := range proxy.StorageProof {
		switch s.Key {
		case checkpoint.ImplementationSlot:
			o.ImplementationSlot = bytesList(s.Proof)
		case count:
			o.CountProof = bytesList(s.Proof)
		case root:
			o.RootProof = bytesList(s.Proof)
		}
	}
	if len(o.ImplementationSlot) == 0 || len(o.CountProof) == 0 || len(o.RootProof) == 0 {
		return HubOpening{}, errors.New("incomplete historical Hub proof")
	}
	return o, nil
}

// The proxy opening is already authenticated at stateRoot. The implementation
// account and EIP-1967 word must also match the approved historical route.
func openImplementation(ctx context.Context, client *ethclient.Client, route genesis.BridgeProxy, stateRoot common.Hash, block rpc.BlockNumberOrHash, proxy *checkpoint.OpenedAccount) (*checkpoint.AccountOpening, error) {
	if proxy == nil || proxy.CodeHash != route.Proxy.CodeHash || proxy.Words[checkpoint.ImplementationSlot] != common.BytesToHash(route.Implementation.Account[:]) {
		return nil, errors.New("unapproved historical bridge proxy or implementation slot")
	}
	var proof checkpoint.AccountOpening
	if err := client.Client().CallContext(ctx, &proof, "eth_getProof", route.Implementation.Account, []common.Hash{}, block); err != nil {
		return nil, err
	}
	impl, err := proof.Open(stateRoot, route.Implementation.Account)
	if err != nil {
		return nil, err
	}
	if impl == nil || impl.CodeHash != route.Implementation.CodeHash {
		return nil, errors.New("unapproved historical bridge implementation code")
	}
	return &proof, nil
}

// EthereumOpening returns the exact locally retained proof for the active root
// at the given finalized source block, including a root reached at the epoch capacity.
func (x *Index) EthereumOpening(number uint64, domain common.Hash, epoch uint64) (HubOpening, error) {
	s, err := x.EthereumAt(number)
	if err != nil {
		return HubOpening{}, err
	}
	if !s.Deployed {
		return HubOpening{}, errors.New("ethereum Hub is absent at indexed block")
	}
	if s.Root.SourceDomain != domain || s.Root.Epoch != epoch {
		b, err := x.get(append(domainKey("e2m/opening/", domain, epoch), s.BlockHash[:]...))
		if err != nil {
			return HubOpening{}, err
		}
		var o HubOpening
		err = json.Unmarshal(b, &o)
		return o, err
	}
	if s.Root.EpochCount == 0 {
		return HubOpening{}, errors.New("empty Ethereum Outbox at indexed block")
	}
	raw, err := x.get(append([]byte("e2m/block/"), s.BlockHash[:]...))
	if err != nil {
		return HubOpening{}, err
	}
	var b ethereumBlock
	if err = json.Unmarshal(raw, &b); err != nil {
		return HubOpening{}, err
	}
	if b.Implementation == nil {
		return HubOpening{}, errors.New("missing Hub deployment opening")
	}
	count, root := hubKeys(domain)
	return hubOpening(b.Hub, *b.Implementation, count, root)
}

// HistoricalEthereumOpening opens a sealed epoch or closed instance at an
// indexed, finalized state root. Returned evidence is verified against both
// that state and the root reconstructed from contiguous source receipts.
func (x *Index) HistoricalEthereumOpening(ctx context.Context, client *ethclient.Client, image *genesis.Image, number uint64, domain common.Hash, epoch uint64) (bridge.RootIdentity, HubOpening, error) {
	var empty bridge.RootIdentity
	s, err := x.EthereumAt(number)
	if err != nil {
		return empty, HubOpening{}, err
	}
	identity, _, err := x.EpochAt(domain, epoch, number)
	if err != nil {
		return empty, HubOpening{}, err
	}
	o, err := x.EthereumOpening(number, domain, epoch)
	if err == nil || !errors.Is(err, pebble.ErrNotFound) {
		return identity, o, err
	}
	if client == nil {
		return empty, HubOpening{}, errors.New("historical Ethereum opening needs archival state")
	}
	route, _, _, ok := image.HubProfile(number)
	if !ok {
		return empty, HubOpening{}, errors.New("missing historical Hub configuration")
	}
	route, _, err = x.deploymentAt(image.Commitments.GenesisBlockID, route, number)
	if err != nil {
		return empty, HubOpening{}, err
	}
	countSlot, currentSlot := hubKeys(domain)
	sealedSlot := bridge.OutboxRootSlot(countSlot, epoch, true)
	keys := []common.Hash{checkpoint.ImplementationSlot, countSlot, currentSlot, sealedSlot}
	block := rpc.BlockNumberOrHashWithHash(s.BlockHash, true)
	var proxy checkpoint.AccountOpening
	if err = client.Client().CallContext(ctx, &proxy, "eth_getProof", route.Proxy.Account, keys, block); err != nil {
		return empty, HubOpening{}, err
	}
	hub, err := proxy.Open(s.StateRoot, route.Proxy.Account)
	if err != nil {
		return empty, HubOpening{}, err
	}
	impl, err := openImplementation(ctx, client, route, s.StateRoot, block, hub)
	if err != nil {
		return empty, HubOpening{}, err
	}
	packed := hub.Words[countSlot]
	count := binary.BigEndian.Uint64(packed[16:24])
	if packed.Big().BitLen() > 128 || binary.BigEndian.Uint64(packed[24:]) != identity.EpochCapacity || count < identity.RootGlobalCount {
		return empty, HubOpening{}, errors.New("historical Hub count does not cover indexed root")
	}
	selected := currentSlot
	if count > identity.RootGlobalCount {
		if identity.EpochCount != identity.EpochCapacity {
			return empty, HubOpening{}, errors.New("historical Hub count inconsistent with sealed epoch")
		}
		selected = sealedSlot
	}
	if hub.Words[selected] != identity.Root {
		return empty, HubOpening{}, errors.New("historical Hub root mismatch")
	}
	o, err = hubOpening(proxy, *impl, countSlot, selected)
	if err != nil {
		return empty, HubOpening{}, err
	}
	if x.readOnly {
		return identity, o, nil
	}
	encoded, err := json.Marshal(o)
	if err != nil {
		return empty, HubOpening{}, err
	}
	if err = x.db.Set(append(domainKey("e2m/opening/", domain, epoch), s.BlockHash[:]...), encoded, pebble.Sync); err != nil {
		return empty, HubOpening{}, err
	}
	return identity, o, nil
}
