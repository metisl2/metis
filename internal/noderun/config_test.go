package noderun

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHistoryRetentionMode(t *testing.T) {
	zero := uint64(0)
	for _, tc := range []struct {
		name          string
		history       HistoryConfig
		mode          string
		witness, logs uint64
	}{
		{"member default", HistoryConfig{}, "archive", 0, 0},
		{"explicit archive", HistoryConfig{Mode: "archive"}, "archive", 0, 0},
		{"full defaults", HistoryConfig{Mode: "full"}, "full", 1024, 65536},
		{"full with explicit zero", HistoryConfig{Mode: "full", Witness: &zero, HistoryWitness: &zero, Logs: &zero}, "full", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{History: tc.history}
			got, err := cfg.retention()
			if err != nil || got.Mode != tc.mode || got.SignatureHistory != 1024 || got.HistoryWitness != 0 || got.Witness != tc.witness || got.Logs != tc.logs {
				t.Fatalf("retention=%+v, want %s with %d Witness heights and %d log heights: %v",
					got, tc.mode, tc.witness, tc.logs, err)
			}
		})
	}
}

func TestMemberHistoryWitness(t *testing.T) {
	for _, role := range []Role{ValidatorRole, SequencerRole, GatewayRole} {
		w, sig, witness := uint64(3), uint64(2), uint64(4)
		cfg := MemberConfig{Role: role, History: HistoryConfig{Mode: HistoryFull, HistoryWitness: &w, SignatureHistory: &sig, Witness: &witness}}
		for _, window := range []uint64{3, 10, 1, 0} {
			w = window
			got, err := cfg.retention()
			if err != nil || got.HistoryWitness != window || got.SignatureHistory != 2 || got.Witness != 4 {
				t.Fatalf("%s independent retention %+v: %v", role, got, err)
			}
		}
		cfg.History = HistoryConfig{HistoryWitness: &w}
		if got, err := cfg.retention(); err != nil || got.Mode != HistoryArchive || got.HistoryWitness != 0 {
			t.Fatalf("Archive %s: %+v, %v", role, got, err)
		}
		w = 1
		if _, err := cfg.retention(); err == nil {
			t.Fatalf("Archive %s accepted History reclamation", role)
		}
	}
}

func TestGatewayFullRetention(t *testing.T) {
	for _, public := range []bool{false, true} {
		cfg := MemberConfig{Role: GatewayRole, Public: public, History: HistoryConfig{Mode: HistoryFull}}
		got, err := cfg.retention()
		if err != nil || got.Mode != HistoryFull || got.Witness != 1024 || got.CLState != 2048 || got.State != 1024 {
			t.Fatalf("public=%t retention=%+v, error %v", public, got, err)
		}
	}
}

func TestSigningMemberFullRetention(t *testing.T) {
	zero, one := uint64(0), uint64(1)
	for _, role := range []Role{ValidatorRole, SequencerRole} {
		for _, tc := range []struct {
			name    string
			history HistoryConfig
			witness uint64
			reject  bool
		}{
			{name: "defaults", history: HistoryConfig{Mode: HistoryFull}, witness: 1024},
			{name: "bounded witness", history: HistoryConfig{Mode: HistoryFull, Witness: &one}, witness: 1},
			{name: "no eviction", history: HistoryConfig{Mode: HistoryFull, Witness: &zero, CLState: &zero, State: &zero}},
			{name: "state rotation", history: HistoryConfig{Mode: HistoryFull, CLState: &one, State: &one}, reject: true},
		} {
			t.Run(string(role)+"/"+tc.name, func(t *testing.T) {
				cfg := MemberConfig{History: tc.history, Role: role}
				got, err := cfg.retention()
				if tc.reject {
					if err == nil || !strings.Contains(err.Error(), "complete CL/EL state retention") {
						t.Fatalf("state rotation accepted for signer: %v", err)
					}
					return
				}
				if err != nil || got.Mode != HistoryFull || got.Witness != tc.witness || got.CLState != 0 || got.State != 0 {
					t.Fatalf("invalid signing retention: %+v, %v", got, err)
				}
			})
		}
	}
}

func TestOperatorL1Policy(t *testing.T) {
	const defaultRetention = 336 * time.Hour
	for _, tc := range []struct {
		name                string
		role                Role
		config              OperatorConfig
		maturity, retention time.Duration
		wantError           string
	}{
		{name: "validator defaults", role: ValidatorRole, maturity: 60 * time.Second, retention: defaultRetention},
		{name: "sequencer defaults", role: SequencerRole, maturity: 60 * time.Second, retention: defaultRetention},
		{name: "CI duration", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "10s"}, maturity: 10 * time.Second, retention: defaultRetention},
		{name: "retention follows local maturity", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "10s", L1HistoryRetention: "11s"}, maturity: 10 * time.Second, retention: 11 * time.Second},
		{name: "disabled retention", role: ValidatorRole, config: OperatorConfig{L1HistoryRetention: "0"}, maturity: 60 * time.Second},
		{name: "invalid duration", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "ten"}, wantError: "L1AnchorMaturity must be a positive duration"},
		{name: "zero duration", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "0s"}, wantError: "L1AnchorMaturity must be a positive duration"},
		{name: "negative duration", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "-10s"}, wantError: "L1AnchorMaturity must be a positive duration"},
		{name: "validator setting on sequencer", role: SequencerRole, config: OperatorConfig{L1AnchorMaturity: "10s"}, wantError: "only supported on the Validator"},
		{name: "retention equals maturity", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "10s", L1HistoryRetention: "10s"}, wantError: "greater than 10s"},
		{name: "maturity beyond default retention", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "400h"}, wantError: "greater than 400h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			maturity, retention, err := tc.config.l1Policy(tc.role)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected %q, got %v", tc.wantError, err)
				}
				return
			}
			if err != nil || maturity != tc.maturity || retention != tc.retention {
				t.Fatalf("maturity=%s retention=%s err=%v, want %s and %s", maturity, retention, err, tc.maturity, tc.retention)
			}
		})
	}
}

func TestRuntimeCapabilities(t *testing.T) {
	base := Config{Network: "network", Artifacts: "artifacts", AdminPort: 12345, RPC: DefaultRPCConfig(), History: HistoryConfig{Mode: HistoryFull}}
	base.RPC.HTTP = true
	base.RPC.HTTPAddr = "127.0.0.1"
	var gateways []string
	for range 2 {
		id, err := EnsurePeerIdentity(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		gateways = append(gateways, "/ip4/127.0.0.1/udp/1234/quic-v1/p2p/"+id.String())
	}
	for _, tc := range []struct {
		role                           Role
		public, mesh, rpc, key, signer bool
		mode                           string
	}{
		{ObserverRole, true, true, true, true, false, "public"},
		{GatewayRole, false, false, true, true, false, "publication"},
		{GatewayRole, true, true, true, false, false, "public"},
		{ValidatorRole, true, false, false, false, true, "gateways"},
		{ValidatorRole, false, false, false, false, true, "gateways"},
		{SequencerRole, true, false, true, true, true, "gateways"},
		{SequencerRole, false, false, true, true, true, "gateways"},
	} {
		c := MemberConfig{Config: base, Role: tc.role, Public: tc.public}
		if tc.signer {
			c.Gateways = gateways
			if !c.Public {
				c.Gateways = gateways[:1]
			}
			if c.Role == SequencerRole {
				c.OperatorIndex = new(uint64)
			}
		} else {
			c.Listen = "/ip4/127.0.0.1/udp/0/quic-v1"
		}
		r, err := resolveRuntime(c)
		if err != nil {
			t.Fatal(tc, err)
		}
		if r.exchange.mesh != tc.mesh || r.rpc != tc.rpc || r.keyReveal != tc.key || r.signer != tc.signer || r.syncMode() != tc.mode || (r.retention.State == 0) != tc.signer || r.exchange.publishAuctions != (tc.public && tc.role == ValidatorRole) {
			t.Fatalf("unexpected capabilities for %+v", tc)
		}
		if tc.signer && c.Public {
			c.Gateways = []string{gateways[0], gateways[0]}
			if _, err := resolveRuntime(c); err == nil {
				t.Fatal("duplicate Gateway accepted as two independent paths")
			}
		}
		if tc.role == ObserverRole {
			c.Seeds = []string{gateways[0], gateways[0][strings.Index(gateways[0], "/p2p/"):]}
			if _, err := resolveRuntime(c); err == nil {
				t.Fatal("valid seed masked a second entry missing its transport")
			}
		}
		if tc.role == GatewayRole && !c.Public {
			c.Seeds = gateways[:1]
			if r, err := resolveRuntime(c); err != nil || r.syncMode() != "dedicated" {
				t.Fatal("private pull", err)
			}
			c.RPC.HTTPAddr = "0.0.0.0"
			if _, err := resolveRuntime(c); err == nil {
				t.Fatal("private Gateway exposed public HTTP")
			}
		}
	}
}

func TestOpenArchivePeersConfig(t *testing.T) {
	dir := t.TempDir()
	if _, err := EnsurePeerIdentity(dir); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, config, cause string }{
		{"hidden validator", `{"Role":"validator","Public":true,"Gateways":["relay"]}`, "hidden signing nodes"},
		{"hidden sequencer", `{"Role":"sequencer","Public":true,"Index":1,"Gateways":["relay"]}`, "hidden signing nodes"},
		{"misspelled field", `{"Role":"gateway","Publci":true}`, `unknown field "Publci"`},
		{"unknown role", `{"Role":"custom"}`, `unknown node role "custom"`},
		{"standalone", `{"Dir":"observer","Archives":[],"Seeds":[]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "network.json")
			if err := os.WriteFile(config, []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			readers, closePeers, err := OpenArchivePeers(t.Context(), nil, dir, config, "")
			if err == nil || readers != nil || closePeers != nil {
				t.Fatalf("unexpected Archive connections, error %v", err)
			}
			if tc.cause == "" {
				// A standalone file passes configuration and role validation;
				// this fixture deliberately has no Archive pair to connect to.
				if !errors.Is(err, errPruneArchives) {
					t.Fatal(err)
				}
			} else if !strings.Contains(err.Error(), tc.cause) {
				t.Fatal(err)
			}
		})
	}
}
