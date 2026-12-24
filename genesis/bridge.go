package genesis

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
)

// GenericBridge binds the two approved bridge routes for Fresh and Legacy Genesis.
type GenericBridge struct {
	RegistryOwner, OutboxOwner, DispatcherOwner, L1METISToken    common.Address
	L1ChainID                                                    uint64
	Settlement, Hub, Receiver, Escrow, Registry, HistoryRegistry BridgeDeployment
	HistoryInstance                                              common.Hash
	HistoryVersion                                               protocol.HistoryVersion // Initial deployment approval only.
	L1BridgeVersion, L2BridgeVersion                             protocol.BridgeVersion
	SettlementInstance                                           common.Hash
	L1OutboxInstanceID, L2OutboxInstanceID                       common.Hash
	EpochCapacity, MaxTargetGas, MaxDataBytes                    uint64
	FixedFeeWei                                                  *big.Int
}

// BridgeDeployment pins the permanent proxy and its runtime. Governance
// is responsible for compatible implementations at each historical root.
type BridgeDeployment struct {
	Account  common.Address
	CodeHash common.Hash
}

// checkBridgeBindings matches the private proxy deployment and
// AcceptedStorage.Route words on both sides of the bridge to the manifest.
func (i *Image) checkBridgeBindings(dispatcher []byte, read func(common.Address, common.Hash) common.Hash) error {
	b := i.manifest.GenericBridge
	a := systemAddresses
	const (
		outboxSettlement = 5
		dispatcherHub    = 5
		routeWords       = 4
	)
	matchesProxy := func(addr common.Address, start byte, route BridgeDeployment) bool {
		for offset, expected := range [...]common.Hash{
			common.BytesToHash(route.Account[:]), route.CodeHash,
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
	if !matchesProxy(a.L2BridgeDispatcher, dispatcherHub, b.Hub) {
		return errors.New("L2BridgeDispatcher source Hub differs from manifest")
	}
	matchesSettlement := func(addr common.Address, start byte) bool {
		return matchesProxy(addr, start, b.Settlement) &&
			read(addr, common.Hash{31: start + 2}) == i.manifest.Instance &&
			read(addr, common.Hash{31: start + 3}) == b.SettlementInstance
	}
	if !matchesSettlement(a.L2Outbox, outboxSettlement) {
		return errors.New("bridge settlement differs from manifest")
	}
	// Slot 4 packs pause, feeVersion and both limits, starting at the low byte.
	// This checks only the Genesis baseline, including hashed-key state packages.
	var limits common.Hash
	limits[30] = 1
	binary.BigEndian.PutUint64(limits[15:23], b.MaxTargetGas)
	binary.BigEndian.PutUint64(limits[7:15], b.MaxDataBytes)
	if read(a.L2Outbox, common.Hash{31: 4}) != limits {
		return errors.New("L2Outbox initial pause, fee version or Generic limits differ from manifest")
	}
	if read(a.L2Outbox, common.Hash{31: 11}) != (common.Hash{}) {
		return errors.New("L2Outbox must be unverified at Genesis")
	}
	if read(a.L2Outbox, common.Hash{31: 12}) != common.BigToHash(b.FixedFeeWei) {
		return errors.New("L2Outbox fixedFee() differs from manifest")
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
	Deployment        BridgeDeployment
	Network, Instance common.Hash
}

func (b GenericBridge) domain(m Manifest, o origin, direction uint8) bridge.SourceDomain {
	d := bridge.SourceDomain{
		SourceChainId: new(big.Int).SetUint64(b.L1ChainID), SourceNetworkInstanceId: o.EthereumNetworkIdentity,
		TargetChainId: new(big.Int).SetUint64(m.ChainID), TargetNetworkInstanceId: m.Instance,
		OutboxInstanceId: b.L1OutboxInstanceID, BridgeVersion: b.L1BridgeVersion, Direction: direction,
	}
	if direction == bridge.MetisToEthereum {
		d.SourceChainId, d.TargetChainId = d.TargetChainId, d.SourceChainId
		d.SourceNetworkInstanceId, d.TargetNetworkInstanceId = d.TargetNetworkInstanceId, d.SourceNetworkInstanceId
		d.OutboxInstanceId = b.L2OutboxInstanceID
		d.BridgeVersion = b.L2BridgeVersion
	}
	return d
}

func (b GenericBridge) deployments(m Manifest, o origin) []deployment {
	a := systemAddresses
	route := bridgeSettlement{b.Settlement, m.Instance, b.SettlementInstance}
	cfg := struct {
		MaxTargetGas, MaxDataBytes, Capacity, GenesisE uint64
		FixedFee                                       *big.Int
	}{b.MaxTargetGas, b.MaxDataBytes, b.EpochCapacity, m.ExecutionGenesisHeight, b.FixedFeeWei}
	registry := deployment{"L2AssetMappingRegistry", a.L2AssetMappingRegistry, []any{b.RegistryOwner, b.assetDomain(o.EthereumNetworkIdentity, m.Instance), b.L1METISToken}}
	if m.Migration != nil {
		registry.name = "LegacyL2AssetMappingRegistry"
		registry.args = append(registry.args, m.Migration.ApprovedMappings, m.Migration.PreservedTokens)
	}
	return []deployment{
		registry,
		{"L2BridgeETH", a.L2ETH, nil},
		{"L2NativeReserve", a.L2NativeReserve, nil},
		{"GenericCallerFactory", a.L2CallerFactory, []any{a.L2BridgeDispatcher}},
		{"L2BridgeDispatcher", a.L2BridgeDispatcher, []any{b.DispatcherOwner, b.domain(m, o, bridge.EthereumToMetis), b.Hub, b.EpochCapacity, b.Escrow.Account}},
		{"L2Outbox", a.L2Outbox, []any{b.OutboxOwner, b.domain(m, o, bridge.MetisToEthereum), cfg, route, b.Receiver, b.Escrow.Account}},
	}
}

func (b GenericBridge) validate() error {
	if b.MaxTargetGas == 0 || b.L1METISToken == (common.Address{}) || b.RegistryOwner == (common.Address{}) || b.OutboxOwner == (common.Address{}) || b.DispatcherOwner == (common.Address{}) || b.FixedFeeWei == nil || b.FixedFeeWei.Sign() < 0 || b.FixedFeeWei.BitLen() > 256 || b.L1OutboxInstanceID == (common.Hash{}) || b.L2OutboxInstanceID == (common.Hash{}) {
		return errors.New("invalid Generic bridge manifest")
	}
	if b.L1BridgeVersion != bridge.Version1 || b.L2BridgeVersion != bridge.Version1 {
		return errors.New("unsupported bridge version")
	}
	if b.EpochCapacity == 0 || b.EpochCapacity > 1<<32 {
		return errors.New("invalid bridge epoch capacity")
	}
	if b.SettlementInstance == (common.Hash{}) {
		return errors.New("invalid settlement instance")
	}
	// The development Genesis approves H1 at deployment. Runtime checkpoints
	// use the version proven at checkpointVersions[id] on the approved proxy.
	if b.HistoryVersion != checkpoint.HistoryV1 || b.HistoryInstance == (common.Hash{}) {
		return errors.New("invalid history registry identity")
	}
	for _, d := range []BridgeDeployment{b.Settlement, b.Hub, b.Receiver, b.Escrow, b.Registry, b.HistoryRegistry} {
		if d.Account == (common.Address{}) || d.CodeHash == (common.Hash{}) {
			return errors.New("missing historical bridge deployment")
		}
	}
	return nil
}

// This is the canonical result of factory CREATE2 for Metis.NativeTransfer.v1.
// deployNativeTransfer checks the actual creation bytecode and deployed code.
var nativeTransferAddress = common.HexToAddress("0x8028b52B2d58dc3034aca121E53Fc9c0F51c6657")

type bridgeAssetDomain struct {
	L1Network, L2Network                                                common.Hash
	L1Registry, L1Hub, L1Dispatcher, L1Escrow                           common.Address
	L2Registry, L2Outbox, L2Dispatcher, L2NativeReserve, NativeTransfer common.Address
}

func (b GenericBridge) assetDomain(l1, l2 common.Hash) bridgeAssetDomain {
	a := systemAddresses
	return bridgeAssetDomain{
		l1, l2, b.Registry.Account, b.Hub.Account, b.Receiver.Account, b.Escrow.Account,
		a.L2AssetMappingRegistry, a.L2Outbox, a.L2BridgeDispatcher, a.L2NativeReserve, nativeTransferAddress,
	}
}

// The address order remains Ethereum first even for withdrawals.
func (d bridgeAssetDomain) hash() common.Hash {
	words := [][]byte{crypto.Keccak256([]byte("METIS_ASSET_DOMAIN_V1")), d.L1Network[:], d.L2Network[:]}
	for _, addr := range [...]common.Address{d.L1Registry, d.L1Hub, d.L1Dispatcher, d.L1Escrow, d.L2Registry, d.L2Outbox, d.L2Dispatcher, d.L2NativeReserve, d.NativeTransfer} {
		words = append(words, common.LeftPadBytes(addr[:], 32))
	}
	return crypto.Keccak256Hash(words...)
}
