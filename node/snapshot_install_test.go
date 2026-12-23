package node

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotInterruptedJournalWrite(t *testing.T) {
	dir := t.TempDir()
	pending := filepath.Join(dir, snapshotInstallDir)
	if err := os.Mkdir(pending, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pending, "job.tmp"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := CheckPendingSnapshot(dir, nil); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("accepted unfinished snapshot journal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(pending, "job.tmp")); err != nil {
		t.Fatal("offline check changed pending installation", err)
	}
	if err := ResumeSnapshot(dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pending); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete staging directory survived startup: %v", err)
	}
}
