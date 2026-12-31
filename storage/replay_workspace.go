package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	gethpebble "github.com/ethereum/go-ethereum/ethdb/pebble"
)

const ReplayGenerationPrefix = ".da-replay-"
const ReplayConflictFile = ".da-replay-conflict"
const ReplayPendingConflict = ReplayConflictFile + ".pending"
const ReplayStagingDir = ReplayGenerationPrefix + "staging"

// PendingReplay returns the conflict file or the registered generation that
// contains a durable halt. Only call under the destination's observer lock.
// An interrupted copy or replay is not itself evidence of a conflict.
func PendingReplay(dir string) (string, error) {
	path, halted, err := InspectReplay(dir)
	if err != nil || path == "" || halted {
		return path, err
	}
	return "", DiscardReplayStage(path)
}

// InspectReplay checks for an interrupted replay without changing the
// workspace. The caller holds the observer lock or the installed CL lock.
func InspectReplay(dir string) (string, bool, error) {
	for _, name := range []string{ReplayConflictFile, ReplayPendingConflict, ReplayStagingDir} {
		path := filepath.Join(dir, name)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", false, err
		}
		if name == ReplayConflictFile {
			return path, true, nil
		}
		db, err := gethpebble.New(filepath.Join(path, "genesis", "cl"), 16, 16, "", true)
		if err != nil {
			return "", false, err
		}
		halted, err := HasConflictEvidence(db)
		if err := errors.Join(err, db.Close()); err != nil {
			return "", false, err
		}
		if !halted && name == ReplayPendingConflict {
			return "", false, errors.New("pending replay conflict lacks stored evidence")
		}
		return path, halted, nil
	}
	return "", false, nil
}

// DiscardReplayStage unregisters a clean or fully transferred stage under
// the destination lock. A crash during deletion must not leave a partially
// removed CL at the registered path.
func DiscardReplayStage(path string) error {
	discard, err := os.MkdirTemp(filepath.Dir(path), ReplayGenerationPrefix)
	if err != nil {
		return err
	}
	err = os.Rename(path, filepath.Join(discard, "discard"))
	return errors.Join(err, os.RemoveAll(discard))
}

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
