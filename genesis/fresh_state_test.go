package genesis

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm/runtime"

	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/internal/jsonfile"
)

var hubQueueCapacitySelector = abimethod.Selector("QUEUE_CAPACITY()")

func freshNetwork(t *testing.T, manifest string) string {
	t.Helper()
	dir := t.TempDir()
	for name, src := range map[string]string{"manifest.json": manifest, "authority.json": authorityPath, "evidence.json": evidencePath} {
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestFreshStatePublication(t *testing.T) {
	dir := freshNetwork(t, manifestPath)
	approved, err := jsonfile.Read[Commitments]("../spec/genesis/commitments.json")
	if err != nil {
		t.Fatal(err)
	}
	published, err := os.ReadFile("../spec/genesis/" + executionDump)
	if err != nil {
		t.Fatal(err)
	}
	for _, artifacts := range []string{"../contracts/out", "../contracts/out/"} {
		i, err := Generate(dir, artifacts)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, executionDump))
		if err != nil {
			t.Fatal(err)
		}
		if i.Commitments != approved || !bytes.Equal(raw, published) {
			t.Fatal("generated state or approved commitments differ")
		}
	}
	if _, err = os.Stat(filepath.Join(dir, "commitments.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("generator published approval")
	}
}

func TestFreshStateRejection(t *testing.T) {
	dir := freshNetwork(t, manifestPath)
	file := filepath.Join(dir, executionDump)
	original, err := os.ReadFile("../spec/genesis/" + executionDump)
	if err != nil {
		t.Fatal(err)
	}
	approved, err := os.ReadFile("../spec/genesis/commitments.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "commitments.json"), approved, 0600); err != nil {
		t.Fatal(err)
	}
	write := func(raw []byte) {
		t.Helper()
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(original)
	image, err := BuildApproved(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	write(original[:len(original)-1])
	if err = image.Install(dest); err == nil {
		t.Fatal("installed truncated dump")
	}
	if _, err = os.Stat(filepath.Join(dest, "genesis")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial install published")
	}
	write(original)
	if err = image.Install(dest); err != nil {
		t.Fatal(err)
	}
	foreign := freshNetwork(t, writeManifest(t, func(m *Manifest) { m.Instance = common.HexToHash("0x1234"); signFixtureNetwork(t, m) }))
	if _, err := Generate(foreign, "../contracts/out"); err != nil {
		t.Fatal(err)
	}
	other, err := os.ReadFile(filepath.Join(foreign, executionDump))
	if err != nil {
		t.Fatal(err)
	}
	write(other)
	if _, err := BuildApproved(dir, ""); err == nil || !strings.Contains(err.Error(), "expected genesis commitments differ") {
		t.Fatalf("foreign network package: %v", err)
	}
	migration, err := os.ReadFile("../spec/testvectors/migration/baseline.l2state")
	if err != nil {
		t.Fatal(err)
	}
	write(migration)
	if _, err := BuildNetwork(dir, ""); err == nil || !strings.Contains(err.Error(), "dump header differs") {
		t.Fatalf("migration stream: %v", err)
	}
	constructed, err := Build(manifestPath, authorityPath, evidencePath, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"storage", "code", "timestamp"} {
		t.Run(kind, func(t *testing.T) {
			el := *constructed.Execution
			addr := systemAddresses.L2DARegistry
			el.Alloc = maps.Clone(el.Alloc)
			a := el.Alloc[addr]
			switch kind {
			case "storage":
				a.Storage = maps.Clone(a.Storage)
				a.Storage[common.Hash{}] = common.HexToHash("0x1234")
			case "code":
				a.Code = []byte{0}
			case "timestamp":
				el.Timestamp++
			}
			el.Alloc[addr] = a
			var buf bytes.Buffer
			if err := writeFreshDump(&buf, &el); err != nil {
				t.Fatal(err)
			}
			write(buf.Bytes())
			want := "expected genesis commitments differ"
			if kind == "timestamp" {
				want = "dump header differs"
			}
			if _, err := BuildApproved(dir, ""); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: %v", kind, err)
			}
		})
	}
}

func TestPackagedHubReleases(t *testing.T) {
	dir := freshNetwork(t, writeManifest(t, func(m *Manifest) { m.HubUpgrades = [2]uint64{2, 3} }))
	i, err := Generate(dir, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	approval, err := json.Marshal(i.Commitments)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "commitments.json"), approval, 0600); err != nil {
		t.Fatal(err)
	}
	packaged, err := BuildApproved(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	want := common.Hash{31: 128}
	for stage, release := range packaged.forks.Releases {
		result, _, err := runtime.Execute(release.Code, hubQueueCapacitySelector[:], nil)
		if err != nil || !bytes.Equal(result, want[:]) {
			t.Fatalf("packaged Hub release %d returned queue capacity 0x%x: %v", stage, result, err)
		}
	}
	releasePath := releaseFile(dir, development.HubCodeHashes[1])
	if err = os.Remove(releasePath); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildApproved(dir, ""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing scheduled release: %v", err)
	}
	if err = os.WriteFile(releasePath, i.forks.Releases[2].Code, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildApproved(dir, ""); err == nil || !strings.Contains(err.Error(), "unapproved Hub runtime") {
		t.Fatalf("wrong scheduled release: %v", err)
	}
}

// The original geth Genesis includes an account leaf for a zero liquid allocation.
func TestZeroLiquidGenesis(t *testing.T) {
	dir := freshNetwork(t, writeManifest(t, func(m *Manifest) { m.SupplyGwei -= m.LiquidGwei; m.LiquidGwei = 0 }))
	image, err := Generate(dir, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	account, exists := image.executionAccounts()[image.manifest.LiquidRecipient]
	if !exists || account.Balance == nil || account.Balance.Sign() != 0 || account.Nonce != 0 || len(account.Code) != 0 {
		t.Fatalf("zero liquid allocation lost its empty account leaf: %+v", account)
	}
	// Verify the same allocation after reopening the authenticated dump.
	reopened, err := BuildNetwork(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if account, exists := reopened.executionAccounts()[image.manifest.LiquidRecipient]; !exists || account.Balance == nil || account.Balance.Sign() != 0 {
		t.Fatalf("zero liquid account was absent from the dump: %+v", account)
	}
}

func TestLiquidRecipientAtSimulationAddress(t *testing.T) {
	recipient := common.HexToAddress("0x7109709ECfa91a80626fF3989D68f67F5b1DD12D")
	dir := freshNetwork(t, writeManifest(t, func(m *Manifest) { m.LiquidRecipient = recipient }))
	image, err := Generate(dir, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	a := image.FreshExecutionAccount(recipient)
	if a.Balance == nil || a.Balance.Cmp(wei(image.manifest.LiquidGwei)) != 0 || a.Nonce != 0 || len(a.Code) != 0 {
		t.Fatal("liquid recipient must be an ordinary funded account")
	}
}

func TestSelectedGenesisArtifacts(t *testing.T) {
	network := freshNetwork(t, manifestPath)
	selected := filepath.Join(t.TempDir(), "artifacts")
	if err := os.CopyFS(selected, os.DirFS("../contracts/out")); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(network, selected); err != nil {
		t.Fatal(err)
	}
	dump := filepath.Join(network, executionDump)
	published, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(selected, "L1Origin.sol", "L1Origin.json")
	original, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("previous address source comment", func(t *testing.T) {
		data := bytes.ReplaceAll(original, []byte(addressSourceHash.Hex()), []byte(generatedAddressSourceHash.Hex()))
		if bytes.Equal(data, original) {
			t.Fatal("artifact metadata lacks the current address source hash")
		}
		if err := os.WriteFile(source, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Generate(network, selected); err != nil {
			t.Fatal(err)
		}
		current, err := os.ReadFile(dump)
		if err != nil || !bytes.Equal(current, published) {
			t.Fatalf("the previous address source comment changed the dump: %v", err)
		}
	})
	for _, tc := range []struct {
		name, creationCode, want string
		staleAddresses           bool
	}{
		{name: "missing", want: source},
		{name: "empty runtime", creationCode: "0x00", want: "invalid constructor runtime size"},
		{name: "faulting opcode", creationCode: "0x55", want: "stack underflow"},
		{name: "stale address bindings", staleAddresses: true, want: "compiled address bindings differ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var data []byte
			switch {
			case tc.creationCode != "":
				var artifact map[string]json.RawMessage
				if err := json.Unmarshal(original, &artifact); err != nil {
					t.Fatal(err)
				}
				artifact["bytecode"] = json.RawMessage(`{"object":"` + tc.creationCode + `"}`)
				updated, err := json.Marshal(artifact)
				if err != nil {
					t.Fatal(err)
				}
				data = updated
			case tc.staleAddresses:
				data = bytes.ReplaceAll(original, []byte(addressSourceHash.Hex()), []byte(common.Hash{}.Hex()))
				if bytes.Equal(data, original) {
					t.Fatal("artifact metadata lacks the current address source hash")
				}
			default:
				if err := os.Remove(source); err != nil {
					t.Fatal(err)
				}
			}
			if data != nil {
				if err := os.WriteFile(source, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Generate(network, selected)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "L1Origin") {
				t.Fatalf("producer did not reject the selected constructor: %v", err)
			}
			current, err := os.ReadFile(dump)
			if err != nil || !bytes.Equal(current, published) {
				t.Fatalf("failed generation changed the published dump: %v", err)
			}
		})
	}
}
