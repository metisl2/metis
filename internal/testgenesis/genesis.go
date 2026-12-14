package testgenesis

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/ethereum/go-ethereum/triedb/pathdb"

	"github.com/metisl2/metis/genesis"
)

func Approved(t testing.TB) *genesis.Image {
	t.Helper()
	sourceDir := os.Getenv("METIS_GENESIS_SOURCE_DIR")
	if sourceDir == "" {
		sourceDir = "../spec/genesis"
	}
	return ApprovedFrom(t, sourceDir)
}

func ApprovedFrom(t testing.TB, sourceDir string) *genesis.Image {
	t.Helper()
	i, err := genesis.BuildApproved(sourceDir, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	return i
}

// FreshPackage prepares a new manifest and then reopens its approved package
// with compiler artifacts unavailable to the consumer.
func FreshPackage(t testing.TB, manifest string) *genesis.Image {
	t.Helper()
	return FreshPackageFrom(t, manifest, "../spec/genesis", "../contracts/out")
}

// FreshPackageFrom uses the authority and evidence from an explicit network directory.
func FreshPackageFrom(t testing.TB, manifest, network, artifacts string) *genesis.Image {
	t.Helper()
	dir := filepath.Dir(manifest)
	dest, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dest.Close() }()
	for _, name := range []string{"authority.json", "evidence.json"} {
		data, err := fs.ReadFile(os.DirFS(network), name)
		if err != nil {
			t.Fatal(err)
		}
		if err := dest.WriteFile(name, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	candidate, err := genesis.Generate(dir, artifacts)
	if err != nil {
		t.Fatal(err)
	}
	commitments, err := json.Marshal(candidate.Commitments)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "commitments.json"), commitments, 0600); err != nil {
		t.Fatal(err)
	}
	img, err := genesis.BuildApproved(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// InstallGeth seeds a reference geth chain from the same verified statefile.
func InstallGeth(t testing.TB, image *genesis.Image, db ethdb.Database) {
	t.Helper()
	td := triedb.NewDatabase(db, &triedb.Config{PathDB: pathdb.Defaults})
	if err := errors.Join(image.InstallFreshExecution(db, td), td.Close()); err != nil {
		t.Fatal(err)
	}
}
