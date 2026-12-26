package main

import (
	"io"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestReplayHistoryFlags(t *testing.T) {
	commonArgs := []string{"--network", "network", "--route", "route", "--accepted-id", common.Hash{1}.Hex(), "--through", "0", "--l1-references", "references"}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"finalized without supplement", []string{"finalized", "--l1-evidence", "proofs", "--datadir", "offline"}, "positive consensus height"},
		{"empty explicit supplement", []string{"finalized", "--l1-evidence", "proofs", "--datadir", "offline", "--history="}, "nonempty --history"},
		{"finalized without evidence", []string{"finalized", "--history", "history", "--datadir", "offline"}, "required flag(s) \"l1-evidence\""},
		{"safe without witness directory", []string{"safe"}, "required flag(s) \"history\""},
		{"mutually exclusive seeds", []string{"finalized", "--l1-evidence", "proofs", "--datadir", "offline", "--resume", "--snapshot-datadir", "snapshot"}, "none of the others can be"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := replayCommand()
			cmd.SetErr(io.Discard)
			cmd.SetOut(io.Discard)
			cmd.SetArgs(append(tc.args, commonArgs...))
			if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}
