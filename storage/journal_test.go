package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMeasureCompactionThroughDirectoryLink(t *testing.T) {
	journal := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(journal, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "linked-journal")
	if err := os.Symlink(journal, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(journal, "data")
	if err := os.WriteFile(file, make([]byte, 20), 0600); err != nil {
		t.Fatal(err)
	}
	delta, err := MeasureCompaction(link, func() error { return os.Truncate(file, 9) })
	if err != nil || delta != -11 {
		t.Fatalf("compaction delta = %d, err = %v", delta, err)
	}
}
