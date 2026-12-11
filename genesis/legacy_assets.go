package genesis

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"slices"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/abimethod"
)

var (
	l1TokenMethod  = abimethod.New("l1Token()")
	l2BridgeMethod = abimethod.New("l2Bridge()")
	decimalsMethod = abimethod.New("decimals()")
)

const (
	standardERC20Asset        = 1
	nativeETHAsset            = 2
	nativeMETISAsset          = 3
	legacyERC20Representation = 2
	l2ETHRepresentation       = 3
	nativeMETISRepresentation = 4
)

// LegacyAssetApproval uses the registerLegacy ABI. Both chains commit the same
// descriptor, controller identity and funding acceptance before enabling a direction.
type LegacyAssetApproval struct {
	Mapping struct {
		L1Network, L2Network, AssetId                          common.Hash
		Version                                                uint32
		AssetType, RepresentationKind                          uint8
		L1Token, L2Token, L1Adapter, L2Adapter                 common.Address
		L1TokenCode, L2TokenCode, L1AdapterCode, L2AdapterCode common.Hash
		Decimals, Directions                                   uint8
		ServiceGasUnits                                        uint64
		L1Escrow                                               common.Address
	}
	Acceptance struct {
		LiabilityRoot, BackingBlockHash, SettlementEvidence common.Hash
		TotalLiability, AttributableBacking                 *big.Int
	}
}

func (m Manifest) verifyMappingApprovals(artifacts string, l1, controllerHash common.Hash, accounts map[common.Hash]migrationAccount) error {
	ref := m.Migration
	if len(ref.AssetApprovals) == 0 {
		if ref.ApprovedMappings != (common.Hash{}) {
			return errors.New("missing legacy mapping approvals")
		}
		return nil
	}
	if m.GenericBridge == nil {
		return errors.New("legacy asset approval requires bridge deployments")
	}
	inputs, err := legacyApprovalInputs(artifacts)
	if err != nil {
		return err
	}
	domain := crypto.Keccak256([]byte("METIS_LEGACY_MAPPING_APPROVAL_V1"))
	leaves := make([]common.Hash, 0, len(ref.AssetApprovals))
	assetDomain := crypto.Keccak256([]byte("METIS_ASSET_ID_V1"))
	type mappingVersion struct {
		asset   common.Hash
		version uint32
	}
	versions := make(map[mappingVersion]bool)
	for _, approval := range ref.AssetApprovals {
		mapping, a := approval.Mapping, approval.Acceptance
		if err := approval.verifyAcceptance(l1, m.Instance); err != nil {
			return err
		}
		id := crypto.Keccak256Hash(assetDomain, l1[:], common.LeftPadBytes([]byte{mapping.AssetType}, 32), common.LeftPadBytes(mapping.L1Token[:], 32))
		version := mappingVersion{id, mapping.Version}
		if id != mapping.AssetId || mapping.Version == 0 || versions[version] {
			return errors.New("invalid or repeated legacy asset mapping version")
		}
		versions[version] = true
		if err := approval.verifyRepresentation(m, accounts); err != nil {
			return err
		}
		descriptor, err := inputs[:1].Pack(mapping)
		if err != nil {
			return err
		}
		funding, err := inputs[1:2].Pack(a)
		if err != nil {
			return err
		}
		leaves = append(leaves, crypto.Keccak256Hash(domain, descriptor, common.LeftPadBytes(legacyController[:], 32), controllerHash[:], funding))
	}

	if approvalRoot(leaves) != ref.ApprovedMappings {
		return errors.New("frozen legacy mapping root differs")
	}
	return nil
}

// checkOpeningLiabilities measures the minimum inherited debt at the accepted Genesis cut.
// Every approval for an underlying covers its entire debt, regardless of representations or versions.
func (m Manifest) checkOpeningLiabilities(evm *vm.EVM) error {
	ref := m.Migration
	// One L2 representation can have several versions. Verify each descriptor's identity and
	// decimals against its token, and count each preserved token once even when still disabled.
	approved := make(map[common.Address]historicalTokenIdentity)
	debts := make(map[common.Address]*big.Int)
	for _, a := range ref.AssetApprovals {
		d := a.Mapping
		if d.AssetType != standardERC20Asset {
			continue
		}
		id := historicalTokenIdentity{d.L1Token, d.Decimals}
		if prev, ok := approved[d.L2Token]; ok && prev != id {
			return errors.New("conflicting approved historical token identity")
		}
		approved[d.L2Token] = id
		debts[d.L1Token] = new(big.Int)
	}
	if len(approved) != 0 {
		seen := make(map[common.Address]bool)
		for _, token := range ref.PreservedTokens {
			if seen[token] {
				continue
			}
			seen[token] = true
			if err := addHistoricalDebt(evm, token, approved, debts); err != nil {
				return err
			}
		}
	}
	return m.verifyOpeningDebt(evm, debts)
}

func (approval LegacyAssetApproval) verifyRepresentation(m Manifest, accounts map[common.Hash]migrationAccount) error {
	mapping := approval.Mapping
	if mapping.L1Adapter == (common.Address{}) || mapping.L2Adapter == (common.Address{}) || mapping.L1Escrow == (common.Address{}) ||
		mapping.L1AdapterCode == (common.Hash{}) || mapping.L2AdapterCode == (common.Hash{}) {
		return errors.New("missing legacy mapping adapter or escrow")
	}
	system := systemAddresses
	switch mapping.AssetType {
	case standardERC20Asset:
		if mapping.RepresentationKind != legacyERC20Representation || !slices.Contains(m.Migration.PreservedTokens, mapping.L2Token) ||
			mapping.L2Token == wrappedMetis || mapping.L2Token == (common.Address{}) ||
			mapping.L2Token == system.L2ETH || mapping.L2Token == system.L2NativeReserve {
			return errors.New("approved token outside preserved historical inventory")
		}
		if mapping.L1Token == (common.Address{}) || mapping.L1Token == m.GenericBridge.L1METISToken || mapping.L1TokenCode == (common.Hash{}) {
			return errors.New("invalid legacy ERC20 underlying")
		}
	case nativeETHAsset:
		if mapping.RepresentationKind != l2ETHRepresentation || mapping.L2Token != system.L2ETH ||
			mapping.L1Token != (common.Address{}) || mapping.L1TokenCode != (common.Hash{}) || mapping.Decimals != 18 {
			return errors.New("invalid legacy native ETH mapping")
		}
	case nativeMETISAsset:
		if mapping.RepresentationKind != nativeMETISRepresentation || mapping.L2Token != system.L2NativeReserve ||
			mapping.L1Token != m.GenericBridge.L1METISToken || mapping.L1TokenCode == (common.Hash{}) || mapping.Decimals != 18 {
			return errors.New("invalid legacy native METIS mapping")
		}
	default:
		return errors.New("unsupported legacy asset type")
	}
	key := crypto.Keccak256Hash(mapping.L2Token[:])
	if account, exists := accounts[key]; !exists || account.CodeHash == types.EmptyCodeHash || account.CodeHash != mapping.L2TokenCode {
		return errors.New("approved legacy representation code differs")
	}
	return nil
}

func approvalRoot(leaves []common.Hash) common.Hash {
	// Complete binary tree with sorted leaves, as in OpenZeppelin's Merkle tree.
	slices.SortFunc(leaves, func(a, b common.Hash) int { return bytes.Compare(a[:], b[:]) })
	nodes := make([]common.Hash, 2*len(leaves)-1)
	for j, h := range leaves {
		nodes[len(nodes)-1-j] = h
	}
	for j := len(leaves) - 2; j >= 0; j-- {
		a, b := nodes[2*j+1], nodes[2*j+2]
		if bytes.Compare(a[:], b[:]) > 0 {
			a, b = b, a
		}
		nodes[j] = crypto.Keccak256Hash(a[:], b[:])
	}
	return nodes[0]
}

func (approval LegacyAssetApproval) verifyAcceptance(l1, l2 common.Hash) error {
	mapping, a := approval.Mapping, approval.Acceptance
	if mapping.L2Network != l2 || mapping.L1Network != l1 || mapping.Directions == 0 || mapping.Directions > 3 {
		return errors.New("invalid legacy mapping network or directions")
	}
	if a.LiabilityRoot == (common.Hash{}) || a.BackingBlockHash == (common.Hash{}) || a.SettlementEvidence == (common.Hash{}) ||
		a.TotalLiability == nil || a.TotalLiability.Sign() < 0 || a.AttributableBacking == nil ||
		a.AttributableBacking.BitLen() > 256 || a.AttributableBacking.Cmp(a.TotalLiability) < 0 {
		return errors.New("invalid legacy mapping funding acceptance")
	}
	return nil
}

func historicalWord(evm *vm.EVM, token common.Address, method abimethod.Method) (common.Hash, error) {
	data, _, err := evm.StaticCall(common.Address{}, token, method.ID[:], vm.NewGasBudget(params.MaxTxGas, 0))
	if err != nil || len(data) != common.HashLength {
		return common.Hash{}, fmt.Errorf("historical token %s %s returned an invalid word", token, method.Signature)
	}
	return common.BytesToHash(data), nil
}

type historicalTokenIdentity struct {
	underlying common.Address
	decimals   uint8
}

func addHistoricalDebt(evm *vm.EVM, token common.Address, approved map[common.Address]historicalTokenIdentity, debts map[common.Address]*big.Int) error {
	word, err := historicalWord(evm, token, l1TokenMethod)
	if err != nil {
		return err
	}
	underlying := common.BytesToAddress(word[:])
	if common.BytesToHash(underlying[:]) != word || underlying == (common.Address{}) {
		return fmt.Errorf("invalid historical underlying at %s", token)
	}
	if id, ok := approved[token]; ok {
		bridge, err := historicalWord(evm, token, l2BridgeMethod)
		if err != nil {
			return err
		}
		decimals, err := historicalWord(evm, token, decimalsMethod)
		if err != nil {
			return err
		}
		if underlying != id.underlying || bridge != common.BytesToHash(legacyController[:]) || decimals != common.BytesToHash([]byte{id.decimals}) {
			return fmt.Errorf("approved historical identity or decimals differ at %s", token)
		}
	}
	total := debts[underlying]
	if total == nil {
		return nil
	}
	supply, err := historicalWord(evm, token, totalSupplyMethod)
	if err != nil {
		return err
	}
	total.Add(total, supply.Big())
	return nil
}

func legacyApprovalInputs(artifacts string) (abi.Arguments, error) {
	raw, err := fs.ReadFile(os.DirFS(artifacts), "LegacyAssetMappingRegistry.sol/LegacyAssetMappingRegistry.json")
	if err != nil {
		return nil, err
	}
	var artifact struct{ ABI json.RawMessage }
	if err = json.Unmarshal(raw, &artifact); err != nil {
		return nil, err
	}
	contract, err := abi.JSON(bytes.NewReader(artifact.ABI))
	if err != nil {
		return nil, err
	}
	inputs := contract.Methods["registerLegacy"].Inputs
	if len(inputs) != 3 {
		return nil, errors.New("missing legacy registry acceptance ABI")
	}
	return inputs, nil
}

func (m Manifest) verifyOpeningDebt(evm *vm.EVM, debts map[common.Address]*big.Int) error {
	ref := m.Migration
	for _, a := range ref.AssetApprovals {
		var required *big.Int
		switch a.Mapping.AssetType {
		case nativeETHAsset:
			required = ref.L2ETHSupplyWei.ToBig() // checked against the installed L2ETH totalSupply
		case nativeMETISAsset:
			required = new(big.Int).Sub(wei(m.SupplyGwei), evm.StateDB.GetBalance(systemAddresses.L2NativeReserve).ToBig())
		default:
			required = debts[a.Mapping.L1Token]
		}
		if required == nil || a.Acceptance.TotalLiability.Cmp(required) < 0 {
			return fmt.Errorf("approved liability below Genesis supply for asset %s", a.Mapping.AssetId)
		}
	}
	return nil
}
