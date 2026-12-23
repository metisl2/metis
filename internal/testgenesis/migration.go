package testgenesis

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
)

func Migrated(t testing.TB) (*genesis.Image, string) {
	t.Helper()
	return MigrationFrom(t, "..", "network")
}

func MigrationFrom(t testing.TB, root, variant string) (*genesis.Image, string) {
	t.Helper()
	vector := filepath.Join(root, "spec/testvectors/migration", variant)
	artifacts := filepath.Join(root, "contracts/out")
	network := t.TempDir()
	dest, err := os.OpenRoot(network)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dest.Close() }()
	for _, name := range []string{"manifest.json", "commitments.json", "state-delta.json", "source.l2state", "baseline.l2state", "authority.json", "evidence.json"} {
		src := vector
		if name == "authority.json" || name == "evidence.json" {
			src = filepath.Join(root, "spec/genesis")
		}
		b, err := fs.ReadFile(os.DirFS(src), name)
		if err != nil {
			t.Fatal(err)
		}
		if err = dest.WriteFile(name, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	target, err := jsonfile.Read[core.Genesis](filepath.Join(vector, "execution.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Use geth's ordinary Genesis writer as an independent offline MPT producer.
	target.Number = 0
	kv, err := pebble.New(filepath.Join(network, "target-state"), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	db := rawdb.NewDatabase(kv)
	td := triedb.NewDatabase(db, triedb.HashDefaults)
	if _, err = target.Commit(db, td, nil); err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(td.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}
	published := filepath.Join(t.TempDir(), "network")
	if err := genesis.PublishMigration(network, published, artifacts); err != nil {
		t.Fatal(err)
	}
	network = published
	img, err := genesis.BuildApproved(network, artifacts)
	if err != nil {
		t.Fatal(err)
	}
	return img, network
}
