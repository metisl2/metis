package indexer

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"golang.org/x/sys/unix"
)

// The gate mounts a dedicated bounded filesystem; the repository stays read-only.
func TestPressureRecovery(t *testing.T) {
	if os.Getenv("METIS_INDEX_PRESSURE") != "1" {
		t.Skip("requires a dedicated bounded tmpfs")
	}
	const mount = "/pressure"
	var fs unix.Statfs_t
	if err := unix.Statfs(mount, &fs); err != nil || fs.Type != unix.TMPFS_MAGIC || fs.Blocks > (32<<20)/uint64(fs.Bsize) {
		t.Fatal("expected dedicated tmpfs up to 32 MiB", err)
	}
	f := indexCase(t)
	dir := filepath.Join(mount, "index")
	if os.Getenv("METIS_INDEX_PRESSURE_WRITER") == "1" {
		x, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err = x.apply(f.base, f.block(f.root), f.metisOutbox, nil); err != nil {
			t.Fatal(err)
		}
		if err = x.db.Flush(); err != nil {
			t.Fatal(err)
		}
		if err = x.Close(); err != nil {
			t.Fatal(err)
		}
		return
	}
	x, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = x.save(f.base); err != nil {
		t.Fatal(err)
	}
	if err = x.db.Flush(); err != nil {
		t.Fatal(err)
	}
	if err = x.Close(); err != nil {
		t.Fatal(err)
	}
	fill := filepath.Join(mount, "occupied")
	file, err := os.Create(fill)
	if err != nil {
		t.Fatal(err)
	}
	block := make([]byte, 64<<10)
	for err == nil {
		_, err = file.Write(block)
	}
	closeErr := file.Close()
	if !errors.Is(err, unix.ENOSPC) || closeErr != nil {
		t.Fatal("expected filesystem full", err, closeErr)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPressureRecovery$")
	cmd.Env = append(os.Environ(), "METIS_INDEX_PRESSURE_WRITER=1")
	out, writeErr := cmd.CombinedOutput()
	if writeErr == nil || !bytes.Contains(out, []byte("no space left on device")) {
		t.Fatalf("writer did not report ENOSPC: %v %s", writeErr, out)
	}
	if err = os.Remove(fill); err != nil {
		t.Fatal(err)
	}
	x, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	p, err := x.cursor()
	if err != nil {
		t.Fatal(err)
	}
	if p == f.base {
		if _, err = x.Envelope(f.id, 0); !errors.Is(err, pebble.ErrNotFound) {
			t.Fatal("partial envelope", err)
		}
		if err = x.apply(p, f.block(f.root), f.metisOutbox, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err = x.db.Flush(); err != nil {
		t.Fatal(err)
	}
	if err = x.db.Compact(t.Context(), []byte("m2e/"), []byte("u"), false); err != nil {
		t.Fatal(err)
	}
	p, err = x.cursor()
	if err != nil || p.Head.H != 1 || p.Root.Root != f.root {
		t.Fatal("wrong compacted cursor", p, err)
	}
	raw, err := x.Envelope(f.id, 0)
	if err != nil || len(raw) == 0 {
		t.Fatal("missing restored envelope", err)
	}
	tile, err := x.Tile(f.id, 0, 1, 0, 0)
	if err != nil || !bytes.Equal(tile, f.leaf[:]) {
		t.Fatal("missing restored tile", err)
	}
}
