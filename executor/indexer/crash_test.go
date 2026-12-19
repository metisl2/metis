package indexer

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"
)

func TestIndexWALCrash(t *testing.T) {
	f := indexCase(t)
	fs := vfs.NewCrashableMem()
	var armed atomic.Bool
	var before atomic.Pointer[vfs.MemFS]
	cut := errorfs.Wrap(fs, errorfs.InjectorFunc(func(op errorfs.Op) error {
		if (op.Kind == errorfs.OpFileSync || op.Kind == errorfs.OpFileSyncData) && strings.HasSuffix(op.Path, ".log") && armed.CompareAndSwap(true, false) {
			// Capture after WAL write but before its sync, losing every unsynced byte.
			before.Store(fs.CrashClone(vfs.CrashCloneCfg{}))
		}
		return nil
	}))
	db, err := pebble.Open("executor", &pebble.Options{FS: cut})
	if err != nil {
		t.Fatal(err)
	}
	x := &Index{db: db}
	defer func() { _ = x.Close() }()
	if err = x.save(f.base); err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	if err = x.apply(f.base, f.block(f.root), f.metisOutbox, nil); err != nil {
		t.Fatal(err)
	}
	if before.Load() == nil {
		t.Fatal("index commit did not sync the WAL")
	}
	for _, tc := range []struct {
		name      string
		disk      *vfs.MemFS
		committed bool
	}{
		{"before sync", before.Load(), false},
		{"after sync", fs.CrashClone(vfs.CrashCloneCfg{}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := pebble.Open("executor", &pebble.Options{FS: tc.disk})
			if err != nil {
				t.Fatal(err)
			}
			recovered := &Index{db: db}
			defer func() { _ = recovered.Close() }()
			p, err := recovered.cursor()
			if err != nil {
				t.Fatal(err)
			}
			_, envelopeErr := recovered.Envelope(f.id, 0)
			tile, tileErr := recovered.Tile(f.id, 0, 1, 0, 0)
			if tc.committed {
				if p.Head.H != 1 || p.Root.Root != f.root || envelopeErr != nil || tileErr != nil || !bytes.Equal(tile, f.leaf[:]) {
					t.Fatal("incomplete acknowledged block", p, envelopeErr, tileErr)
				}
			} else {
				if p != f.base || !errors.Is(envelopeErr, pebble.ErrNotFound) || !errors.Is(tileErr, pebble.ErrNotFound) {
					t.Fatal("unacknowledged partial block", p, envelopeErr, tileErr)
				}
				if err = recovered.apply(f.base, f.block(f.root), f.metisOutbox, nil); err != nil {
					t.Fatal("replay after power cut", err)
				}
			}
		})
	}
}

func TestIndexerProcessKill(t *testing.T) {
	f := indexCase(t)
	const env = "METIS_INDEX_KILL_TEST_DIR"
	if dir := os.Getenv(env); dir != "" {
		x, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err = x.save(f.base); err != nil {
			t.Fatal(err)
		}
		if err = x.apply(f.base, f.block(f.root), f.metisOutbox, nil); err != nil {
			t.Fatal(err)
		}
		// The parent kills the process after the commit returns, before Close.
		ready := os.NewFile(3, "ready")
		if _, err = ready.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
		select {}
	}
	dir := t.TempDir()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestIndexerProcessKill$")
	cmd.Env = append(os.Environ(), env+"="+dir)
	cmd.ExtraFiles = []*os.File{w}
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	var ready [1]byte
	if _, err = r.Read(ready[:]); err != nil {
		t.Fatal(err)
	}
	if err = cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err = cmd.Wait(); err == nil {
		t.Fatal("child unexpectedly stopped normally")
	}
	x, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	p, err := x.cursor()
	if err != nil || p.Root.Root != f.root {
		t.Fatal("committed head missing after kill", err)
	}
	if raw, err := x.Envelope(f.id, 0); err != nil || len(raw) == 0 {
		t.Fatal("missing committed envelope", err)
	}
}
