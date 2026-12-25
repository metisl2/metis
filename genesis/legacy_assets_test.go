package genesis

import (
	"bytes"
	"errors"
	"math/big"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	evmstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/storage"
)

type approvalVector struct {
	Approval                                                              LegacyAssetApproval
	L1Network, L2Network, Root, ControllerCodeHash, Domain, ThreeLeafRoot common.Hash
	ThreeLeaves                                                           []common.Hash
	L1Registry, L1Hub, L1Dispatcher, L1Escrow, METIS                      common.Address
}

func readApprovalVector(t *testing.T) approvalVector {
	t.Helper()
	v, err := jsonfile.Read[approvalVector]("../spec/testvectors/migration/asset-approval.json")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (v approvalVector) manifest() Manifest {
	b := &GenericBridge{L1METISToken: v.METIS}
	b.Registry.Account, b.Hub.Account, b.Receiver.Account, b.Escrow.Account = v.L1Registry, v.L1Hub, v.L1Dispatcher, v.L1Escrow
	return Manifest{Instance: v.L2Network, GenericBridge: b, Migration: &FinalMigrationManifest{
		PreservedTokens: []LegacyPair{{v.Approval.Registration.L1Token, v.Approval.Registration.L2Asset}}, ApprovedMappings: v.Root, AssetApprovals: []LegacyAssetApproval{v.Approval},
	}}
}

func (v approvalVector) inventory() map[common.Hash]migrationAccount {
	d := v.Approval.Registration
	return map[common.Hash]migrationAccount{crypto.Keccak256Hash(d.L2Asset[:]): {CodeHash: d.L2CodeHash}}
}

func TestFrozenMappingApprovalDescriptor(t *testing.T) {
	vector := readApprovalVector(t)
	if vector.manifest().GenericBridge.assetDomain(vector.L1Network, vector.L2Network).hash() != vector.Domain {
		t.Fatal("asset domain differs")
	}
	if approvalRoot(nil) != (common.Hash{}) || approvalRoot([]common.Hash{vector.Root}) != vector.Root || approvalRoot(vector.ThreeLeaves) != vector.ThreeLeafRoot {
		t.Fatal("empty, single or complete approval tree differs")
	}
	for _, tc := range []struct {
		name   string
		change func(*approvalVector)
		want   string
	}{
		{"other L1 network", func(v *approvalVector) { v.L1Network[0] ^= 1 }, "mapping root"},
		{"other Registry", func(v *approvalVector) { v.L1Registry[0] ^= 1 }, "mapping root"},
		{"other custody", func(v *approvalVector) { v.L1Escrow[0] ^= 1 }, "mapping root"},
		{"other controller", func(v *approvalVector) { v.ControllerCodeHash[0] ^= 1 }, "mapping root"},
		{"zero generation", func(v *approvalVector) { v.Approval.Registration.Generation = 0 }, "generation"},
		{"deposit only", func(v *approvalVector) { v.Approval.Registration.Directions = 1 }, "both directions"},
		{"withdrawal only", func(v *approvalVector) { v.Approval.Registration.Directions = 2 }, "both directions"},
		{"invalid mask", func(v *approvalVector) { v.Approval.Registration.Directions = 4 }, "directions"},
		{"missing underlying code", func(v *approvalVector) { v.Approval.Registration.L1CodeHash = common.Hash{} }, "ERC20 underlying"},
		{"ERC20 against native ETH", func(v *approvalVector) { v.Approval.Registration.L1Token = common.Address{} }, "native ETH mapping"},
		{"ERC20 against native METIS", func(v *approvalVector) { v.Approval.Registration.L1Token = v.METIS }, "native METIS mapping"},
		{"wrapped METIS", func(v *approvalVector) { v.Approval.Registration.L2Asset = wrappedMetis }, "historical inventory"},
		{"empty representation code", func(v *approvalVector) { v.Approval.Registration.L2CodeHash = types.EmptyCodeHash }, "representation code"},
		{"unfunded", func(v *approvalVector) { v.Approval.Funding.AttributableBacking = big.NewInt(99) }, "funding acceptance"},
		{"rehashed leaf", func(v *approvalVector) { v.Root = crypto.Keccak256Hash(v.Root[:]) }, "mapping root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := vector
			tc.change(&v)
			err := v.manifest().verifyMappingApprovals("../contracts/out", v.L1Network, v.ControllerCodeHash, v.inventory())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
	m := vector.manifest()
	m.Migration.AssetApprovals = append(m.Migration.AssetApprovals, vector.Approval)
	if err := m.verifyMappingApprovals("../contracts/out", vector.L1Network, vector.ControllerCodeHash, vector.inventory()); err == nil || !strings.Contains(err.Error(), "repeated") {
		t.Fatal("accepted duplicate", err)
	}
}

func historicalTokens(t *testing.T, holder common.Address) (*runtime.Config, func(common.Address) common.Address) {
	t.Helper()
	artifact, err := jsonfile.Read[struct {
		Bytecode struct{ Object hexutil.Bytes }
	}]("../contracts/out/LegacyAsset.t.sol/HistoricalRepresentation.json")
	if err != nil {
		t.Fatal(err)
	}
	db, err := evmstate.New(types.EmptyRootHash, evmstate.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &runtime.Config{State: db, Origin: holder}
	create := func(l1Token common.Address) common.Address {
		t.Helper()
		_, addr, _, err := runtime.Create(append(artifact.Bytecode.Object, common.LeftPadBytes(l1Token[:], 32)...), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return addr
	}
	return cfg, create
}

// Freeze two deployed tokens, each with 100 units held by the same account.
// Only the first token has an approved bidirectional route, backed for the full 200.
func inheritedRepresentations(t *testing.T, m Manifest, network common.Hash, holder common.Address, controller []byte) types.GenesisAlloc {
	t.Helper()
	cfg, create := historicalTokens(t, holder)
	ref := m.Migration
	underlying := common.HexToAddress("0xabcd")
	ref.PreservedTokens = []LegacyPair{{underlying, create(underlying)}, {underlying, create(underlying)}}
	alloc := types.GenesisAlloc{}
	word := func(v byte) common.Hash { return common.Hash{31: v} }
	addr := func(a common.Address) common.Hash { return common.BytesToHash(a[:]) }
	h := addr(holder)
	balance := crypto.Keccak256Hash(h[:], make([]byte, 32))
	approval := crypto.Keccak256Hash(h[:], common.LeftPadBytes([]byte{1}, 32))
	spender := addr(systemAddresses.L2Outbox)
	allowance := crypto.Keccak256Hash(spender[:], approval[:])
	for _, pair := range ref.PreservedTokens {
		token := pair.L2Asset
		data := crypto.Keccak256([]byte("approve(address,uint256)"))[:4]
		data = append(data, spender[:]...)
		data = append(data, common.LeftPadBytes([]byte{37}, 32)...)
		if _, _, err := runtime.Call(token, data, cfg); err != nil {
			t.Fatal(err)
		}
		slots := map[common.Hash]common.Hash{}
		for _, key := range []common.Hash{balance, allowance, word(2), word(3), word(4), word(5)} {
			slots[key] = cfg.State.GetState(token, key)
		}
		if slots[balance] != word(100) || slots[allowance] != word(37) || slots[word(2)] != word(100) {
			t.Fatal("underlying test layout differs")
		}
		alloc[token] = types.Account{Nonce: cfg.State.GetNonce(token), Code: cfg.State.GetCode(token), Storage: slots, Balance: big.NewInt(0)}
	}
	a := readApprovalVector(t).Approval
	a.Registration.L1Token = underlying
	a.Registration.L2Asset = ref.PreservedTokens[0].L2Asset
	a.Registration.L2CodeHash = cfg.State.GetCodeHash(a.Registration.L2Asset)
	a.Registration.Directions = 3
	a.Funding.TotalLiability, a.Funding.AttributableBacking = big.NewInt(200), big.NewInt(200)
	ref.AssetApprovals = []LegacyAssetApproval{a}
	// Independent static ABI words for this single-leaf tree.
	var preimage []byte
	for _, w := range []common.Hash{
		crypto.Keccak256Hash([]byte("METIS_LEGACY_MAPPING_APPROVAL_V1")), m.GenericBridge.assetDomain(network, m.Instance).hash(),
		word(4), addr(underlying), addr(a.Registration.L2Asset), word(1), word(3), word(6),
		a.Registration.L1CodeHash, a.Registration.L2CodeHash, addr(legacyController), crypto.Keccak256Hash(controller),
		a.Funding.LiabilityRoot, a.Funding.BackingBlockHash, a.Funding.SettlementEvidence, word(200), word(200),
	} {
		preimage = append(preimage, w[:]...)
	}
	ref.ApprovedMappings = crypto.Keccak256Hash(preimage)
	return alloc
}

func TestFrozenMappingApprovalOpeningLiabilities(t *testing.T) {
	cfg, create := historicalTokens(t, common.HexToAddress("0xfeed"))
	underlying := common.HexToAddress("0xabcd")
	enabled, pending := create(underlying), create(underlying)
	other := common.HexToAddress("0xbdef")
	otherAsset := create(other)
	// The installed native supply is 3 Gwei. The reserve holds 1 Gwei minus 9 Wei.
	cfg.State.SetBalance(systemAddresses.L2NativeReserve, uint256.NewInt(999_999_991), tracing.BalanceChangeUnspecified)
	m := Manifest{GenericBridge: &GenericBridge{L1METISToken: common.HexToAddress("0xcafe")}, SupplyGwei: 3, Migration: &FinalMigrationManifest{
		PreservedTokens: []LegacyPair{{underlying, enabled}, {underlying, pending}, {other, otherAsset}}, L2ETHSupplyWei: uint256.NewInt(25),
	}}
	var first LegacyAssetApproval

	inventory, err := m.legacyInventory(runtime.NewEnv(cfg))
	if err != nil || len(inventory) != 3 || inventory[1].L2Asset != pending || inventory[1].L1Token != underlying || inventory[1].Supply.Cmp(big.NewInt(100)) != 0 {
		t.Fatal("unapproved debt not measured", inventory, err)
	}
	if err := m.checkOpeningLiabilities(runtime.NewEnv(cfg)); err != nil {
		t.Fatal(err)
	}
	preserved := m.Migration.PreservedTokens
	m.Migration.PreservedTokens = append(preserved, LegacyPair{other, common.HexToAddress("0xfefe")})
	if err := m.checkOpeningLiabilities(runtime.NewEnv(cfg)); err == nil {
		t.Fatal("unreadable unapproved token accepted with empty approval root")
	}
	m.Migration.PreservedTokens = append(preserved, preserved[1])
	if err := m.checkOpeningLiabilities(runtime.NewEnv(cfg)); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatal("duplicate historical contract accepted", err)
	}
	m.Migration.PreservedTokens = preserved
	preserved[1].L1Token = other
	if err := m.checkOpeningLiabilities(runtime.NewEnv(cfg)); err == nil || !strings.Contains(err.Error(), "underlying differs") {
		t.Fatal("pending token assigned to another underlying", err)
	}
	preserved[1].L1Token = underlying
	first.Registration.Directions = 3
	first.Registration.Generation = 1
	first.Registration.L2Asset, first.Registration.L1Token, first.Registration.Decimals = enabled, underlying, 6
	first.Funding.TotalLiability = big.NewInt(200)
	first.Funding.AttributableBacking = big.NewInt(200)
	second := first
	second.Registration.Generation = 2

	for _, tc := range []struct {
		name      string
		assetType uint8
		liability int64
		decimals  uint8
		want      string
	}{
		{"shared backing covers both tokens once", bridge.AssetLegacy, 200, 6, ""},
		{"both versions omit pending token", bridge.AssetLegacy, 100, 6, "below Genesis supply"},
		{"reject incorrect precision", bridge.AssetLegacy, 200, 18, "decimals differ"},
		{"exact ETH opening", bridge.AssetETH, 25, 18, ""},
		{"incomplete ETH supply", bridge.AssetETH, 24, 18, "below Genesis supply"},
		{"exact native METIS opening", bridge.AssetMETIS, 2_000_000_009, 18, ""},
		{"one native Wei missing", bridge.AssetMETIS, 2_000_000_008, 18, "below Genesis supply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			approvals := []LegacyAssetApproval{first, second}
			for n := range approvals {
				a := &approvals[n]
				a.Registration.Decimals = tc.decimals
				switch tc.assetType {
				case bridge.AssetETH:
					a.Registration.L1Token = common.Address{}
				case bridge.AssetMETIS:
					a.Registration.L1Token = m.GenericBridge.L1METISToken
				}
				a.Funding.TotalLiability = big.NewInt(tc.liability)
				a.Funding.AttributableBacking = big.NewInt(tc.liability)
			}
			m.Migration.AssetApprovals = approvals
			err := m.checkOpeningLiabilities(runtime.NewEnv(cfg))
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

var (
	oldMessenger   = common.HexToAddress("0x4200000000000000000000000000000000000007")
	oldTokenBridge = common.HexToAddress("0x9988")
)

type installedLegacyChain struct {
	core.ChainContext
	config *params.ChainConfig
}

func (c installedLegacyChain) Config() *params.ChainConfig { return c.config }

func checkInstalledAssetRights(t *testing.T, img *Image, installed string, holder common.Address) {
	t.Helper()
	path := filepath.Join(installed, "genesis")
	kv, err := pebble.New(filepath.Join(path, "el"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	disk := rawdb.NewDatabase(kv)
	defer func() { _ = disk.Close() }()
	stateDB, td, err := storage.OpenPathState(filepath.Join(path, storage.InitialStateDirectory), true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = storage.ClosePathState(stateDB, td) }()
	db, err := evmstate.New(img.Commitments.ExecutionStateRoot, evmstate.NewDatabase(td, evmstate.NewCodeDB(disk)))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &runtime.Config{ChainConfig: img.Execution.Config, State: db, Time: img.Execution.Timestamp, BlockNumber: new(big.Int).SetUint64(img.Execution.Number)}
	inventory, err := img.LegacyInventory(installedLegacyChain{config: cfg.ChainConfig}, img.migration.block.Header(), db)
	if err != nil || len(inventory.Tokens) != 2 || inventory.ControllerCodeHash != db.GetCodeHash(legacyController) || inventory.ApprovedMappings != img.manifest.Migration.ApprovedMappings {
		t.Fatalf("installed inventory differs: %+v, %v", inventory, err)
	}
	for _, token := range inventory.Tokens {
		if token.Supply.Cmp(big.NewInt(100)) != 0 {
			t.Fatalf("installed token supply differs: %+v", token)
		}
	}
	word := func(a common.Address) common.Hash { return common.BytesToHash(a[:]) }
	num := func(n byte) common.Hash { return common.Hash{31: n} }
	call := func(target common.Address, method string, want []byte, args ...common.Hash) {
		t.Helper()
		data := crypto.Keccak256([]byte(method))[:4]
		for _, w := range args {
			data = append(data, w[:]...)
		}
		output, _, err := runtime.Call(target, data, cfg)
		if want == nil {
			if !errors.Is(err, vm.ErrExecutionReverted) {
				t.Fatalf("%s %s from %s should revert: %v", target, method, cfg.Origin, err)
			}
			return
		}
		if err != nil || !bytes.Equal(output, want) {
			t.Fatalf("%s %s: %x, want %x: %v", target, method, output, want, err)
		}
	}
	text := func(s string) []byte {
		return bytes.Join([][]byte{num(32).Bytes(), num(byte(len(s))).Bytes(), common.RightPadBytes([]byte(s), 32)}, nil)
	}
	eth := systemAddresses.L2ETH
	account, outbox := word(holder), word(systemAddresses.L2Outbox)
	call(eth, "name()", text("Ether"))
	call(eth, "symbol()", text("WETH"))
	call(eth, "l1Token()", num(0).Bytes())
	call(eth, "l2Bridge()", word(legacyController).Bytes())
	call(legacyController, "messenger()", word(oldMessenger).Bytes())
	call(legacyController, "l1TokenBridge()", word(oldTokenBridge).Bytes())

	// The old bridge field remains readable, but cannot authorize minting
	// or burning L2ETH. A legacy messenger cannot call the removed deposit path.
	cfg.Origin = legacyController
	call(eth, "mint(address,uint256)", nil, account, num(1))
	call(eth, "burn(address,uint256)", nil, account, num(1))
	call(eth, "balanceOf(address)", num(25).Bytes(), account)
	call(eth, "allowance(address,address)", num(9).Bytes(), account, word(img.manifest.TreasuryOwner))
	for _, pair := range img.manifest.Migration.PreservedTokens {
		asset := pair.L2Asset
		registry := systemAddresses.L2AssetMappingRegistry
		call(registry, "legacyUnderlying(address)", word(pair.L1Token).Bytes(), word(asset))
		call(registry, "hasLegacyToken(address)", num(1).Bytes(), word(pair.L1Token))
		cfg.Origin = oldMessenger
		call(legacyController, "finalizeDeposit(address,address,address,address,uint256,bytes)", nil, word(common.HexToAddress("0xabcd")), word(asset), account, account, num(1), num(192), num(0))
		call(asset, "mint(address,uint256)", nil, account, num(1))
		call(asset, "burn(address,uint256)", nil, account, num(1))
		call(asset, "l1Token()", word(common.HexToAddress("0xabcd")).Bytes())
		call(asset, "l2Bridge()", word(legacyController).Bytes())
		call(asset, "balanceOf(address)", num(100).Bytes(), account)
		call(asset, "allowance(address,address)", num(37).Bytes(), account, outbox)
		call(asset, "totalSupply()", num(100).Bytes())
	}
}
