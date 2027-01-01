package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestOfflineExportRequiresPairedFlags(t *testing.T) {
	id := common.Hash{1}.Hex()
	for _, tc := range []struct {
		name    string
		flags   []string
		missing string
	}{
		{"missing evidence", []string{"--accepted-id", id}, "l1-evidence"},
		{"missing target", []string{"--l1-evidence", "archive"}, "accepted-id"},
		{"empty evidence", []string{"--l1-evidence=", "--accepted-id", id}, "nonempty"},
		{"zero target", []string{"--l1-evidence", "archive", "--accepted-id", common.Hash{}.Hex()}, "nonempty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out.blobs")
			cmd := daCommand()
			cmd.SilenceUsage = true // Match cli.Execute so stdout contains only exported data.
			var summary bytes.Buffer
			cmd.SetOut(&summary)
			args := []string{"inputs", "export", id, "--network", "network", "--archive", "archive", "--route", "route", "--datadir", "node", "--blobs", out}
			cmd.SetArgs(append(args, tc.flags...))
			err := cmd.ExecuteContext(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.missing) || summary.Len() != 0 {
				t.Fatal("unexpected offline request result", summary.String(), err)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatal("output created before validation", err)
			}
		})
	}
}
