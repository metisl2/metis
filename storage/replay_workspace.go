package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const ReplayGenerationPrefix = ".da-replay-"
const ReplayConflictFile = ".da-replay-conflict"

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
