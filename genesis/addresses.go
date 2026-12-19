package genesis

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/protocol"
)

// Addresses holds the fixed system caller and L2 predeploy bindings.
type Addresses struct {
	SystemCaller           common.Address
	L2ETH                  common.Address
	L1Origin               common.Address
	L2RequestHub           common.Address
	L2DepositEscrow        common.Address
	L2Treasury             common.Address
	L2OperationsVault      common.Address
	L2BridgeDispatcher     common.Address
	L2Outbox               common.Address
	L2NativeReserve        common.Address
	L2AssetAdapterRegistry common.Address
	L2CallerFactory        common.Address
	L2FeeLedger            common.Address
}

var systemAddresses = Addresses{
	SystemCaller:           params.SystemAddress,
	L2ETH:                  common.HexToAddress("0x420000000000000000000000000000000000000A"),
	L1Origin:               common.HexToAddress("0x4200000000000000000000000000000000001000"),
	L2RequestHub:           protocol.RequestHubAddress(),
	L2DepositEscrow:        common.HexToAddress("0x4200000000000000000000000000000000001101"),
	L2Treasury:             protocol.TreasuryAddress(),
	L2OperationsVault:      common.HexToAddress("0x4200000000000000000000000000000000001103"),
	L2BridgeDispatcher:     common.HexToAddress("0x4200000000000000000000000000000000002000"),
	L2Outbox:               common.HexToAddress("0x4200000000000000000000000000000000002001"),
	L2NativeReserve:        common.HexToAddress("0x4200000000000000000000000000000000002100"),
	L2AssetAdapterRegistry: common.HexToAddress("0x4200000000000000000000000000000000002101"),
	L2CallerFactory:        common.HexToAddress("0x4200000000000000000000000000000000002200"),
	L2FeeLedger:            common.HexToAddress("0x4200000000000000000000000000000000002300"),
}

// SystemAddresses returns a copy of the protocol bindings.
func SystemAddresses() Addresses { return systemAddresses }

// FeeVaultAddresses identifies the treasury and operations vault.
func FeeVaultAddresses() (treasury, vault common.Address) {
	a := systemAddresses
	return a.L2Treasury, a.L2OperationsVault
}

func RequestHubAddress() common.Address { return systemAddresses.L2RequestHub }

func DepositEscrowAddress() common.Address { return systemAddresses.L2DepositEscrow }

func OutboxAddress() common.Address { return systemAddresses.L2Outbox }

func OriginAddress() common.Address { return systemAddresses.L1Origin }

// AssetReserveAddresses returns the pinned Metis mapping registry and native custody account.
func AssetReserveAddresses() (registry, reserve common.Address) {
	return systemAddresses.L2AssetAdapterRegistry, systemAddresses.L2NativeReserve
}
