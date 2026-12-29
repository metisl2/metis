package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/metisl2/metis/internal/noderun"
)

type nodeConfigFile struct {
	Dir string
	noderun.Config
}

func nodeConfigFlags(cmd *cobra.Command, dir *string) func() (string, *noderun.Config, error) {
	flags := cmd.Flags()
	configPath := flags.String("config", "", "JSON node configuration")
	var defaults nodeConfigFile
	defaults.Artifacts = defaultArtifacts
	defaults.AdminPort = 24910
	defaults.RPC = noderun.DefaultRPCConfig()
	cfg := defaults
	overrides := []func() bool{
		bindNodeFlag(flags, flags.BoolVar, &cfg.RPC.HTTP, "http", "enable HTTP RPC"),
		bindNodeFlag(flags, flags.BoolVar, &cfg.RPC.WS, "ws", "enable WebSocket RPC"),
		bindNodeFlag(flags, flags.BoolVar, &cfg.RPC.IPCDisable, "ipcdisable", "disable local IPC"),
		bindNodeFlag(flags, flags.StringVar, &cfg.RPC.IPCPath, "ipcpath", "IPC socket path (relative to node directory or absolute)"),
		bindNodeFlag(flags, flags.StringVar, &cfg.RPC.HTTPAddr, "http.addr", "HTTP listen address"),
		bindNodeFlag(flags, flags.IntVar, &cfg.RPC.HTTPPort, "http.port", "HTTP listen port"),
		bindRPCList(flags, &cfg.RPC.HTTPAPI, "http.api", "HTTP RPC namespaces"),
		bindRPCList(flags, &cfg.RPC.HTTPVHosts, "http.vhosts", "allowed HTTP hostnames"),
		bindRPCList(flags, &cfg.RPC.HTTPCorsDomain, "http.corsdomain", "allowed HTTP browser origins"),
		bindNodeFlag(flags, flags.StringVar, &cfg.RPC.HTTPRPCPrefix, "http.rpcprefix", "HTTP RPC path prefix"),
		bindNodeFlag(flags, flags.StringVar, &cfg.RPC.WSAddr, "ws.addr", "WebSocket listen address"),
		bindNodeFlag(flags, flags.IntVar, &cfg.RPC.WSPort, "ws.port", "WebSocket listen port"),
		bindRPCList(flags, &cfg.RPC.WSAPI, "ws.api", "WebSocket RPC namespaces"),
		bindRPCList(flags, &cfg.RPC.WSOrigins, "ws.origins", "allowed WebSocket origins"),
		bindNodeFlag(flags, flags.StringVar, &cfg.RPC.WSRPCPrefix, "ws.rpcprefix", "WebSocket RPC path prefix"),
		bindNodeFlag(flags, flags.IntVar, &cfg.RPC.BatchRequestLimit, "rpc.batch-request-limit", "maximum calls in one batch"),
		bindNodeFlag(flags, flags.IntVar, &cfg.RPC.BatchResponseMaxSize, "rpc.batch-response-max-size", "maximum batch response bytes"),
		bindNodeFlag(flags, flags.IntVar, &cfg.RPC.HTTPBodyLimit, "rpc.http-body-limit", "maximum HTTP body size in bytes"),
		bindNodeFlag(flags, flags.StringVar, &cfg.Network, "network", "approved Genesis network directory"),
		bindNodeFlag(flags, flags.StringVar, &cfg.Artifacts, "artifacts", "compiled contract artifacts"),
		bindNodeFlag(flags, flags.StringVar, &cfg.L1References, "l1-references", "two independent L1 Beacon/Execution pairs"),
		bindNodeFlag(flags, flags.StringVar, &cfg.Listen, "listen", "QUIC listen multiaddress"),
		bindNodeFlag(flags, flags.StringVar, &cfg.Announce, "announce", "external QUIC multiaddress (defaults to listener addresses)"),
		bindNodeFlag(flags, flags.StringVar, &cfg.TCPListen, "tcp-listen", "optional TCP fallback listen multiaddress"),
		bindNodeFlag(flags, flags.StringVar, &cfg.TCPAnnounce, "tcp-announce", "external TCP fallback multiaddress"),
		bindNodeFlag(flags, flags.IntVar, &cfg.AdminPort, "admin-port", "loopback management port"),
		bindNodeFlag(flags, flags.StringArrayVar, &cfg.Seeds, "seed", "bootstrap multiaddress with PeerID (repeatable)"),
		bindNodeFlag(flags, flags.StringArrayVar, &cfg.Archives, "archive-peer", "preferred archive PeerID (repeatable)"),
		bindNodeFlag(flags, flags.StringVar, &cfg.History.Mode, "history.mode", "history retention mode (full or archive, defaults to full)"),
		bindNodeFlag(flags, flags.BoolVar, &cfg.History.DisableLogs, "history.logs.disable", "disable and delete the log search index"),
		bindNodeFlag(flags, flags.Uint64Var, &cfg.History.Transactions, "history.transactions", "recent execution heights indexed by transaction hash (0 indexes all)"),
		bindNodeFlag(flags, flags.StringVar, &cfg.History.FinalityEvidence, "history.finality-evidence", "settlement tracker's authenticated checkpoint evidence directory"),
		bindNodeFlag(flags, flags.StringVar, &cfg.History.SettlementRoute, "history.settlement-route", "locally approved settlement route JSON"),
	}
	for _, window := range []struct {
		name, usage string
		value       **uint64
	}{
		{"history.signatures", "minimum local signature retention in consensus heights", &cfg.History.SignatureHistory},
		{"history.l1-witness", "recent consensus heights of native L1 History proofs to retain (0 disables automatic pruning)", &cfg.History.HistoryWitness},
		{"history.witness", "recent consensus heights of Witnesses (0 disables automatic pruning)", &cfg.History.Witness},
		{"history.cl-state", "recent consensus heights of state (0 retains all)", &cfg.History.CLState},
		{"history.state", "recent execution heights of state and proofs (0 retains all)", &cfg.History.State},
		{"history.logs", "recent execution heights covered by the log search index (0 indexes all)", &cfg.History.Logs},
	} {
		value := flags.Uint64(window.name, 0, window.usage)
		overrides = append(overrides, func() bool {
			if flags.Changed(window.name) {
				*window.value = value
				return true
			}
			return false
		})
	}
	return func() (string, *noderun.Config, error) {
		cfg = defaults
		provided := flags.Changed("config")
		if err := cfg.load(*dir, *configPath, provided, flags.Changed("datadir")); err != nil {
			return "", nil, err
		}
		for _, apply := range overrides {
			provided = apply() || provided
		}
		if !provided {
			return cfg.Dir, nil, nil
		}
		return cfg.Dir, &cfg.Config, nil
	}
}

// load overlays saved settings and an explicit configuration before CLI overrides.
func (cfg *nodeConfigFile) load(selectedDir, configPath string, hasConfig, hasDir bool) error {
	var data []byte
	if hasConfig {
		var err error
		data, err = os.ReadFile(configPath) // #nosec G304 -- explicit operator-selected node config.
		if err != nil {
			return err
		}
		if !hasDir {
			var location struct{ Dir string }
			if err := json.Unmarshal(data, &location); err != nil {
				return fmt.Errorf("read node config %q: %w", configPath, err)
			}
			selectedDir = location.Dir
		}
	}
	if err := checkNodeDir(selectedDir); err != nil {
		return err
	}
	saved, err := noderun.ReadObserverConfig(selectedDir)
	if err == nil {
		cfg.Config = saved
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if hasConfig {
		*cfg, err = noderun.DecodeConfig(data, *cfg)
		if err != nil {
			return fmt.Errorf("read node config %q: %w", configPath, err)
		}
	}
	cfg.Dir = selectedDir
	return nil
}

func bindNodeFlag[T any](flags *pflag.FlagSet, register func(*T, string, T, string), field *T, name, usage string) func() bool {
	var value T
	register(&value, name, *field, usage)
	return func() bool {
		if flags.Changed(name) {
			*field = value
			return true
		}
		return false
	}
}

func bindRPCList(flags *pflag.FlagSet, field *[]string, name, usage string) func() bool {
	value := flags.String(name, strings.Join(*field, ","), usage)
	return func() bool {
		if !flags.Changed(name) {
			return false
		}
		*field = []string{}
		for item := range strings.SplitSeq(*value, ",") {
			if item = strings.TrimSpace(item); item != "" {
				*field = append(*field, item)
			}
		}
		return true
	}
}

func configCheckCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "check", Short: "Validate standalone run inputs and print effective capabilities without starting a node", Args: cobra.NoArgs}
	read := nodeConfigFlags(cmd, nodeDirFlag(cmd.Flags()))
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		dir, cfg, err := read()
		if err != nil {
			return err
		}
		report, err := noderun.CheckObserver(dir, cfg)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
	}
	return cmd
}
