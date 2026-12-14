package genesis

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/metisl2/metis/execution"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	evmstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

type deployment struct {
	name string
	addr common.Address
	args []any
}

func disabledPredeploys(m Manifest) []common.Address {
	a := systemAddresses
	if m.GenericBridge != nil {
		return nil
	}
	return []common.Address{a.L2BridgeDispatcher, a.L2Outbox, a.L2NativeReserve, a.L2AssetAdapterRegistry, a.L2CallerFactory}
}

func wei(gwei uint64) *big.Int {
	return new(big.Int).Mul(new(big.Int).SetUint64(gwei), big.NewInt(params.GWei))
}

func executionTemplate(m Manifest, o origin) *core.Genesis {
	return &core.Genesis{Number: m.ExecutionGenesisHeight, Config: development.ExecutionConfig.chainConfig(m.ChainID), Timestamp: o.Timestamp, GasLimit: development.ExecutionParameters.TargetGasLimit, Difficulty: new(big.Int)}
}

func executionGenesis(m Manifest, o origin, artifacts string) (*core.Genesis, error) {
	el := executionTemplate(m, o)
	chain := el.Config
	if err := chain.CheckConfigForkOrder(); err != nil {
		return nil, err
	}
	a := systemAddresses
	// These are the Ethereum system contracts used by the registered L2 profile.
	alloc := types.GenesisAlloc{
		params.BeaconRootsAddress:          {Nonce: 1, Code: params.BeaconRootsCode, Balance: common.Big0},
		params.HistoryStorageAddress:       {Nonce: 1, Code: params.HistoryStorageCode, Balance: common.Big0},
		params.DeterministicFactoryAddress: {Nonce: 1, Code: params.DeterministicFactoryCode, Balance: common.Big0},
	}
	precompiles := vm.ActivePrecompiles(chain.Rules(new(big.Int), true, o.Timestamp))
	hub := releaseNames[2]
	if m.HubUpgrades != [2]uint64{} {
		hub = releaseNames[0]
	}
	specs := []deployment{
		{"L1Origin", a.L1Origin, []any{o}},
		{hub, a.L2RequestHub, []any{m.HubOwner, m.Instance, m.KeyRevealDAFeeWei.ToInt()}},
		{"L2DepositEscrow", a.L2DepositEscrow, nil},
		{"L2Treasury", a.L2Treasury, []any{m.TreasuryOwner}},
		{"L2OperationsVault", a.L2OperationsVault, []any{m.OperationsVaultOwner}},
		{"L2FeeLedger", a.L2FeeLedger, []any{m.FeeLedgerOwner}},
	}
	db, err := evmstate.New(types.EmptyRootHash, evmstate.NewDatabaseForTesting())
	if err != nil {
		return nil, err
	}
	// Fresh constructors execute at block zero with the authenticated
	// timestamp. The bridge receives the actual E=G through its ABI.
	env := runtime.Config{ChainConfig: chain, State: db}
	if m.Migration == nil {
		env.Time = o.Timestamp
		for addr, account := range alloc {
			db.SetCode(addr, account.Code, tracing.CodeChangeUnspecified)
			db.SetNonce(addr, account.Nonce, tracing.NonceChangeGenesis)
		}
	}
	if m.GenericBridge != nil {
		if err := deployNativeTransfer(env, artifacts, alloc); err != nil {
			return nil, err
		}
		specs = append(specs, m.GenericBridge.deployments(m, o)...)
	} else {
		specs = append(specs, deployment{"L2ETH", a.L2ETH, nil})
	}
	if m.Migration != nil {
		specs = append(specs, deployment{"LegacyTokenController", legacyController, nil})
	}
	for _, s := range disabledPredeploys(m) {
		specs = append(specs, deployment{"DisabledPredeploy", s, nil})
	}
	if m.Migration == nil {
		if _, occupied := alloc[m.LiquidRecipient]; occupied || slices.ContainsFunc(specs, func(spec deployment) bool {
			return spec.addr == m.LiquidRecipient
		}) {
			return nil, errors.New("liquid account collides with system deployment")
		}
		alloc[m.LiquidRecipient] = types.Account{Balance: wei(m.LiquidGwei)}
	}
	if err := constructAlloc(env, artifacts, alloc, specs, precompiles); err != nil {
		return nil, err
	}
	if crypto.Keccak256Hash(alloc[a.L2OperationsVault].Code) != development.OperationsVaultCodeHash {
		return nil, errors.New("unapproved operations vault runtime")
	}
	escrow := alloc[a.L2DepositEscrow]
	if crypto.Keccak256Hash(escrow.Code) != development.DepositEscrowCodeHash {
		return nil, errors.New("unapproved deposit escrow runtime")
	}
	_, _, _, byMember, err := m.principalQueues(o.Timestamp)
	if err != nil {
		return nil, err
	}
	for j := range m.Sequencers {
		i := uint64(j)
		maps.Copy(alloc[a.L2RequestHub].Storage, execution.HubIdentitySlots(m.initialMember(i, byMember[i]).HubIdentity(i)))
	}
	if m.Migration != nil && len(m.Migration.Principals) > 0 {
		// The approved Hub layout packs exported and allocated uint64 counters at slot 3.
		// This allocation describes the expected offline state. Only finalize writes it.
		count := uint64(len(m.Migration.Principals))
		var counters common.Hash
		binary.BigEndian.PutUint64(counters[24:], count)
		binary.BigEndian.PutUint64(counters[16:24], count)
		alloc[a.L2RequestHub].Storage[common.BigToHash(big.NewInt(3))] = counters
	}
	reserve := alloc[a.L2NativeReserve]
	reserve.Balance = wei(m.ReserveGwei)
	alloc[a.L2NativeReserve] = reserve
	el.Alloc = alloc
	return el, nil
}

// Execute the canonical EIP-7997 factory before constructing the reserve that pins its forwarder.
const nativeTransferSalt = "Metis.NativeTransfer.v1"

func deployNativeTransfer(env runtime.Config, artifacts string, alloc types.GenesisAlloc) error {
	db := env.State
	env.GasLimit = development.ExecutionParameters.TargetGasLimit
	var artifact struct {
		Bytecode, DeployedBytecode struct{ Object hexutil.Bytes }
	}
	raw, err := os.ReadFile(filepath.Join(artifacts, "NativeTransfer.sol", "NativeTransfer.json")) // #nosec G304 -- fixed artifact in the selected build.
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &artifact); err != nil {
		return err
	}
	factory := params.DeterministicFactoryAddress
	f := alloc[factory]
	db.SetCode(factory, f.Code, tracing.CodeChangeUnspecified)
	db.SetNonce(factory, f.Nonce, tracing.NonceChangeGenesis)
	salt := crypto.Keccak256Hash([]byte(nativeTransferSalt))
	addr := crypto.CreateAddress2(factory, salt, crypto.Keccak256(artifact.Bytecode.Object))
	if _, exists := alloc[addr]; exists {
		return errors.New("NativeTransfer collides with Genesis allocation")
	}
	out, _, err := runtime.Call(factory, append(salt[:], artifact.Bytecode.Object...), &env)
	code := db.GetCode(addr)
	if err != nil || !bytes.Equal(out, addr[:]) || len(code) == 0 || !bytes.Equal(code, artifact.DeployedBytecode.Object) {
		return errors.New("NativeTransfer CREATE2 deployment failed")
	}
	f.Nonce = db.GetNonce(factory)
	alloc[factory] = f
	alloc[addr] = types.Account{Nonce: db.GetNonce(addr), Code: code, Balance: new(big.Int)}
	return nil
}

// Execute each real constructor at its predeploy address, collecting its actual storage writes.
func construct(env runtime.Config, dir string, s deployment) (types.Account, error) {
	db := env.State
	var a types.Account
	source := s.name
	if source == "LegacyL2Outbox" || source == "LegacyL2BridgeDispatcher" {
		source = strings.TrimPrefix(source, "Legacy")
	}
	data, err := os.ReadFile(filepath.Join(dir, source+".sol", s.name+".json")) // #nosec G304 -- artifact names are fixed by the predeploy table.
	if err != nil {
		return a, err
	}
	artifact, err := readArtifact(data, s.name)
	if err != nil {
		return a, err
	}
	methods, err := abi.JSON(strings.NewReader(string(artifact.ABI)))
	if err != nil {
		return a, err
	}
	args, err := methods.Constructor.Inputs.Pack(s.args...)
	if err != nil {
		return a, err
	}
	target := s.addr
	db.SetCode(target, append(artifact.Bytecode.Object, args...), tracing.CodeChangeUnspecified)
	slots := map[common.Hash]common.Hash{}
	env.GasLimit = 30_000_000
	env.EVMConfig.Tracer = &tracing.Hooks{OnOpcode: func(_ uint64, op byte, _, _ uint64, scope tracing.OpContext, _ []byte, _ int, err error) {
		if err == nil && vm.OpCode(op) == vm.SSTORE && scope.Address() == target {
			stack := scope.StackData()
			slots[stack[len(stack)-1].Bytes32()] = common.Hash{}
		}
	}}
	code, _, err := runtime.Call(target, nil, &env)
	if err != nil {
		return a, err
	}
	if err := verifyRuntime(code, artifact.DeployedBytecode.Object, artifact.DeployedBytecode.ImmutableReferences); err != nil {
		return a, err
	}
	for k := range slots {
		slots[k] = db.GetState(target, k)
	}
	db.SetCode(target, code, tracing.CodeChangeUnspecified)
	return types.Account{Nonce: 1, Code: code, Storage: slots, Balance: new(big.Int)}, nil
}

type compiledContract struct {
	Metadata struct {
		Sources map[string]struct{ Keccak256 common.Hash }
	}
	ABI                        json.RawMessage
	Bytecode, DeployedBytecode struct {
		Object              hexutil.Bytes
		ImmutableReferences map[string][]immutableReference
	}
}

// The solc source-unit identity binds artifacts to the fixed Solidity addresses.
const addressSourcePath = "contracts/l2/system/SystemAddresses.sol"

var addressSourceHash = common.HexToHash("0x110ba526d0ebb93badca94a0612da0ae523a82e476a37314342da1191876fad1")

func readArtifact(data []byte, name string) (compiledContract, error) {
	var artifact compiledContract
	if err := json.Unmarshal(data, &artifact); err != nil {
		return artifact, err
	}
	binding, imported := artifact.Metadata.Sources[addressSourcePath]
	// These runtimes enforce or call a fixed system address. Older artifacts
	// may have inlined that literal before the shared source existed.
	switch name {
	case "L1Origin", "L2RequestHub", "L2DepositEscrow", "L2Treasury":
		if !imported {
			return artifact, errors.New("missing address bindings in compiler metadata; rebuild contracts")
		}
	}
	if imported && binding.Keccak256 != addressSourceHash {
		return artifact, errors.New("compiled address bindings differ from the fixed system addresses; rebuild contracts")
	}
	return artifact, nil
}

type immutableReference struct{ Start, Length uint64 }

func verifyRuntime(code, expected []byte, references map[string][]immutableReference) error {
	if len(code) == 0 || len(code) != len(expected) {
		return errors.New("invalid constructor runtime size")
	}
	// solc leaves word-sized holes in the template at each immutable reference.
	// Every occurrence of one immutable must carry the same constructor value.
	for _, refs := range references {
		var value []byte
		for _, ref := range refs {
			if ref.Length != common.HashLength || ref.Start > uint64(len(code)) || ref.Length > uint64(len(code))-ref.Start {
				return errors.New("invalid solc immutable reference")
			}
			end := ref.Start + ref.Length
			actual := code[ref.Start:end]
			if value != nil && !bytes.Equal(actual, value) {
				return errors.New("inconsistent immutable runtime value")
			}
			value = actual
			copy(expected[ref.Start:end], actual)
		}
	}
	if !bytes.Equal(code, expected) {
		return errors.New("constructor runtime differs from compiled runtime")
	}
	return nil
}

func constructAlloc(env runtime.Config, artifacts string, alloc types.GenesisAlloc, specs []deployment, precompiles []common.Address) error {
	for _, spec := range specs {
		if _, occupied := alloc[spec.addr]; occupied || spec.addr == (common.Address{}) || spec.addr == systemAddresses.SystemCaller || slices.Contains(precompiles, spec.addr) {
			return fmt.Errorf("%s cannot occupy reserved or previously assigned address %s", spec.name, spec.addr)
		}
		alloc[spec.addr] = types.Account{}
	}
	for _, spec := range specs {
		acc, err := construct(env, artifacts, spec)
		if err != nil {
			return fmt.Errorf("%s: %w", spec.name, err)
		}
		alloc[spec.addr] = acc
	}
	return nil
}
