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

func TestGenericBridgeGenesis(t *testing.T) {
	authority, err := jsonfile.Read[l1source.Authority](authorityPath)
	if err != nil {
		t.Fatal(err)
	}
	// The routes are deployment identities supplied by the genesis ceremony.
	// Initial installation does not require either remote business to be enabled.
	route := BridgeProxy{
		Proxy:          BridgeDeployment{common.HexToAddress("0x1234"), common.HexToHash("0x1111")},
		Implementation: BridgeDeployment{common.HexToAddress("0x5678"), common.HexToHash("0x2222")},
	}
	bridge := &GenericBridge{
		L1METISToken: common.HexToAddress("0x7890"), L1ChainID: authority.Chain.ChainID.Uint64(),
		Settlement: route, Hub: route, Receiver: route, HistoryRegistry: route, HistoryInstance: common.Hash{7}, HistoryProfile: common.Hash{8}, SettlementInstance: common.HexToHash("0x44"), SettlementProfile: common.HexToHash("0x55"),
		L1OutboxInstance: common.HexToHash("0x66"), L2OutboxInstance: common.HexToHash("0x77"),
		EpochCapacity: 300, MaxTargetGas: 100000, MaxDataBytes: 4096, FixedFeeWei: new(big.Int).Lsh(big.NewInt(1), 200),
	}
	path := writeManifest(t, func(m *Manifest) {
		bridge.Owner = m.HubOwner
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

	t.Run("fixed Accepted Outbox", func(t *testing.T) { checkAcceptedOutbox(t, i) })

	// Approval and the installed EL dump must describe the same L1 route.
	for _, test := range []struct {
		name, message string
		mutate        func(*GenericBridge)
	}{
		{"fee", "baseFee() differs", func(b *GenericBridge) { b.FixedFeeWei = big.NewInt(14) }},
		{"proxy address", "receiver differs", func(b *GenericBridge) { b.Receiver.Proxy.Account[0] ^= 1 }},
		{"proxy code", "receiver differs", func(b *GenericBridge) { b.Receiver.Proxy.CodeHash[0] ^= 1 }},
		{"implementation address", "receiver differs", func(b *GenericBridge) { b.Receiver.Implementation.Account[0] ^= 1 }},
		{"implementation", "receiver differs", func(b *GenericBridge) { b.Receiver.Implementation.CodeHash[0] ^= 1 }},
		{"source Hub", "source Hub differs", func(b *GenericBridge) { b.Hub.Implementation.CodeHash[0] ^= 1 }},
		{"settlement", "settlement differs", func(b *GenericBridge) { b.Settlement.Proxy.Account[0] ^= 1 }},
		{"settlement profile", "settlement differs", func(b *GenericBridge) { b.SettlementProfile[0] ^= 1 }},
		{"inbound domain", "sourceDomain() differs", func(b *GenericBridge) { b.L1OutboxInstance[0] ^= 1 }},
		{"outbound domain", "Outbox tree differs", func(b *GenericBridge) { b.L2OutboxInstance[0] ^= 1 }},
		{"missing capacity and unknown tree", "invalid bridge epoch capacity", func(b *GenericBridge) { b.EpochCapacity = 0; b.L2OutboxInstance[0] ^= 1 }},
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
			if err == nil && test.name == "fee" {
				err = mixed.Install(t.TempDir())
			}
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("approved a mismatched bridge or failed for another reason: %v", err)
			}
		})
	}
}

func checkAcceptedOutbox(t *testing.T, image *Image) {
	t.Helper()
	b := image.manifest.GenericBridge
	domain := image.FrozenExecution().OutboxDomain
	root := bridge.RootIdentity{
		SourceDomain: domain, OutboxInstanceId: b.L2OutboxInstance, CommitmentVersion: 1,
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
		func(r *bridge.RootIdentity) { r.OutboxInstanceId = b.L1OutboxInstance },
		func(r *bridge.RootIdentity) { r.CommitmentVersion++ },
		func(r *bridge.RootIdentity) { r.EpochCapacity++ },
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
