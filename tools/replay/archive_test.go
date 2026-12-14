package replay_test

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplayArchives(t *testing.T) {
	err := filepath.WalkDir("../../spec/testvectors", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(path, ".tar.gz") {
			t.Run(path, func(t *testing.T) {
				checkArchive(t, path)
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func checkArchive(t *testing.T, path string) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gz.Close() }()
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if err := checkEntry(header); err != nil {
			t.Fatalf("%s: %s: %v", path, header.Name, err)
		}
	}
}

func checkEntry(header *tar.Header) error {
	for component := range strings.SplitSeq(header.Name, "/") {
		if component == ".DS_Store" || strings.HasPrefix(component, "._") {
			return fmt.Errorf("unexpected macOS metadata file %q", component)
		}
	}
	for key := range header.PAXRecords {
		if strings.HasPrefix(key, "LIBARCHIVE.xattr.") || strings.HasPrefix(key, "SCHILY.xattr.") {
			return fmt.Errorf("unexpected extended attribute %q", key)
		}
	}
	return nil
}

func TestArchiveMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, key string
		wantErr   bool
	}{
		{"history/1.ssz", "mtime", false},
		{"history/._1.ssz", "", true},
		{"history/.DS_Store", "", true},
		{"1.ssz", "LIBARCHIVE.xattr.com.apple.provenance", true},
		{"1.ssz", "SCHILY.xattr.user.comment", true},
	} {
		header := &tar.Header{Name: tc.name, PAXRecords: map[string]string{tc.key: "1"}}
		if err := checkEntry(header); (err != nil) != tc.wantErr {
			t.Errorf("entry %q, key %q: got %v, want error %t", tc.name, tc.key, err, tc.wantErr)
		}
	}
}

func TestPackHistory(t *testing.T) {
	source := t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "history"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"head.json", ".DS_Store", "history/1.ssz", "history/._1.ssz"} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(t.TempDir(), "history.tar.gz")
	if out, err := exec.CommandContext(t.Context(), "bash", "pack.sh", source, archive).CombinedOutput(); err != nil {
		t.Fatalf("pack: %v: %s", err, out)
	}
	checkArchive(t, archive)
	for _, name := range []string{"head.json", "history/1.ssz"} {
		if out, err := exec.CommandContext(t.Context(), "tar", "-xOf", archive, name).CombinedOutput(); err != nil || string(out) != name {
			t.Errorf("extract %s: got %q, error %v", name, out, err)
		}
	}
}
