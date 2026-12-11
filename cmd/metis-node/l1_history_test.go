package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/storage"
)

func TestHistoryArchiveRejectsDifferentNodeGenesis(t *testing.T) {
	t.Chdir("../..")
	dir := filepath.Join(t.TempDir(), "cl")
	db, err := pebble.New(dir, 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte(storage.GenesisCommitmentsKey), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := nodeCommand()
	cmd.SetArgs([]string{"history", "l1", "verify", "--network", "spec/genesis", "--l1-history-dir", dir})
	if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "CL genesis commitments differ") {
		t.Fatalf("wrong network database was not rejected at its Genesis binding: %v", err)
	}
}
