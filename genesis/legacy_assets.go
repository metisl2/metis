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
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/protocol/bridge"
)

var (
	l1TokenMethod  = abimethod.New("l1Token()")
	l2BridgeMethod = abimethod.New("l2Bridge()")
	decimalsMethod = abimethod.New("decimals()")
)

// LegacyPair binds an original ERC20 to its underlying before either registry
// accepts a route. Several historical contracts can share the same underlying.
type LegacyPair struct {
	L1Token, L2Asset common.Address
}

// LegacyAssetApproval is the frozen part of one registerLegacy entry. The proof
// is derived from the complete list and is never included in the leaf.
type LegacyAssetApproval struct {
	Registration struct {
		L1Token, L2Asset       common.Address
		Generation             uint32
		Directions, Decimals   uint8
		L1CodeHash, L2CodeHash common.Hash
	}
	Funding struct {
		LiabilityRoot, BackingBlockHash, SettlementEvidence common.Hash
		TotalLiability, AttributableBacking                 *big.Int
	}
}

func (a LegacyAssetApproval) kind(m Manifest) uint8 {
	switch a.Registration.L1Token {
	case common.Address{}:
		return bridge.AssetETH
	case m.GenericBridge.L1METISToken:
		return bridge.AssetMETIS
	default:
		return bridge.AssetLegacy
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
	tag := crypto.Keccak256([]byte("METIS_LEGACY_MAPPING_APPROVAL_V1"))
	domain := m.GenericBridge.assetDomain(l1, m.Instance).hash()
	leaves := make([]common.Hash, 0, len(ref.AssetApprovals))
	type generation struct {
		token  common.Address
		number uint32
	}
	seen := make(map[generation]bool)
	for _, approval := range ref.AssetApprovals {
		d := approval.Registration
		if err := approval.verifyAcceptance(); err != nil {
			return err
		}
		key := generation{d.L1Token, d.Generation}
		if d.Generation == 0 || seen[key] {
			return errors.New("invalid or repeated legacy asset generation")
		}
		seen[key] = true
		if err := approval.verifyRepresentation(m, accounts); err != nil {
			return err
		}
		descriptor, err := inputs[:1].Pack(d)
		if err != nil {
			return err
		}
		funding, err := inputs[1:].Pack(approval.Funding)
		if err != nil {
			return err
		}
		kind := common.Hash{31: approval.kind(m)}
		leaves = append(leaves, crypto.Keccak256Hash(tag, domain[:], kind[:], descriptor, common.LeftPadBytes(legacyController[:], 32), controllerHash[:], funding))
	}

	if approvalRoot(leaves) != ref.ApprovedMappings {
		return errors.New("frozen legacy mapping root differs")
	}
	return nil
}

// checkOpeningLiabilities measures the minimum inherited debt at the accepted Genesis cut.
// Every approval for an underlying covers its entire debt, regardless of representations or versions.
func (m Manifest) checkOpeningLiabilities(evm *vm.EVM) error {
	inventory, err := m.legacyInventory(evm)
	if err != nil {
		return err
	}
	debts := make(map[common.Address]*big.Int)
	for _, record := range inventory {
		total := debts[record.L1Token]
		if total == nil {
			total = new(big.Int)
			debts[record.L1Token] = total
		}
		total.Add(total, record.Supply)
	}
	return m.verifyOpeningDebt(evm, debts)
}

// LegacySupply records an actual historical token's debt, including unapproved holdings.
type LegacySupply struct {
	L1Token, L2Asset common.Address
	Supply           *big.Int
}

// LegacyInventory binds the measured supplies to the initial approval domain.
// Later upgrades do not change the C under which a token was first admitted.
type LegacyInventory struct {
	ControllerCodeHash common.Hash `json:",omitzero"`
	ApprovedMappings   common.Hash `json:",omitzero"`
	Tokens             []LegacySupply
}

// LegacyInventory reads every inherited token at the caller's authenticated state.
func (i *Image) LegacyInventory(chain core.ChainContext, header *types.Header, db vm.StateDB) (LegacyInventory, error) {
	if i.manifest.Migration == nil {
		return LegacyInventory{}, nil
	}
	// Use the authenticated header, including the post-Merge fork context,
	// so getters execute under the same rules as the installed block.
	block := core.NewEVMBlockContext(header, chain, &header.Coinbase)
	evm := vm.NewEVM(block, db, chain.Config(), vm.Config{})
	tokens, err := i.manifest.legacyInventory(evm)
	if err != nil {
		return LegacyInventory{}, err
	}
	return LegacyInventory{
		ControllerCodeHash: crypto.Keccak256Hash(i.Execution.Alloc[legacyController].Code),
		ApprovedMappings:   i.manifest.Migration.ApprovedMappings,
		Tokens:             tokens,
	}, nil
}

func (m Manifest) legacyInventory(evm *vm.EVM) ([]LegacySupply, error) {
	ref := m.Migration
	if ref == nil {
		return nil, nil
	}
	approved := make(map[common.Address]historicalTokenIdentity)
	for _, a := range ref.AssetApprovals {
		if a.kind(m) != bridge.AssetLegacy {
			continue
		}
		d := a.Registration
		id := historicalTokenIdentity{d.L1Token, d.Decimals}
		if prev, ok := approved[d.L2Asset]; ok && prev != id {
			return nil, errors.New("conflicting approved historical token identity")
		}
		approved[d.L2Asset] = id
	}
	inventory := make([]LegacySupply, 0, len(ref.PreservedTokens))
	seen := make(map[common.Address]bool)
	for _, pair := range ref.PreservedTokens {
		token := pair.L2Asset
		if seen[token] {
			return nil, errors.New("duplicate historical ERC20 representation")
		}
		seen[token] = true
		if token == wrappedMetis || token == systemAddresses.L2ETH || token == systemAddresses.L2NativeReserve || token == (common.Address{}) {
			return nil, errors.New("reserved asset in historical ERC20 inventory")
		}
		entry, err := readLegacySupply(evm, token, approved)
		if err != nil {
			return nil, err
		}
		if entry.L1Token != pair.L1Token {
			return nil, fmt.Errorf("historical underlying differs at %s", token)
		}
		if m.GenericBridge != nil && entry.L1Token == m.GenericBridge.L1METISToken {
			return nil, errors.New("inherited ERC20 uses reserved METIS underlying")
		}
		inventory = append(inventory, entry)
	}
	return inventory, nil
}

func (a LegacyAssetApproval) verifyRepresentation(m Manifest, accounts map[common.Hash]migrationAccount) error {
	d := a.Registration
	fixed := systemAddresses
	switch a.kind(m) {
	case bridge.AssetETH:
		if d.L2Asset != fixed.L2ETH || d.L1CodeHash != (common.Hash{}) || d.Decimals != 18 {
			return errors.New("invalid legacy native ETH mapping")
		}
	case bridge.AssetMETIS:
		if d.L2Asset != fixed.L2NativeReserve || d.L1CodeHash == (common.Hash{}) || d.Decimals != 18 {
			return errors.New("invalid legacy native METIS mapping")
		}
	default:
		if d.L1CodeHash == (common.Hash{}) {
			return errors.New("missing legacy ERC20 underlying code hash")
		}
		if d.Directions != bridge.BothDirections {
			return errors.New("historical ERC20 requires both directions")
		}
		if !slices.Contains(m.Migration.PreservedTokens, LegacyPair{d.L1Token, d.L2Asset}) || d.L2Asset == wrappedMetis || d.L2Asset == (common.Address{}) ||
			d.L2Asset == fixed.L2ETH || d.L2Asset == fixed.L2NativeReserve {
			return errors.New("approved token outside preserved historical inventory")
		}
	}
	key := crypto.Keccak256Hash(d.L2Asset[:])
	if account, exists := accounts[key]; !exists || account.CodeHash == (common.Hash{}) || account.CodeHash == types.EmptyCodeHash || account.CodeHash != d.L2CodeHash {
		return errors.New("approved legacy representation code differs")
	}
	return nil
}

func approvalRoot(leaves []common.Hash) common.Hash {
	if len(leaves) == 0 {
		return common.Hash{}
	}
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

func (approval LegacyAssetApproval) verifyAcceptance() error {
	a := approval.Funding
	if approval.Registration.Directions == 0 || approval.Registration.Directions > bridge.BothDirections {
		return errors.New("invalid legacy mapping directions")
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
	if err != nil {
		return common.Hash{}, fmt.Errorf("historical token %s %s: %w", token, method.Signature, err)
	}
	if len(data) != common.HashLength {
		return common.Hash{}, fmt.Errorf("historical token %s %s returned an invalid word", token, method.Signature)
	}
	return common.BytesToHash(data), nil
}

type historicalTokenIdentity struct {
	underlying common.Address
	decimals   uint8
}

func readLegacySupply(evm *vm.EVM, token common.Address, approved map[common.Address]historicalTokenIdentity) (LegacySupply, error) {
	word, err := historicalWord(evm, token, l1TokenMethod)
	if err != nil {
		return LegacySupply{}, err
	}
	underlying := common.BytesToAddress(word[:])
	if common.BytesToHash(underlying[:]) != word || underlying == (common.Address{}) {
		return LegacySupply{}, fmt.Errorf("invalid historical underlying at %s", token)
	}
	if id, ok := approved[token]; ok {
		bridge, err := historicalWord(evm, token, l2BridgeMethod)
		if err != nil {
			return LegacySupply{}, err
		}
		decimals, err := historicalWord(evm, token, decimalsMethod)
		if err != nil {
			return LegacySupply{}, err
		}
		if underlying != id.underlying || bridge != common.BytesToHash(legacyController[:]) || decimals != common.BytesToHash([]byte{id.decimals}) {
			return LegacySupply{}, fmt.Errorf("approved historical identity or decimals differ at %s", token)
		}
	}
	supply, err := historicalWord(evm, token, totalSupplyMethod)
	if err != nil {
		return LegacySupply{}, err
	}
	return LegacySupply{L1Token: underlying, L2Asset: token, Supply: supply.Big()}, nil
}

func legacyApprovalInputs(artifacts string) (abi.Arguments, error) {
	raw, err := fs.ReadFile(os.DirFS(artifacts), "LegacyAssetMappingRegistry.sol/LegacyL2AssetMappingRegistry.json")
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
	if len(inputs) != 1 || inputs[0].Type.T != abi.SliceTy || inputs[0].Type.Elem.T != abi.TupleTy {
		return nil, errors.New("missing legacy registry acceptance ABI")
	}
	entry := inputs[0].Type.Elem
	if !slices.Equal(entry.TupleRawNames, []string{"registration", "funding", "proof"}) {
		return nil, errors.New("invalid registerLegacy entry")
	}
	return abi.Arguments{{Type: *entry.TupleElems[0]}, {Type: *entry.TupleElems[1]}}, nil
}

func (m Manifest) verifyOpeningDebt(evm *vm.EVM, debts map[common.Address]*big.Int) error {
	ref := m.Migration
	for _, a := range ref.AssetApprovals {
		var required *big.Int
		switch a.kind(m) {
		case bridge.AssetETH:
			required = ref.L2ETHSupplyWei.ToBig() // checked against the installed L2ETH totalSupply
		case bridge.AssetMETIS:
			required = new(big.Int).Sub(wei(m.SupplyGwei), evm.StateDB.GetBalance(systemAddresses.L2NativeReserve).ToBig())
		default:
			required = debts[a.Registration.L1Token]
		}
		if required == nil || a.Funding.TotalLiability.Cmp(required) < 0 {
			return fmt.Errorf("approved liability below Genesis supply for asset %s", a.Registration.L1Token)
		}
	}
	return nil
}
