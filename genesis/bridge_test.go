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
		ReceiverUpgrade: BridgeUpgrade{ActivationBlock: 100, Implementation: BridgeDeployment{common.Address{3}, common.Hash{5}}},
		Settlement:      route, Hub: route, Receiver: route, HistoryRegistry: route, HistoryInstance: common.Hash{7}, HistoryProfile: common.Hash{8}, SettlementInstance: common.HexToHash("0x44"), SettlementProfile: common.HexToHash("0x55"),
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

	// Approval and the installed EL dump must describe the same L1 route.
	for _, test := range []struct {
		name, message string
		mutate        func(*GenericBridge)
	}{
		{"fee", "baseFee() differs", func(b *GenericBridge) { b.FixedFeeWei = big.NewInt(14) }},
		{"activation", "receiver schedule differs", func(b *GenericBridge) { b.ReceiverUpgrade.ActivationBlock++ }},
		{"implementation", "receiver schedule differs", func(b *GenericBridge) { b.Receiver.Implementation.CodeHash[0] ^= 1 }},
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
