package testgenesis

import (
	"compress/gzip"
	"encoding/json"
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
)

func Migrated(t testing.TB) (*genesis.Image, string) {
	t.Helper()
	return MigrationFrom(t, "../spec/testvectors/migration/network")
}

func MigrationFrom(t testing.TB, vector string) (*genesis.Image, string) {
	t.Helper()
	network := t.TempDir()
	dest, err := os.OpenRoot(network)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dest.Close() }()
	for _, name := range []string{"manifest.json", "commitments.json", "state-delta.json", "source.l2state", "baseline.l2state", "authority.json", "evidence.json"} {
		src := vector
		if name == "authority.json" || name == "evidence.json" {
			src = "../spec/genesis"
		}
		b, err := fs.ReadFile(os.DirFS(src), name)
		if err != nil {
			t.Fatal(err)
		}
		if err = dest.WriteFile(name, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.DirFS(vector).Open("execution.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var target core.Genesis
	if err = json.NewDecoder(z).Decode(&target); err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(z.Close(), f.Close()); err != nil {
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
	if err := genesis.PublishMigration(network, published, "../contracts/out"); err != nil {
		t.Fatal(err)
	}
	network = published
	img, err := genesis.BuildApproved(network, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	return img, network
}
