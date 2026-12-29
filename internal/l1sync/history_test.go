package l1sync

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
)

// Rust consumes the exact Authority files produced by the offline history
// exporter. The rolling archive also compares these bytes when reopened.
func TestAuthorityExport(t *testing.T) {
	const source = "../../spec/genesis"
	const vectors = "../../spec/testvectors/l1-authority/"
	roots, err := jsonfile.Read[map[string]common.Hash](vectors + "roots.json")
	if err != nil {
		t.Fatal(err)
	}
	dev, err := jsonfile.Read[l1source.Authority](source + "/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := jsonfile.Read[l1source.Evidence](source + "/evidence.json")
	if err != nil {
		t.Fatal(err)
	}
	hoodi, err := jsonfile.Read[struct {
		Authority l1source.Authority
		l1source.Evidence
	}]("../../spec/testvectors/hoodi-boundary.json")
	if err != nil {
		t.Fatal(err)
	}
	hoodi.ExecutionGenesis, err = jsonfile.Read[*types.Header]("../../spec/testvectors/hoodi-genesis.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		auth l1source.Authority
		base l1source.Evidence
	}{
		{"development", dev, evidence},
		{"hoodi", hoodi.Authority, hoodi.Evidence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := memorydb.New()
			archive := l1source.NewArchive(db, tc.auth)
			if err := archive.Seed(tc.base, time.Unix(1, 0)); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(t.TempDir(), "history")
			if err := ExportHistory(t.Context(), io.Discard, archive, tc.auth, dir, 0); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "authority.json")
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(vectors + tc.name + ".json")
			if err != nil || !bytes.Equal(raw, want) {
				t.Fatalf("exported Authority differs from Rust fixture: %v", err)
			}
			reloaded, err := jsonfile.Read[l1source.Authority](file)
			if err != nil {
				t.Fatal(err)
			}
			imported := memorydb.New()
			if err := ImportHistory(t.Context(), l1source.NewArchive(imported, reloaded), dir, true, nil); err != nil {
				t.Fatalf("reimport exported evidence: %v", err)
			}
			checkTip := func(name string, store *memorydb.Database) {
				t.Helper()
				tip, ok, err := l1source.NewArchive(store, reloaded).Tip()
				if err != nil || !ok || tip.Execution != tc.base.Header.Hash() {
					t.Fatalf("reopen %s archive: found=%t tip=%+v err=%v", name, ok, tip, err)
				}
				root, err := genesis.AnchorRoot(tip, reloaded)
				if err != nil || root != roots[tc.name] {
					t.Fatalf("%s Anchor root %s, want %s: %v", name, root, roots[tc.name], err)
				}
			}
			checkTip("source", db)
			checkTip("imported", imported)
			if tc.name == "development" {
				for _, name := range []string{"manifest.json", "execution.l2state", "commitments.json"} {
					data, err := os.ReadFile(filepath.Join(source, name))
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := genesis.BuildInstalled(dir, "../../contracts/out"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
