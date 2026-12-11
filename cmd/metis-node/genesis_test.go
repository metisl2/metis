package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWrongExpectedIdentityLeavesDatadirEmpty(t *testing.T) {
	dir := t.TempDir()
	network := t.TempDir()
	if err := os.CopyFS(network, os.DirFS("../../spec/genesis")); err != nil {
		t.Fatal(err)
	}
	expected := filepath.Join(network, "commitments.json")
	if err := os.WriteFile(expected, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := nodeCommand()
	cmd.SetArgs([]string{"init", "--network", network, "--artifacts", "../../contracts/out", "--datadir", dir})
	err := cmd.Execute()
	if err == nil || err.Error() != "expected genesis commitments differ" {
		t.Fatalf("unexpected validation: %v", err)
	}
	if _, err = os.Stat(filepath.Join(dir, "genesis")); !os.IsNotExist(err) {
		t.Fatal("unapproved genesis installed")
	}
}

func TestDatadirRequiredBeforeGenesisReads(t *testing.T) {
	for _, op := range [][]string{{"init"}, {"db", "verify"}} {
		cmd := nodeCommand()
		cmd.SetArgs(append(slices.Clone(op), "--network", "missing"))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), `"datadir" not set`) {
			t.Fatalf("%s: %v", op, err)
		}
	}
}
