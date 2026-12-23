package noderun

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/snapshot"
)

func TestMigrationNodeStartup(t *testing.T) {
	img, network := testgenesis.MigrationFrom(t, testRoot, "network")
	cfg := Config{Network: network, Artifacts: developmentArtifacts, Listen: "/ip4/127.0.0.1/udp/0/quic-v1", AdminPort: 24910}
	dir := t.TempDir()
	start := func() error {
		return RunObserver(t.Context(), dir, &cfg, telemetry.Config{})
	}
	if err := start(); err == nil || !strings.Contains(err.Error(), "install verified migration Genesis offline") {
		t.Fatalf("uninstalled network: %v", err)
	}
	t.Run("rejected snapshot", func(t *testing.T) {
		dir := t.TempDir()
		o, err := PrepareObserver(dir, &cfg, true)
		if err != nil {
			t.Fatal(err)
		}
		err = node.InstallSnapshot(dir, o.Image, &snapshot.Snapshot{}, snapshot.Trust{})
		if closeErr := o.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err == nil {
			t.Fatal("accepted a snapshot for a different network")
		}
		if report, err := CheckObserver(dir, nil); !errors.Is(err, errMigrationGenesis) || report != nil {
			t.Fatalf("offline check after failed import: %+v, %v", report, err)
		}
		if err := RunObserver(t.Context(), dir, nil, telemetry.Config{}); !errors.Is(err, errMigrationGenesis) {
			t.Fatalf("startup after failed import: %v", err)
		}
	})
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
	if _, err := CheckObserver(dir, nil); err != nil {
		t.Fatalf("installed migration: %v", err)
	}
	nodeChain, _, err := openNodeWithMaterials(t.Context(), dir, network, developmentArtifacts)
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
