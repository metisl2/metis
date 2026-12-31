package noderun

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
)

// metis_getReplayConfig serves the startup network files verbatim.
func TestReadReplayConfig(t *testing.T) {
	dir := t.TempDir()
	files := map[string][]byte{
		"manifest.json":    []byte("{\n  \"ChainID\": 1\n}\n"),
		"authority.json":   []byte("{ \"a\" : 1 }"),
		"evidence.json":    []byte("{\"e\":[]}\n"),
		"commitments.json": []byte(`{"GenesisBlockID": "0x0101010101010101010101010101010101010101010101010101010101010101"}`),
	}

	for name, raw := range files {
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	img := &genesis.Image{Commitments: genesis.Commitments{GenesisBlockID: common.Hash(bytes.Repeat([]byte{1}, 32))}}
	c, err := readReplayConfig(dir, img)
	if err != nil {
		t.Fatal(err)
	}

	for name, got := range map[string][]byte{
		"manifest.json": c.Manifest, "authority.json": c.Authority,
		"evidence.json": c.Evidence, "commitments.json": c.Commitments,
	} {
		if !bytes.Equal(got, files[name]) {
			t.Fatalf("%s not kept verbatim", name)
		}
	}

	if _, err := readReplayConfig(dir, &genesis.Image{}); err == nil {
		t.Fatal("accepted commitments of another image")
	}
	if err := os.Remove(filepath.Join(dir, "evidence.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := readReplayConfig(dir, img); err == nil {
		t.Fatal("accepted a missing network file")
	}
}
