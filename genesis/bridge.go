package genesis

import (
	"bytes"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm/runtime"

	"github.com/metisl2/metis/protocol/bridge"
)

// GenericBridge binds both historical source routes for a fresh bridge development network.
type GenericBridge struct {
	Owner, L1METISToken                        common.Address
	L1ChainID                                  uint64
	Settlement, Hub, Receiver, HistoryRegistry BridgeProxy
	HistoryInstance, HistoryProfile            common.Hash
	SettlementInstance, SettlementProfile      common.Hash
	L1OutboxInstance, L2OutboxInstance         common.Hash
	EpochCapacity, MaxTargetGas, MaxDataBytes  uint64
	FixedFeeWei                                *big.Int
}
type BridgeDeployment struct {
	Account  common.Address
	CodeHash common.Hash
}
type BridgeProxy struct{ Proxy, Implementation BridgeDeployment }

// checkBridgeBindings matches the private DeploymentProof.Proxy and
// AcceptedStorage.Route words on both sides of the bridge to the manifest.
func (i *Image) checkBridgeBindings(dispatcher []byte, read func(common.Address, common.Hash) common.Hash) error {
	b := i.manifest.GenericBridge
	a := systemAddresses
	const (
		outboxSettlement     = 8
		dispatcherSettlement = 11
		routeWords           = 7
	)
	matchesProxy := func(addr common.Address, start byte, route BridgeProxy) bool {
		for offset, expected := range [...]common.Hash{
			common.BytesToHash(route.Proxy.Account[:]), route.Proxy.CodeHash,
			common.BytesToHash(route.Implementation.Account[:]), route.Implementation.CodeHash,
		} {
			if read(addr, common.Hash{31: start + byte(offset)}) != expected {
				return false
			}
		}
		return true
	}
	if !matchesProxy(a.L2Outbox, outboxSettlement+routeWords, b.Receiver) {
		return errors.New("L2Outbox receiver differs from manifest")
	}
	if !matchesProxy(a.L2BridgeDispatcher, dispatcherSettlement+routeWords, b.Hub) {
		return errors.New("L2BridgeDispatcher source Hub differs from manifest")
	}
	matchesSettlement := func(addr common.Address, start byte) bool {
		return matchesProxy(addr, start, b.Settlement) &&
			read(addr, common.Hash{31: start + 4}) == i.manifest.Instance &&
			read(addr, common.Hash{31: start + 5}) == b.SettlementInstance &&
			read(addr, common.Hash{31: start + 6}) == b.SettlementProfile
	}
	if !matchesSettlement(a.L2Outbox, outboxSettlement) || !matchesSettlement(a.L2BridgeDispatcher, dispatcherSettlement) {
		return errors.New("bridge settlement differs from manifest")
	}
	// The packed tree word at Genesis contains only capacity, with zero count.
	outbound, err := b.domain(i.manifest, i.origin, bridge.MetisToEthereum).Hash()
	if err != nil {
		return err
	}
	slot := bridge.OutboxTreeSlot(outbound)
	if read(a.L2Outbox, slot) != common.BigToHash(new(big.Int).SetUint64(b.EpochCapacity)) {
		return errors.New("L2Outbox tree differs from manifest")
	}
	// The inbound domain is immutable. Inspect it before a node or an
	// executor uses the package, even when the EL state is not installed.
	inbound, err := b.domain(i.manifest, i.origin, bridge.EthereumToMetis).Hash()
	if err != nil {
		return err
	}
	el := i.Execution
	cfg := runtime.Config{ChainConfig: el.Config, Time: el.Timestamp, GasLimit: el.GasLimit}
	got, _, err := runtime.Execute(dispatcher, sourceDomainMethod.ID[:], &cfg)
	if err != nil || !bytes.Equal(got, inbound[:]) {
		return errors.New("L2BridgeDispatcher sourceDomain() differs from manifest")
	}
	return nil
}

type bridgeSettlement struct {
	Deployment                 BridgeProxy
	Network, Instance, Profile common.Hash
}

func (b GenericBridge) domain(m Manifest, o origin, direction uint8) bridge.SourceDomain {
	d := bridge.SourceDomain{
		SourceChainId: new(big.Int).SetUint64(b.L1ChainID), SourceNetworkInstanceId: o.EthereumNetworkIdentity,
		TargetChainId: new(big.Int).SetUint64(m.ChainID), TargetNetworkInstanceId: m.Instance,
		OutboxInstanceId: b.L1OutboxInstance, MessageVersion: 1, CommitmentVersion: 1, Direction: direction,
	}
	if direction == bridge.MetisToEthereum {
		d.SourceChainId, d.TargetChainId = d.TargetChainId, d.SourceChainId
		d.SourceNetworkInstanceId, d.TargetNetworkInstanceId = d.TargetNetworkInstanceId, d.SourceNetworkInstanceId
		d.OutboxInstanceId = b.L2OutboxInstance
	}
	return d
}

func (b GenericBridge) deployments(m Manifest, o origin) []deployment {
	a := systemAddresses
	route := bridgeSettlement{b.Settlement, m.Instance, b.SettlementInstance, b.SettlementProfile}
	cfg := struct {
		MaxTargetGas, MaxDataBytes, Capacity, GenesisE uint64
		FixedFee                                       *big.Int
	}{b.MaxTargetGas, b.MaxDataBytes, b.EpochCapacity, m.ExecutionGenesisHeight, b.FixedFeeWei}
	registry := deployment{"AssetMappingRegistry", a.L2AssetAdapterRegistry, []any{b.Owner, o.EthereumNetworkIdentity, m.Instance, false, b.L1METISToken, a.L2Outbox, a.L2BridgeDispatcher}}
	dispatcher, outbox := "L2BridgeDispatcher", "L2Outbox"
	if m.Migration != nil {
		registry.name = "LegacyAssetMappingRegistry"
		registry.args = append(registry.args, m.Migration.ApprovedMappings)
		dispatcher, outbox = "LegacyL2BridgeDispatcher", "LegacyL2Outbox"
	}
	return []deployment{
		registry,
		{"L2BridgeETH", a.L2ETH, nil},
		{"L2NativeReserve", a.L2NativeReserve, nil},
		{"GenericCallerFactory", a.L2CallerFactory, []any{a.L2BridgeDispatcher}},
		{dispatcher, a.L2BridgeDispatcher, []any{b.Owner, b.domain(m, o, bridge.EthereumToMetis), m.ExecutionGenesisHeight, route, b.Hub, b.EpochCapacity}},
		{outbox, a.L2Outbox, []any{b.Owner, b.domain(m, o, bridge.MetisToEthereum), cfg, route, b.Receiver}},
	}
}

func (b GenericBridge) validate() error {
	if b.L1METISToken == (common.Address{}) || b.Owner == (common.Address{}) || b.FixedFeeWei == nil || b.FixedFeeWei.Sign() < 0 || b.FixedFeeWei.BitLen() > 256 || b.L1OutboxInstance == (common.Hash{}) || b.L2OutboxInstance == (common.Hash{}) {
		return errors.New("invalid Generic bridge manifest")
	}
	if b.EpochCapacity == 0 || b.EpochCapacity > 1<<32 {
		return errors.New("invalid bridge epoch capacity")
	}
	if b.HistoryProfile == (common.Hash{}) || b.HistoryInstance == (common.Hash{}) {
		return errors.New("missing history registry identity")
	}
	for _, route := range []BridgeProxy{b.Settlement, b.Hub, b.Receiver, b.HistoryRegistry} {
		for _, d := range []BridgeDeployment{route.Proxy, route.Implementation} {
			if d.Account == (common.Address{}) || d.CodeHash == (common.Hash{}) {
				return errors.New("missing historical bridge deployment")
			}
		}
	}
	return nil
}
