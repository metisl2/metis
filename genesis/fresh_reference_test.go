package genesis

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/metisl2/metis/internal/jsonfile"
)

// The fixtures pin the complete execution dump and both genesis commitments.
func TestFreshGenesisReference(t *testing.T) {
	const path = "../spec/testvectors/fresh-genesis-reference.json"
	refresh := os.Getenv("METIS_REFRESH_FRESH_GENESIS_REFERENCE") == "1"
	reference, err := jsonfile.Read[map[string]struct {
		ManifestOverrides json.RawMessage
		Commitments       Commitments
		DumpSHA256        string
	}](path)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"upgrades", "bridge", "nonzero"} {
		t.Run(name, func(t *testing.T) {
			want := reference[name]
			var overrides Manifest
			if err := json.Unmarshal(want.ManifestOverrides, &overrides); err != nil {
				t.Fatal(err)
			}
			manifest := writeManifest(t, func(m *Manifest) {
				m.HubUpgrades = overrides.HubUpgrades
				m.GenericBridge = overrides.GenericBridge
				m.ExecutionGenesisHeight = overrides.ExecutionGenesisHeight
			})
			dir := freshNetwork(t, manifest)
			img, err := Generate(dir, "../contracts/out")
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, executionDump))
			if err != nil {
				t.Fatal(err)
			}
			digest := fmt.Sprintf("%x", sha256.Sum256(data))
			if refresh {
				want.Commitments, want.DumpSHA256 = img.Commitments, digest
				reference[name] = want
			}
			if img.Commitments != want.Commitments {
				t.Fatalf("commitments = %+v, want %+v", img.Commitments, want.Commitments)
			}
			if digest != want.DumpSHA256 {
				t.Fatalf("state dump SHA-256 = %s, want %s", digest, want.DumpSHA256)
			}
		})
	}
	if refresh && !t.Failed() {
		raw, err := json.MarshalIndent(reference, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0644); err != nil {
			t.Fatal(err)
		}
	}
}
