package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPruneRejectsInvalidBoundsBeforeContactingNode(t *testing.T) {
	for _, args := range [][]string{nil, {"--from", "1"}, {"--to", "1"}, {"--from", "2", "--to", "1"}} {
		cmd := nodeCommand()
		cmd.SetArgs(append([]string{"history", "prune-witnesses", "--datadir", filepath.Join(t.TempDir(), "absent")}, args...))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "from") && !strings.Contains(err.Error(), "to") {
			t.Fatalf("prune %v: %v", args, err)
		}
	}
}

func TestCommandGroupsRequireOperation(t *testing.T) {
	for _, group := range []string{"genesis", "history", "snapshot", "key-reveal"} {
		for _, tc := range []struct {
			args []string
			want string
		}{
			{nil, "a subcommand is required"},
			{[]string{"missing"}, "unknown command"},
		} {
			cmd := nodeCommand()
			cmd.SetArgs(append([]string{group}, tc.args...))
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s %v: expected %q, got %v", group, tc.args, tc.want, err)
			}
		}
	}
}

func TestKeyRevealCLI(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		method string
		params []string
	}{
		{[]string{"quote"}, "metis_getKeyRevealQuote", nil},
		{[]string{"fee", "--sequence", "17", "--height", "0"}, "metis_getKeyRevealFee", []string{"0x11", "0x0"}},
		{[]string{"admission", "--applicant", "0x000000000000000000000000000000000000000a"}, "metis_getKeyRevealAdmission", []string{"0x000000000000000000000000000000000000000a"}},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			client := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					ID     json.RawMessage
					Method string
					Params []string
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				if request.Method != tc.method || !slices.Equal(request.Params, tc.params) {
					t.Errorf("got %q %q, want %q %q", request.Method, request.Params, tc.method, tc.params)
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]string{"tipWei": "0x123"}}); err != nil {
					t.Error(err)
				}
			}))
			defer client.Close()
			var out bytes.Buffer
			cmd := nodeCommand()
			cmd.SetOut(&out)
			cmd.SetArgs(append(append([]string{"key-reveal"}, tc.args...), "--rpc", client.URL))
			if err := cmd.Execute(); err != nil || out.String() != "{\"tipWei\":\"0x123\"}\n" {
				t.Fatalf("result %q, err %v", out.String(), err)
			}
		})
	}
}

func TestHistoryModeCLI(t *testing.T) {
	for _, tc := range []struct {
		name, mode, savedMode string
		extra                 []string
		want                  string
	}{
		{name: "full defaults", savedMode: "full"},
		{name: "archive log window", mode: "archive", savedMode: "archive", extra: []string{"--history.logs", "50"}},
		{name: "archive mode", mode: "archive", savedMode: "archive"},
		{name: "unsupported", mode: "invalid", want: "history.mode must be full or archive"},
		{name: "role selector removed", extra: []string{"--role", "archive"}, want: "unknown flag: --role"},
		{name: "archive mode preserves witnesses", mode: "archive", extra: []string{"--history.witness", "1"}, want: "requires full Witness and state retention"},
		{name: "execution scheme selector removed", extra: []string{"--state.scheme", "hash"}, want: "unknown flag: --state.scheme"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "node")
			args := []string{"run", "--datadir", dir, "--listen", "/ip4/127.0.0.1/udp/0/quic-v1", "--network", "../../spec/genesis"}
			if tc.mode != "" {
				args = append(args, "--history.mode", tc.mode)
			}
			cmd := prepareConfigCommand()
			cmd.SetArgs(append(args, tc.extra...))
			err := cmd.Execute()
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("expected %q, got %v", tc.want, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "network.json"))
			if err != nil {
				t.Fatal(err)
			}
			var cfg struct {
				History struct {
					Mode string
					Logs *uint64
				}
			}
			if err := json.Unmarshal(raw, &cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.History.Mode != tc.savedMode {
				t.Fatalf("saved history mode %q, want %q", cfg.History.Mode, tc.savedMode)
			}
			if tc.name == "archive log window" && (cfg.History.Logs == nil || *cfg.History.Logs != 50) {
				t.Fatal("lost archive log index override")
			}
		})
	}
}

func TestNestedGenesisInitRemoved(t *testing.T) {
	cmd := nodeCommand()
	cmd.SetArgs([]string{"genesis", "init"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("expected removed command error, got %v", err)
	}
}
