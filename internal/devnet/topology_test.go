package devnet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"crypto/mldsa"

	"github.com/metisl2/metis/internal/signing/keystore"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/noderun"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/telemetry"
)

const developmentArtifacts = "../../contracts/out"

func TestInitPreservesRotatedOperator(t *testing.T) {
	dir := t.TempDir()
	if err := InitNetwork(dir, 24700, false, 2); err != nil {
		t.Fatal(err)
	}
	member := filepath.Join(dir, "validator")
	cfg, err := jsonfile.Read[noderun.OperatorConfig](filepath.Join(member, noderun.OperatorConfigFile))
	if err != nil {
		t.Fatal(err)
	}
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	pw, err := os.ReadFile(filepath.Join(member, cfg.PasswordFile))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.L1AnchorMinPublishInterval != "5s" {
		t.Fatalf("development publication interval %q", cfg.L1AnchorMinPublishInterval)
	}
	cfg.L1AnchorMinPublishInterval = "2m"
	cfg.KeyFile = "rotated.key"
	if err := keystore.Save(filepath.Join(member, cfg.KeyFile), key, pw, keystore.LightKDFParams()); err != nil {
		t.Fatal(err)
	}
	cfg.PublicKey = key.PublicKey().Bytes()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(member, noderun.OperatorConfigFile), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := InitNetwork(dir, 24700, false, 2); err != nil {
		t.Fatal(err)
	}
	actual, err := os.ReadFile(filepath.Join(member, noderun.OperatorConfigFile))
	if err != nil || !bytes.Equal(actual, raw) {
		t.Fatal("rotated operator configuration changed", err)
	}
	backend, err := signing.LoadLocalKey(filepath.Join(member, cfg.KeyFile), filepath.Join(member, cfg.PasswordFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(backend.PublicKey(), cfg.PublicKey) {
		t.Fatal("rotated public key mismatch")
	}
}

func TestInitRejectsConflictingModeBeforeWrites(t *testing.T) {
	for _, tc := range []struct {
		member              string
		existing, requested bool
	}{
		{"sequencer-b", false, true},
		{"full", true, false},
	} {
		t.Run(tc.member, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, tc.member)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			data := fmt.Appendf(nil, `{"Public":%t}`, tc.existing)
			path := filepath.Join(dir, "network.json")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if err := InitNetwork(root, 24700, tc.requested, 2); err == nil {
				t.Fatal("reinitialized a directory belonging to another mode")
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 1 || entries[0].Name() != tc.member {
				t.Fatalf("initialized nodes before checking all existing configs: %v %v", entries, err)
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("conflicting config changed: %s %v", got, err)
			}
		})
	}
}

func TestDevnetRejectsStandaloneDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sequencer-b")
	o, err := noderun.PrepareObserver(dir, &noderun.Config{
		History: noderun.HistoryConfig{Mode: noderun.HistoryArchive}, Listen: "/ip4/127.0.0.1/udp/0/quic-v1", AdminPort: 24910,
		Network: "../../spec/genesis", Artifacts: "../../contracts/out",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "network.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = InitNetwork(root, 24700, false, 2); err == nil {
		t.Fatal("devnet init accepted standalone data directory")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("standalone config changed", err)
	}
	if _, err = os.Stat(filepath.Join(root, "relay-a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("devnet initialized another member", err)
	}
	if err = Run(t.Context(), dir, "", developmentArtifacts, 0, telemetry.Config{}); err == nil || !strings.Contains(err.Error(), "standalone") {
		t.Fatalf("expected standalone directory rejection, got %v", err)
	}
}

func TestDevelopmentOperatorPasswordFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "operator.password"), []byte("dev pass \r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := developmentOperator(dir, noderun.ValidatorRole, 1); err != nil {
		t.Fatal(err)
	}
	cfg, err := jsonfile.Read[noderun.OperatorConfig](filepath.Join(dir, noderun.OperatorConfigFile))
	if err != nil {
		t.Fatal(err)
	}
	key, err := signing.LoadLocalKey(filepath.Join(dir, cfg.KeyFile), filepath.Join(dir, cfg.PasswordFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(key.PublicKey(), cfg.PublicKey) {
		t.Fatal("public key mismatch")
	}
}

func TestDevnetRejectsInvalidRoleIndex(t *testing.T) {
	dir := t.TempDir()
	for _, config := range []string{
		`{"Role":"validator","Index":0}`,
		`{"Role":"validator","Index":64}`,
		`{"Role":"sequencer"}`,
		`{"Role":"observer","Public":true,"Index":0}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, "network.json"), []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Run(t.Context(), dir, "unused", developmentArtifacts, 0, telemetry.Config{}); err == nil || !strings.Contains(err.Error(), "explicit member index") {
			t.Fatal(config, err)
		}
	}
}

func TestDevnetHistoryModeTopology(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "archive")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "network.json")
	if err := os.WriteFile(path, []byte(`{"Role":"archive","Public":true,"Listen":"/ip4/127.0.0.1/udp/0/quic-v1"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), dir, "../../spec/genesis", developmentArtifacts, 0, telemetry.Config{}); err == nil || !strings.Contains(err.Error(), "invalid node runtime role") {
		t.Fatalf("obsolete observer config must fail before startup: %v", err)
	}
	if err := InitNetwork(root, 24900, true, 2); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, mode string
		runtime    noderun.Role
		observer   bool
	}{
		{"archive", noderun.HistoryArchive, noderun.ObserverRole, true},
		{"archive-b", noderun.HistoryArchive, noderun.ObserverRole, true},
		{"full", noderun.HistoryFull, noderun.ObserverRole, true},
		{"relay-a", "", noderun.GatewayRole, false},
		{"validator", "", noderun.ValidatorRole, false},
		{"sequencer-a", "", noderun.SequencerRole, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := readDevnetConfig(filepath.Join(root, tc.name, "network.json"), true)
			if err != nil {
				t.Fatal(err)
			}
			if (c.Index != nil) != (tc.runtime == noderun.SequencerRole) || c.Index != nil && *c.Index != 0 {
				t.Fatal("wrong sequencer identity")
			}
			if (c.Role == noderun.ObserverRole) != tc.observer || c.Role != tc.runtime || c.History.Mode != tc.mode {
				t.Fatalf("observer=%t role=%s saved mode=%q", (c.Role == noderun.ObserverRole), c.Role, c.History.Mode)
			}
		})
	}
}

func TestDevnetMemberTransportConfiguration(t *testing.T) {
	root := t.TempDir()
	if err := InitNetwork(root, 24900, false, 2); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, listen, want string
	}{
		{"validator", "/ip4/127.0.0.1/udp/0/quic-v1", "hidden core"},
		{"sequencer-a", "", "hidden core"},
		{"relay-a", "/ip4/127.0.0.1/tcp/0", "invalid QUIC listen address"},
	} {
		t.Run(tc.member, func(t *testing.T) {
			dir := filepath.Join(root, tc.member)
			path := filepath.Join(dir, "network.json")
			cfg, err := readDevnetConfig(path, true)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Listen = tc.listen
			cfg.TCPListen = "/ip4/127.0.0.1/tcp/0"
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			err = Run(t.Context(), dir, "", "", 0, telemetry.Config{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q before opening genesis: %v", tc.want, err)
			}
		})
	}
}

func TestDevnetObserverRequiresPublicListener(t *testing.T) {
	t.Chdir("../..")
	root := t.TempDir()
	if err := InitNetwork(root, 24900, true, 2); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "archive")
	path := filepath.Join(dir, "network.json")
	c, err := readDevnetConfig(path, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, listen, want string
		public             bool
	}{
		{"hidden network", c.Listen, "observer requires public networking", false},
		{"missing listener", "", "invalid QUIC listen address", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := c
			c.Public, c.Listen = tc.public, tc.listen
			data, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := Run(ctx, dir, DevelopmentNetwork, developmentArtifacts, 0, telemetry.Config{}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "genesis")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid observer started database installation: %v", err)
			}
		})
	}
}

func TestPrepareManifestRetainsInstance(t *testing.T) {
	network := t.TempDir()
	template := filepath.Join("..", "..", DevelopmentNetwork, "manifest.json")
	if err := PrepareManifest(network, template, 0); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(network, "manifest.json")
	initial, err := genesis.ReadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := PrepareManifest(network, template, 0); err != nil {
		t.Fatal(err)
	}
	current, err := genesis.ReadManifest(path)
	if err != nil || current.Instance != initial.Instance {
		t.Fatalf("development manifest replaced its instance: %v", err)
	}
}

func TestPrivateSingleGateway(t *testing.T) {
	root := t.TempDir()
	if err := InitNetwork(root, 24900, true, 1); err == nil {
		t.Fatal("public topology admitted one gateway")
	}
	if err := InitNetwork(root, 24900, false, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "relay-b")); !os.IsNotExist(err) {
		t.Fatal("unexpected standby", err)
	}
	cfg, err := readDevnetConfig(filepath.Join(root, "validator", "network.json"), true)
	if err != nil || len(cfg.Gateways) != 1 || cfg.Listen != "" {
		t.Fatal("validator gateway configuration", cfg.Gateways, err)
	}
}
