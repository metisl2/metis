package noderun

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testgenesis"
)

func TestMigrationNodeStartup(t *testing.T) {
	t.Chdir("..")
	img, network := testgenesis.Migrated(t)
	const artifacts = "../contracts/out"
	cfg := Config{Network: network, Artifacts: artifacts, Listen: "/ip4/127.0.0.1/udp/0/quic-v1", AdminPort: 24910}
	dir := t.TempDir()
	start := func() error {
		return RunObserver(t.Context(), dir, &cfg, telemetry.Config{})
	}
	if err := start(); err == nil || !strings.Contains(err.Error(), "install verified migration Genesis offline") {
		t.Fatalf("uninstalled network: %v", err)
	}
	if err := img.Install(dir); err != nil {
		t.Fatal(err)
	}
	o, err := PrepareObserver(dir, &cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	nodeChain, _, err := openNodeWithMaterials(t.Context(), dir, network, artifacts)
	if err != nil {
		t.Fatal(err)
	}
	node := nodeChain.node
	head := node.Head()
	if err := node.Close(); err != nil {
		t.Fatal(err)
	}
	if head.H != 0 || head.E != 41 {
		t.Fatalf("unexpected head %v", head)
	}
	if err := os.WriteFile(filepath.Join(network, "state-delta.json"), []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := start(); err == nil || !strings.Contains(err.Error(), "migration delta receipt differs") {
		t.Fatalf("corrupted receipt at startup: %v", err)
	}
}
