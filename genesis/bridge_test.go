package genesis

import (
	"bytes"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestBridgeDispatcherLayout(t *testing.T) {
	for _, name := range []string{"L1BridgeDispatcher", "L2BridgeDispatcher"} {
		file := name + ".sol"
		artifact, err := jsonfile.Read[struct {
			StorageLayout struct {
				Storage []struct{ Label, Slot string }
			}
		}](filepath.Join("../contracts/out", file, name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		slots := make(map[string]string)
		for _, field := range artifact.StorageLayout.Storage {
			slots[field.Label] = field.Slot
		}
		if slots["result"] != "0" || slots["receiveRoute"] != "1" || slots["genericPrepared"] != "2" || slots["authenticatedRoots"] != "3" || slots["paused"] != "4" {
			t.Fatalf("%s status layout %v", name, slots)
		}
		if name == "L1BridgeDispatcher" {
			if slots["outboxCodeHash"] != "5" {
				t.Fatal(name, slots)
			}
		} else if slots["sourceHub"] != "5" {
			t.Fatal(name, slots)
		}
	}
}

func TestBridgeOutboxLayout(t *testing.T) {
	type location struct {
		Slot   string
		Offset int
	}
	for _, name := range []string{"L1BridgeHub", "L2Outbox"} {
		artifact, err := jsonfile.Read[struct {
			StorageLayout struct {
				Storage []struct {
					Label string
					location
				}
			}
		}](filepath.Join("../contracts/out", name+".sol", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]location{
			"trees": {"0", 0}, "sendRoute": {"1", 0}, "genericEnabled": {"2", 0}, "debit": {"3", 0},
			"paused": {"4", 0}, "feeVersion": {"4", 1}, "maxTargetGas": {"4", 9}, "maxDataBytes": {"4", 17},
		}
		if name == "L1BridgeHub" {
			want["baseFee"] = location{"6", 0}
			want["assetFee"] = location{"9", 0}
			want["receiverCodeHash"] = location{"5", 0}
		} else {
			want["settlement"] = location{"5", 0}
			want["receiver"] = location{"9", 0}
			want["bootstrap"] = location{"11", 0}
			want["fixedFee"] = location{"12", 0}
		}
		for _, field := range artifact.StorageLayout.Storage {
			if expected, ok := want[field.Label]; ok && field.location == expected {
				delete(want, field.Label)
			}
		}
		if len(want) != 0 {
			t.Fatalf("%s missing expected storage locations %v", name, want)
		}
	}
}

func TestGenericBridgeGenesis(t *testing.T) {
	authority, err := jsonfile.Read[l1source.Authority](authorityPath)
	if err != nil {
		t.Fatal(err)
	}
	// The routes are deployment identities supplied by the genesis ceremony.
	// Initial installation does not require either remote business to be enabled.
	route := BridgeDeployment{common.HexToAddress("0x1234"), common.HexToHash("0x1111")}
	bridge := &GenericBridge{
		L1METISToken: common.HexToAddress("0x7890"), L1ChainID: authority.Chain.ChainID.Uint64(),
		Settlement: route, Hub: route, Receiver: route, Escrow: route, Registry: route, HistoryRegistry: route, HistoryInstance: common.Hash{7}, HistoryVersion: 1, SettlementInstance: common.HexToHash("0x44"),
		L1BridgeVersion: 1, L2BridgeVersion: 1, L1OutboxInstanceID: common.HexToHash("0x66"), L2OutboxInstanceID: common.HexToHash("0x77"),
		EpochCapacity: 300, MaxTargetGas: 100000, MaxDataBytes: 4096, FixedFeeWei: new(big.Int).Lsh(big.NewInt(1), 200),
	}
	path := writeManifest(t, func(m *Manifest) {
		bridge.RegistryOwner, bridge.DispatcherOwner, bridge.OutboxOwner = m.HubOwner, m.TreasuryOwner, m.OperationsVaultOwner
		m.GenericBridge = bridge
	})
	network := freshNetwork(t, path)
	i, err := Generate(network, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	helper, err := jsonfile.Read[struct {
		Bytecode, DeployedBytecode struct{ Object hexutil.Bytes }
	}]("../contracts/out/NativeTransfer.sol/NativeTransfer.json")
	if err != nil {
		t.Fatal(err)
	}
	factory := params.DeterministicFactoryAddress
	addr := crypto.CreateAddress2(factory, crypto.Keccak256Hash([]byte("Metis.NativeTransfer.v1")), crypto.Keccak256(helper.Bytecode.Object))
	acc := i.FreshExecutionAccount(addr)
	if acc.Nonce != 1 || !bytes.Equal(acc.Code, helper.DeployedBytecode.Object) || i.FreshExecutionAccount(factory).Nonce != 2 {
		t.Fatal("factory and immutable forwarder do not reflect the Genesis CREATE2")
	}
	dir := t.TempDir()
	if err = i.Install(dir); err != nil {
		t.Fatal(err)
	}
	if err = i.Verify(dir); err != nil {
		t.Fatal(err)
	}
	if i.FrozenExecution().OutboxDomain == (common.Hash{}) {
		t.Fatal("missing EndBlock domain")
	}

	profile, ok := i.BridgeProfile()
	if !ok || profile.Registry != bridge.Registry || profile.Escrow != bridge.Escrow {
		t.Fatal("approved bridge profile differs")
	}
	profile.FixedFeeWei.SetUint64(0)
	if i.manifest.GenericBridge.FixedFeeWei.Cmp(bridge.FixedFeeWei) != 0 {
		t.Fatal("exposed mutable fee configuration")
	}

	t.Run("fixed Accepted Outbox", func(t *testing.T) { checkAcceptedOutbox(t, i) })

	t.Run("custom limits", func(t *testing.T) {
		custom := *bridge
		custom.MaxTargetGas++
		custom.MaxDataBytes = 0
		path := writeManifest(t, func(m *Manifest) { m.GenericBridge = &custom })
		dir := freshNetwork(t, path)
		image, err := Generate(dir, "../contracts/out")
		if err != nil {
			t.Fatal(err)
		}
		approved, err := json.Marshal(image.Commitments)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, "commitments.json"), approved, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := BuildApproved(dir, ""); err != nil {
			t.Fatal(err)
		}
	})

	// Approval and the installed EL dump must describe the same bridge.
	for _, test := range []struct {
		name, message string
		mutate        func(*GenericBridge)
	}{
		{"missing Registry owner", "invalid Generic bridge manifest", func(b *GenericBridge) { b.RegistryOwner = common.Address{} }},
		{"missing Dispatcher owner", "invalid Generic bridge manifest", func(b *GenericBridge) { b.DispatcherOwner = common.Address{} }},
		{"missing Outbox owner", "invalid Generic bridge manifest", func(b *GenericBridge) { b.OutboxOwner = common.Address{} }},
		{"missing Registry proxy", "missing historical bridge deployment", func(b *GenericBridge) { b.Registry = BridgeDeployment{} }},
		{"wrong Registry proxy", "assetDomain() differs", func(b *GenericBridge) { b.Registry.Account[0] ^= 1 }},
		{"wrong Registry owner", "owner() differs", func(b *GenericBridge) { b.RegistryOwner = b.OutboxOwner }},
		{"target gas", "Generic limits differ", func(b *GenericBridge) { b.MaxTargetGas++ }},
		{"data bytes", "Generic limits differ", func(b *GenericBridge) { b.MaxDataBytes = 0 }},
		{"fee", "fixedFee() differs", func(b *GenericBridge) { b.FixedFeeWei = big.NewInt(14) }},
		{"proxy address", "receiver differs", func(b *GenericBridge) { b.Receiver.Account[0] ^= 1 }},
		{"proxy code", "receiver differs", func(b *GenericBridge) { b.Receiver.CodeHash[0] ^= 1 }},
		{"source Hub", "source Hub differs", func(b *GenericBridge) { b.Hub.CodeHash[0] ^= 1 }},
		{"settlement", "settlement differs", func(b *GenericBridge) { b.Settlement.Account[0] ^= 1 }},
		{"settlement instance", "settlement differs", func(b *GenericBridge) { b.SettlementInstance[0] ^= 1 }},
		{"missing inbound version", "unsupported bridge version", func(b *GenericBridge) { b.L1BridgeVersion = 0 }},
		{"unknown outbound version", "unsupported bridge version", func(b *GenericBridge) { b.L2BridgeVersion = 2 }},
		{"unknown history version", "invalid history registry identity", func(b *GenericBridge) { b.HistoryVersion = 2 }},
		{"inbound domain", "sourceDomain() differs", func(b *GenericBridge) { b.L1OutboxInstanceID[0] ^= 1 }},
		{"outbound domain", "Outbox tree differs", func(b *GenericBridge) { b.L2OutboxInstanceID[0] ^= 1 }},
		{"missing capacity and unknown tree", "invalid bridge epoch capacity", func(b *GenericBridge) { b.EpochCapacity = 0; b.L2OutboxInstanceID[0] ^= 1 }},
		{"capacity", "Outbox tree differs", func(b *GenericBridge) { b.EpochCapacity++ }},
	} {
		t.Run(test.name, func(t *testing.T) {
			manifest := i.manifest
			b := *manifest.GenericBridge
			test.mutate(&b)
			manifest.GenericBridge = &b
			for name, value := range map[string]any{"manifest.json": manifest, "commitments.json": i.Commitments} {
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(network, name), raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			mixed, err := BuildApproved(network, "")
			if err == nil {
				err = mixed.Install(t.TempDir())
			}
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("approved a mismatched bridge or failed for another reason: %v", err)
			}
		})
	}
}

func TestBridgeVersionsPerDirection(t *testing.T) {
	m := Manifest{ChainID: 3, Instance: common.Hash{4}}
	o := origin{EthereumNetworkIdentity: common.Hash{2}}
	route := GenericBridge{
		L1ChainID: 1, L1OutboxInstanceID: common.Hash{5}, L2OutboxInstanceID: common.Hash{6},
		L1BridgeVersion: 1, L2BridgeVersion: 1,
	}
	for _, dir := range []uint8{bridge.EthereumToMetis, bridge.MetisToEthereum} {
		want, err := route.domain(m, o, dir).Hash()
		if err != nil {
			t.Fatal(err)
		}
		other := route
		if dir == bridge.EthereumToMetis {
			other.L2BridgeVersion = 2
		} else {
			other.L1BridgeVersion = 2
		}
		if got, err := other.domain(m, o, dir).Hash(); err != nil || got != want {
			t.Fatalf("opposite upgrade changed direction %d: %s %v", dir, got, err)
		}
		if _, err := other.domain(m, o, 1-dir).Hash(); err == nil {
			t.Fatal("unsupported direction borrowed the other version")
		}
	}
}

func checkAcceptedOutbox(t *testing.T, image *Image) {
	t.Helper()
	b := image.manifest.GenericBridge
	domain := image.FrozenExecution().OutboxDomain
	root := bridge.RootIdentity{
		SourceDomain: domain, OutboxInstanceId: b.L2OutboxInstanceID, BridgeVersion: 1,
		EpochCapacity: b.EpochCapacity, Epoch: 1, EpochStartNonce: b.EpochCapacity,
		EpochCount: 1, RootGlobalCount: b.EpochCapacity + 1, Root: common.Hash{1},
	}
	post := checkpoint.VerifiedAccepted{Outbox: protocol.OutboxCheckpoint{
		Present: true, Identity: domain, Root: root.Root, Count: root.RootGlobalCount,
	}}
	if err := image.VerifyAcceptedRoot(post, root, bridge.OutboxOpening{}); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*bridge.RootIdentity){
		func(r *bridge.RootIdentity) { r.SourceDomain[0] ^= 1 },
		func(r *bridge.RootIdentity) { r.OutboxInstanceId = b.L1OutboxInstanceID },
		func(r *bridge.RootIdentity) { r.BridgeVersion++ },
		func(r *bridge.RootIdentity) { r.EpochCapacity++ },
		func(r *bridge.RootIdentity) { r.Epoch++ },
		func(r *bridge.RootIdentity) { r.EpochCount++ },
		func(r *bridge.RootIdentity) { r.EpochStartNonce++ },
		func(r *bridge.RootIdentity) { r.Root[0] ^= 1 },
	} {
		other := root
		change(&other)
		if err := image.VerifyAcceptedRoot(post, other, bridge.OutboxOpening{}); err == nil {
			t.Fatalf("accepted mismatched root %+v", other)
		}
	}
	post.Outbox.Count++
	if err := image.VerifyAcceptedRoot(post, root, bridge.OutboxOpening{}); err == nil || !strings.Contains(err.Error(), "not a sealed historical epoch") {
		t.Fatalf("expected rejection of a partial epoch before checking the opening, got %v", err)
	}
}
