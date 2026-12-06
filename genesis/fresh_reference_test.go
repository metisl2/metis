package genesis

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/metisl2/metis/internal/jsonfile"
)

// The fixtures pin the complete execution dump and both genesis commitments.
func TestFreshGenesisReference(t *testing.T) {
	reference, err := jsonfile.Read[map[string]struct {
		ManifestOverrides Manifest
		Commitments       Commitments
		DumpSHA256        string
	}]("../spec/testvectors/fresh-genesis-reference.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"upgrades", "bridge", "nonzero"} {
		t.Run(name, func(t *testing.T) {
			want := reference[name]
			manifest := writeManifest(t, func(m *Manifest) {
				m.HubUpgrades = want.ManifestOverrides.HubUpgrades
				m.GenericBridge = want.ManifestOverrides.GenericBridge
				m.ExecutionGenesisHeight = want.ManifestOverrides.ExecutionGenesisHeight
			})
			dir := freshNetwork(t, manifest)
			img, err := Generate(dir, "../contracts/out")
			if err != nil {
				t.Fatal(err)
			}
			if img.Commitments != want.Commitments {
				t.Fatalf("commitments = %+v, want %+v", img.Commitments, want.Commitments)
			}
			data, err := os.ReadFile(filepath.Join(dir, executionDump))
			if err != nil {
				t.Fatal(err)
			}
			if digest := fmt.Sprintf("%x", sha256.Sum256(data)); digest != want.DumpSHA256 {
				t.Fatalf("state dump SHA-256 = %s, want %s", digest, want.DumpSHA256)
			}
		})
	}
}
