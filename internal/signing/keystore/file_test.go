//go:build linux || darwin

package keystore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestKeystoreFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.json")
	key, err := GenerateKey(MLDSA65)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- Save(path, key, []byte("old"), LightKDFParams()) }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, os.ErrExist) {
		t.Fatalf("expected one atomic creation: %v %v", first, second)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("wrong file mode", err)
	}
	prior, err := Load(path, []byte("old"))
	if err != nil {
		t.Fatal(err)
	}
	if err := Replace(path, prior, []byte("new"), LightKDFParams()); err != nil {
		t.Fatal(err)
	}
	after, err := Load(path, []byte("new"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := Identify(after.Public())
	expected, expectedErr := Identify(key.Public())
	if err != nil || expectedErr != nil || id != expected {
		t.Fatalf("replacement changed identity: %v %v", err, expectedErr)
	}
	if _, err := Load(path, []byte("old")); !errors.Is(err, ErrDecrypt) {
		t.Fatal("old password still authenticated", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := Save(link, key, nil, LightKDFParams()); !errors.Is(err, os.ErrExist) {
		t.Fatal("Save replaced a link", err)
	}
	if err := Replace(link, key, nil, LightKDFParams()); !errors.Is(err, ErrInvalidFormat) {
		t.Fatal("Replace accepted a link", err)
	}
	if err := Replace(filepath.Join(dir, "absent"), key, nil, LightKDFParams()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("Replace created an absent target", err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large")
	if err := os.WriteFile(large, make([]byte, maxFileBytes+1), 0600); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{link, fifo, dir, large} {
		if _, err := Load(invalid, nil); !errors.Is(err, ErrInvalidFormat) {
			t.Fatalf("accepted %s: %v", filepath.Base(invalid), err)
		}
	}
}

type failingTemp struct {
	*os.File
	writeErr, syncErr error
}

func (f failingTemp) Write(data []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	return f.File.Write(data)
}

func (f failingTemp) Sync() error { return f.syncErr }

func TestKeystoreCommitFailures(t *testing.T) {
	failure := errors.New("injected I/O failure")
	for _, tc := range []struct {
		name                            string
		writeErr, syncErr, directoryErr error
		committed                       bool
	}{
		{"write", failure, nil, nil, false},
		{"file sync", nil, failure, nil, false},
		{"directory sync", nil, nil, failure, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "key")
			data := []byte("fixture")
			err := commitFile(path, data, false, func(dir string) (temporaryFile, error) {
				f, err := os.CreateTemp(dir, "injected-*")
				return failingTemp{f, tc.writeErr, tc.syncErr}, err
			}, func(*os.File) error { return tc.directoryErr })
			if !errors.Is(err, failure) {
				t.Fatal(err)
			}
			actual, err := os.ReadFile(path)
			if tc.committed {
				if err != nil || !bytes.Equal(actual, data) {
					t.Fatal("lost committed bytes", err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatal("published on failed commit", err)
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) > 1 || len(files) == 1 && files[0].Name() != "key" {
				t.Fatal("temporary file leaked", err)
			}
		})
	}
}
