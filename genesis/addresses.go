package genesis

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/protocol"
)

// These addresses are fixed by the execution protocol. SystemAddresses.sol
// and the public profile carry the same bindings for Solidity, Rust and JavaScript.
var systemAddresses = struct {
	SystemCaller           common.Address
	L2ETH                  common.Address
	L1Origin               common.Address
	L2RequestHub           common.Address
	L2DepositEscrow        common.Address
	L2Treasury             common.Address
	L2DAFeeVault           common.Address
	L2DARegistry           common.Address
	L2ExecutorRegistry     common.Address
	L2BridgeDispatcher     common.Address
	L2Outbox               common.Address
	L2NativeReserve        common.Address
	L2AssetAdapterRegistry common.Address
	L2CallerFactory        common.Address
	L2FeeLedger            common.Address
	L2BridgeFeeVault       common.Address
}{
	SystemCaller:           params.SystemAddress,
	L2ETH:                  common.HexToAddress("0x420000000000000000000000000000000000000A"),
	L1Origin:               common.HexToAddress("0x4200000000000000000000000000000000001000"),
	L2RequestHub:           protocol.RequestHubAddress(),
	L2DepositEscrow:        common.HexToAddress("0x4200000000000000000000000000000000001101"),
	L2Treasury:             common.HexToAddress("0x4200000000000000000000000000000000001102"),
	L2DAFeeVault:           common.HexToAddress("0x4200000000000000000000000000000000001103"),
	L2DARegistry:           common.HexToAddress("0x4200000000000000000000000000000000001105"),
	L2ExecutorRegistry:     common.HexToAddress("0x4200000000000000000000000000000000001106"),
	L2BridgeDispatcher:     common.HexToAddress("0x4200000000000000000000000000000000002000"),
	L2Outbox:               common.HexToAddress("0x4200000000000000000000000000000000002001"),
	L2NativeReserve:        common.HexToAddress("0x4200000000000000000000000000000000002100"),
	L2AssetAdapterRegistry: common.HexToAddress("0x4200000000000000000000000000000000002101"),
	L2CallerFactory:        common.HexToAddress("0x4200000000000000000000000000000000002200"),
	L2FeeLedger:            common.HexToAddress("0x4200000000000000000000000000000000002300"),
	L2BridgeFeeVault:       common.HexToAddress("0x4200000000000000000000000000000000002301"),
}

// FeeVaultAddresses identifies the two operating vaults and the DA authority.
func FeeVaultAddresses() (treasury, vault, registry common.Address) {
	a := systemAddresses
	return a.L2Treasury, a.L2DAFeeVault, a.L2DARegistry
}

func ExecutorRegistryAddress() common.Address { return systemAddresses.L2ExecutorRegistry }

func RequestHubAddress() common.Address { return systemAddresses.L2RequestHub }

func OriginAddress() common.Address { return systemAddresses.L1Origin }

// OriginCapacity is L1Origin.CAPACITY, the length of its record ring.
func OriginCapacity() uint64 { return development.OriginCapacity }

// AssetReserveAddresses returns the pinned Metis mapping registry and native custody account.
func AssetReserveAddresses() (registry, reserve common.Address) {
	return systemAddresses.L2AssetAdapterRegistry, systemAddresses.L2NativeReserve
}
