package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/pebble/v2"
)

const ReplayGenerationPrefix = ".da-replay-"
const ReplayConflictFile = ".da-replay-conflict"

// StoreLockedReplayConflict retains conflict evidence in the previous generation
// without giving up the lock held by the replay workspace.
func StoreLockedReplayConflict(path string, lock *pebble.Lock, evidence []byte) error {
	db, err := pebble.Open(path, &pebble.Options{Lock: lock, ErrorIfNotExists: true})
	if err != nil {
		return err
	}
	err = writeConflict(evidence, func(key, value []byte) error {
		return db.Set(key, value, pebble.Sync)
	})
	return errors.Join(err, db.Close())
}

// ReplayGeneration identifies the active generation of an offline replay
// workspace. A regular Genesis directory has no managed generation.
func ReplayGeneration(dir string) (string, error) {
	target := filepath.Join(dir, "genesis")
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return "", nil
	}
	link, err := os.Readlink(target)
	if err != nil {
		return "", err
	}
	generation := filepath.Dir(link)
	if link != filepath.Join(generation, "genesis") || generation != filepath.Base(generation) ||
		!strings.HasPrefix(generation, ReplayGenerationPrefix) {
		return "", errors.New("invalid replay workspace path")
	}
	return filepath.Join(dir, generation), nil
}
