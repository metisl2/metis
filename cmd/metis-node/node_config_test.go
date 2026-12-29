package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	libcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/noderun"
)

// Prepare through the shared CLI parser without starting services in config tests.
func prepareConfigCommand() *cobra.Command {
	root := &cobra.Command{Use: "metis-node"}
	cmd := &cobra.Command{Use: "run"}
	dir := nodeDirFlag(cmd.Flags())
	readConfig := nodeConfigFlags(cmd, dir)
	cmd.RunE = func(*cobra.Command, []string) error {
		path, cfg, err := readConfig()
		if err != nil {
			return err
		}
		o, err := noderun.PrepareObserver(path, cfg, false)
		if err != nil {
			return err
		}
		return o.Close()
	}
	root.AddCommand(cmd)
	return root
}

func TestRunConfig(t *testing.T) {
	source, err := filepath.Abs("../../spec/genesis")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	t.Chdir(work)
	for _, name := range []string{"approved", "override"} {
		if err := os.Symlink(source, name); err != nil {
			t.Fatal(err)
		}
	}
	configs := t.TempDir()
	peerID := func(seed byte) string {
		pk, err := libcrypto.UnmarshalEd25519PrivateKey(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize)))
		if err != nil {
			t.Fatal(err)
		}
		id, err := peer.IDFromPrivateKey(pk)
		if err != nil {
			t.Fatal(err)
		}
		return id.String()
	}
	first, second, third := peerID(1), peerID(2), peerID(3)
	seed := func(id string) string { return "/ip4/127.0.0.1/udp/24700/quic-v1/p2p/" + id }
	input := `{
		"Dir": "file-node", "Network": "approved", "Listen": "/ip4/127.0.0.1/udp/0/quic-v1",
		"Seeds": ["` + seed(first) + `"], "Archives": ["` + first + `"], "ReplayWitnessBytes": 8192, "L1References": "file-pairs.json",
		"sequencer": {"bid_updates_gwei": []},
		"History": {"Witness": 0, "HistoryWitness":19, "Logs": 50, "DisableLogs": true, "SignatureArchives": []}
	}`
	config := filepath.Join(configs, "node.json")
	if err := os.WriteFile(config, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dir, mode, source, pairs string
		flags, seeds, archives         []string
		logs, historyWindow            uint64
		disableLogs                    bool
	}{
		{
			name: "JSON only", dir: "file-node", mode: "full", source: "approved", pairs: "file-pairs.json",
			seeds: []string{seed(first)}, archives: []string{first}, logs: 50, historyWindow: 19, disableLogs: true,
		},
		{
			name: "explicit flags override JSON", dir: "flag-node", mode: "archive", source: "override", pairs: "cli-pairs.json",
			flags: []string{
				"--datadir", "flag-node", "--history.mode", "archive", "--network", "override", "--history.logs=0",
				"--history.logs.disable=false", "--history.l1-witness=0", "--l1-references", "cli-pairs.json", "--seed", seed(third), "--seed", seed(second),
				"--archive-peer", third, "--archive-peer", second,
			},
			seeds: []string{seed(third), seed(second)}, archives: []string{third, second},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"run", "--config", config}, tc.flags...)
			cmd := prepareConfigCommand()
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(work, tc.dir, "network.json"))
			if err != nil {
				t.Fatal(err)
			}
			var cfg nodeConfigFile
			if err := json.Unmarshal(raw, &cfg); err != nil {
				t.Fatal(err)
			}
			abs := func(path string) string {
				t.Helper()
				resolved, err := filepath.Abs(path)
				if err != nil {
					t.Fatal(err)
				}
				return resolved
			}
			if cfg.L1References != abs(tc.pairs) {
				t.Fatalf("L1 references %q, want %q", cfg.L1References, abs(tc.pairs))
			}
			if cfg.Dir != "" || cfg.History.Mode != tc.mode || cfg.Network != abs(tc.source) ||
				cfg.Artifacts != abs("contracts/out") ||
				cfg.AdminPort != 24910 || cfg.ReplayWitnessBytes != 8192 ||
				!slices.Equal(cfg.Seeds, tc.seeds) || !slices.Equal(cfg.Archives, tc.archives) {
				t.Fatalf("unexpected persisted configuration: %s", raw)
			}
			history := cfg.History
			if history.Logs == nil || *history.Logs != tc.logs || history.DisableLogs != tc.disableLogs ||
				history.Witness == nil || *history.Witness != 0 || history.HistoryWitness == nil || *history.HistoryWitness != tc.historyWindow || history.CLState != nil || history.State != nil {
				t.Fatalf("unexpected persisted retention settings: %s", raw)
			}
			keyPath := filepath.Join(work, tc.dir, "peer.key")
			keyBefore, err := os.ReadFile(keyPath)
			if err != nil {
				t.Fatal(err)
			}
			cmd = prepareConfigCommand()
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("repeat startup configuration: %v", err)
			}
			if key, err := os.ReadFile(keyPath); err != nil || !bytes.Equal(key, keyBefore) {
				t.Fatalf("saved key changed: %v", err)
			}
			if persisted, err := os.ReadFile(filepath.Join(work, tc.dir, "network.json")); err != nil || !bytes.Equal(persisted, raw) {
				t.Fatalf("saved configuration changed: %v", err)
			}
		})
	}
}

func TestRunPartialConfig(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "node")
	config := filepath.Join(root, "init.json")
	if err := os.WriteFile(config, []byte(`{"Network": "../../spec/genesis", "AdminPort": 0, "Seeds": null, "Archives": null, "History": {"Witness": null}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := prepareConfigCommand()
	cmd.SetArgs([]string{"run", "--config", config, "--datadir", dir, "--admin-port", "25010",
		"--listen", "/ip4/127.0.0.1/udp/0/quic-v1", "--history.logs=0"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "network.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg noderun.Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.AdminPort != 25010 || cfg.History.Logs == nil || *cfg.History.Logs != 0 || cfg.History.Witness != nil {
		t.Fatalf("unexpected persisted configuration: %s", raw)
	}
}

func TestRunRejectsInvalidConfigBeforeCreatingDirectory(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"syntax", `{"History":`, "unexpected EOF"},
		{"unknown field", `{"Archive": []}`, `unknown field "Archive"`},
		{"removed role", `{"Role":"archive"}`, `unknown field "Role"`},
		{"unknown nested field", `{"History": {"Windwo": 0}}`, `unknown field "Windwo"`},
		{"archive history witness", `{"History":{"Mode":"archive","HistoryWitness":1}}`, "requires full Witness and state retention"},
		{"invalid history witness", `{"History":{"HistoryWitness":-1}}`, "cannot unmarshal number"},
		{"invalid type", `{"History": {"Witness": "0"}}`, "cannot unmarshal string"},
		{"extra value", `{} {}`, "expected a single JSON object"},
		{"null", `null`, "expected a JSON object"},
		{"null scalar", `{"AdminPort": null}`, "AdminPort cannot be null"},
		{"null history", `{"History": null}`, "History cannot be null"},
		{"null nested scalar", `{"History": {"DisableLogs": null}}`, "History.DisableLogs cannot be null"},
		{"null seed entry", `{"Seeds": [null]}`, "Seeds[0] cannot be null"},
		{"node validation", `{"History": {"Mode": "archive", "Witness": 1}}`, "requires full Witness and state retention"},
		{"settlement without references", `{"History":{"SettlementRoute":"route.json"}}`, "settlement synchronization requires two L1 references"},
		{"evidence without route", `{"History":{"FinalityEvidence":"evidence"}}`, "finality evidence requires a settlement route"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "node")
			config := filepath.Join(root, "init.json")
			if err := os.WriteFile(config, []byte(tc.input), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := nodeCommand()
			cmd.SetArgs([]string{"run", "--config", config, "--datadir", dir, "--network", ".",
				"--listen", "/ip4/127.0.0.1/udp/0/quic-v1"})
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid config created node directory: %v", err)
			}
		})
	}
}

func TestRunRejectsObsoleteSavedArchiveRole(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "network.json")
	raw := []byte(`{"Role":"archive","Network":"../../spec/genesis","Listen":"/ip4/127.0.0.1/udp/0/quic-v1","AdminPort":24910}`)
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := nodeCommand()
	cmd.SetArgs([]string{"run", "--datadir", dir})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), `unknown field "Role"`) {
		t.Fatalf("legacy archive configuration must fail before applying full defaults: %v", err)
	}
	if saved, err := os.ReadFile(config); err != nil || !bytes.Equal(saved, raw) {
		t.Fatalf("saved configuration changed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "genesis")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected database installation: %v", err)
	}
}

func TestRunRejectsNullSavedHistory(t *testing.T) {
	for _, tc := range []struct{ name, history, want string }{
		{"history", "null", "History cannot be null"},
		{"mode", `{"Mode":null}`, "History.Mode cannot be null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "archive")
			cmd := prepareConfigCommand()
			cmd.SetArgs([]string{"run", "--datadir", dir, "--network", "../../spec/genesis",
				"--listen", "/ip4/127.0.0.1/udp/0/quic-v1", "--history.mode", "archive"})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "network.json")
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(saved, &fields); err != nil {
				t.Fatal(err)
			}
			fields["History"] = json.RawMessage(tc.history)
			edited, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, edited, 0600); err != nil {
				t.Fatal(err)
			}
			cmd = prepareConfigCommand()
			cmd.SetArgs([]string{"run", "--datadir", dir})
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q before applying full-mode defaults, got %v", tc.want, err)
			}
		})
	}
}

// A pipe-backed --config can be consumed once. Restart overlays it on network.json.
func TestRunConfigFromPipe(t *testing.T) {
	dir := t.TempDir()
	saved := noderun.Config{RPC: noderun.DefaultRPCConfig(), AdminPort: 24912}
	raw, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "network.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	if err = json.NewEncoder(writer).Encode(struct {
		Dir string
		RPC map[string]bool
	}{dir, map[string]bool{"WS": true}}); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	path := nodeDirFlag(cmd.Flags())
	read := nodeConfigFlags(cmd, path)
	if err := cmd.ParseFlags([]string{"--config", fmt.Sprintf("/dev/fd/%d", reader.Fd()), "--ws.port", "9987"}); err != nil {
		t.Fatal(err)
	}
	gotDir, cfg, err := read()
	if err != nil {
		t.Fatal(err)
	}
	if gotDir != dir || cfg == nil || cfg.AdminPort != saved.AdminPort || !cfg.RPC.WS || cfg.RPC.WSPort != 9987 {
		t.Fatalf("pipe overlay: %s %+v", gotDir, cfg)
	}
}

func TestConfigCheck(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	file := filepath.Join(t.TempDir(), "private-input.json")
	data := fmt.Sprintf(`{"Dir":%q,"Network":"../../spec/genesis","Artifacts":"../../contracts/out","Listen":"/ip4/127.0.0.1/udp/0/quic-v1","RPC":{"IPCPath":"private-socket","WS":true},"History":{"Witness":7}}`, dir)
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(args ...string) ([]byte, error) {
		cmd := nodeCommand()
		cmd.SilenceUsage = true
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"config", "check"}, args...))
		err := cmd.Execute()
		return out.Bytes(), err
	}
	references := filepath.Join(t.TempDir(), "private-references.json")
	pairs := `{"BN0":"https://cl-a.invalid","EL0":"https://el-a.invalid","BN1":"https://cl-b.invalid","EL1":"https://el-b.invalid"}`
	if err := os.WriteFile(references, []byte(pairs), 0600); err != nil {
		t.Fatal(err)
	}
	flags := []string{"--config", file, "--http", "--http.api=eth,metis", "--history.witness=13", "--history.l1-witness=27", "--l1-references", references, "--announce=/dns4/node.example/udp/4100/quic-v1"}
	dataOut, err := check(flags...)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Role, NetworkInstanceID, GenesisBlockID, SyncMode string
		Announce                                          string
		Dependencies                                      struct{ L1References bool }
		History                                           struct {
			Mode                                    string
			Witness, HistoryWitness, CLState, State uint64
		}
		RPC struct {
			HTTP, WS       []string
			IPC, KeyReveal bool
		}
	}
	if err := json.Unmarshal(dataOut, &result); err != nil || result.Role != "observer" || result.SyncMode != "public" || len(result.NetworkInstanceID) != 66 || len(result.GenesisBlockID) != 66 ||
		result.History.Mode != "full" || result.History.Witness != 13 || result.History.HistoryWitness != 27 || result.History.CLState != 2048 || result.History.State != 1024 ||
		!slices.Equal(result.RPC.HTTP, []string{"eth", "metis"}) || !slices.Equal(result.RPC.WS, []string{"eth", "net", "web3"}) || !result.RPC.IPC || !result.RPC.KeyReveal {
		t.Fatalf("effective config %s: %v", dataOut, err)
	}
	if !result.Dependencies.L1References || result.Announce != "/dns4/node.example/udp/4100/quic-v1" {
		t.Fatal("missing configured L1 or P2P announcement", string(dataOut))
	}
	for _, secret := range []string{dir, "private-socket", "contracts/out", "spec/genesis", "private-references", ".invalid"} {
		if bytes.Contains(dataOut, []byte(secret)) {
			t.Fatal("raw operator input in output", secret)
		}
	}
	for _, flag := range []string{"--http.addr=https://demo:EXAMPLE@node.invalid/private", "--ws.addr=127.0.0.1:5300", "--http.addr=user@host", "--ws.addr=::1%zone/private"} {
		raw, err := check("--config", file, "--http", flag)
		if err == nil || len(raw) != 0 || strings.Contains(err.Error(), strings.SplitN(flag, "=", 2)[1]) || strings.Contains(err.Error(), "EXAMPLE") {
			t.Errorf("invalid RPC host accepted or echoed: output length %d, error %v", len(raw), err)
		}
	}
	if raw, err := check("--config", file, "--http", "--http.addr=::1", "--ws.addr=node.example.invalid"); err != nil ||
		!bytes.Contains(raw, []byte("[::1]:8545")) || !bytes.Contains(raw, []byte("node.example.invalid:8546")) {
		t.Fatal("IPv6 and host name", string(raw), err)
	}
	for _, flag := range []string{"--history.mode=archive", "--ws.api=bad", "--admin-port=-1", "--network=missing", "--l1-references=missing"} {
		if _, err := check("--config", file, flag); err == nil {
			t.Fatal("accepted", flag)
		}
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("check created data directory", err)
	}
	cmd := prepareConfigCommand()
	cmd.SetArgs(append([]string{"run"}, flags...))
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "network.json")
	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	again, err := check("--datadir", dir)
	if err != nil || !bytes.Equal(again, dataOut) {
		t.Fatal("saved config differs", string(again), err)
	}
	if _, err := check("--datadir", dir, "--history.witness=20"); err == nil {
		t.Fatal("accepted conflicting saved history")
	}
	limited, err := check("--datadir", dir, "--http=false", "--ipcdisable")
	if err != nil || json.Unmarshal(limited, &result) != nil || result.RPC.IPC || result.RPC.KeyReveal || len(result.RPC.HTTP) != 0 {
		t.Fatal("KeyReveal enabled without a metis endpoint", string(limited), err)
	}
	if after, err := os.ReadFile(configPath); err != nil || !bytes.Equal(before, after) {
		t.Fatal("rewrote saved config", err)
	}
}
