package genesis

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol/bridge"
)

// InstanceTransition schedules the second tree at a source-chain block number.
type InstanceTransition struct {
	SuccessorInstance common.Hash
	SuccessorCapacity uint64
	ActivationBlock   uint64
}

// GenericBridge binds both historical source routes for a fresh bridge development network.
type GenericBridge struct {
	L1Transition, L2Transition                InstanceTransition
	Owner, L1METISToken                       common.Address
	L1ChainID                                 uint64
	Settlement, Hub, Receiver                 BridgeProxy
	SettlementInstance, SettlementProfile     common.Hash
	L1OutboxInstance, L2OutboxInstance        common.Hash
	EpochCapacity, MaxTargetGas, MaxDataBytes uint64
	FixedFeeWei                               *big.Int
}
type BridgeDeployment struct {
	Account  common.Address
	CodeHash common.Hash
}
type BridgeProxy struct{ Proxy, Implementation BridgeDeployment }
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
		{"L2BridgeFeeVault", a.L2BridgeFeeVault, nil},
		{"GenericCallerFactory", a.L2CallerFactory, []any{a.L2BridgeDispatcher}},
		{dispatcher, a.L2BridgeDispatcher, []any{b.Owner, b.domain(m, o, bridge.EthereumToMetis), m.ExecutionGenesisHeight, route, b.Hub, b.EpochCapacity, b.L1Transition}},
		{outbox, a.L2Outbox, []any{b.Owner, b.domain(m, o, bridge.MetisToEthereum), cfg, route, b.Receiver, b.L2Transition}},
	}
}

func (b GenericBridge) validate(m Manifest) error {
	if b.L1METISToken == (common.Address{}) || b.Owner == (common.Address{}) || b.FixedFeeWei == nil || b.FixedFeeWei.Sign() < 0 || b.FixedFeeWei.BitLen() > 256 || b.L1OutboxInstance == (common.Hash{}) || b.L2OutboxInstance == (common.Hash{}) {
		return errors.New("invalid Generic bridge manifest")
	}
	for _, route := range []BridgeProxy{b.Settlement, b.Hub, b.Receiver} {
		for _, d := range []BridgeDeployment{route.Proxy, route.Implementation} {
			if d.Account == (common.Address{}) || d.CodeHash == (common.Hash{}) {
				return errors.New("missing historical bridge deployment")
			}
		}
	}
	for _, entry := range []struct {
		old      common.Hash
		t        InstanceTransition
		baseline uint64
	}{{b.L1OutboxInstance, b.L1Transition, 0}, {b.L2OutboxInstance, b.L2Transition, m.ExecutionGenesisHeight}} {
		if entry.t != (InstanceTransition{}) && (entry.t.SuccessorInstance == (common.Hash{}) || entry.t.SuccessorInstance == entry.old || entry.t.SuccessorCapacity == 0 || entry.t.SuccessorCapacity > 1<<32 || entry.t.ActivationBlock <= entry.baseline) {
			return errors.New("invalid outbox instance transition")
		}
	}
	return nil
}
