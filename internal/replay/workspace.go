package replay

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	pebblev2 "github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/gofrs/flock"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/replay/settled"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/storage"
)

type replayWorkspace struct {
	dir, target, previous string
	node                  *metisnode.Node
	lock                  *flock.Flock
	previousCL            *pebblev2.Lock
	published             bool
}

func newReplayWorkspace(ctx context.Context, dir string, image *genesis.Image, resume bool, snapshot string) (_ *replayWorkspace, err error) {
	if snapshot != "" && resume {
		return nil, errors.New("snapshot seed and --resume are mutually exclusive")
	}
	lock, err := lockDestination(dir)
	if err != nil {
		return nil, err
	}
	w := &replayWorkspace{target: filepath.Join(dir, "genesis"), lock: lock}
	defer func() {
		if err != nil {
			err = errors.Join(err, w.close())
		}
	}()
	w.previous, err = replayDestination(w.target, resume)
	if err != nil {
		return nil, err
	}
	if err := w.open(ctx, dir, image, snapshot); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *replayWorkspace) open(ctx context.Context, dir string, image *genesis.Image, snapshot string) error {
	var err error
	w.dir, err = os.MkdirTemp(dir, storage.ReplayGenerationPrefix)
	if err != nil {
		return err
	}
	if snapshot != "" {
		err = copyReplaySnapshot(w.dir, snapshot)
	} else if w.previous == "" {
		err = image.Install(w.dir)
	} else {
		// Offline commands can open the node without the observer lock. Hold the
		// installed CL lock until publication or conflict retention completes.
		previousGenesis := filepath.Join(w.previous, "genesis")
		w.previousCL, err = pebblev2.LockDirectory(filepath.Join(w.target, "cl"), vfs.Default)
		if err != nil {
			return fmt.Errorf("lock installed replay generation: %w", err)
		}
		err = os.CopyFS(filepath.Join(w.dir, "genesis"), replaySourceFS{os.DirFS(previousGenesis)})
	}
	if err != nil {
		return err
	}
	w.node, err = metisnode.OpenNodeContext(ctx, w.dir, image)
	if err != nil {
		return err
	}
	if w.node.Halted() {
		err := w.node.Close()
		w.node = nil
		return errors.Join(consensus.ErrSafetyHalt, err)
	}
	return nil
}

// RestoreSource fills one native proof gap without replaying a suffix or
// moving a finalized cursor. The original replay identity must be installed.
func RestoreSource(ctx context.Context, image *genesis.Image, dir, history string, height uint64) (err error) {
	proof, err := settled.ReadHistory(history, height)
	if err != nil {
		return err
	}
	if proof == nil {
		return fmt.Errorf("restore source at H%d: %w", height, storage.ErrPublishedSourceMissing)
	}
	return withInstalledNode(ctx, image, dir, func(n *metisnode.Node) error { return n.RestoreHistoryCoverage(height, proof) })
}

// RestoreCandidate supplies only the signed record and execution witness.
// The native UPDATE, when required, must already be authenticated locally.
func RestoreCandidate(ctx context.Context, image *genesis.Image, dir, records string, height uint64) error {
	b, err := settled.ReadNativePenalty(records, height)
	if err != nil {
		return err
	}
	return withInstalledNode(ctx, image, dir, func(n *metisnode.Node) error { return n.RestoreCandidate(ctx, height, b) })
}

func withInstalledNode(ctx context.Context, image *genesis.Image, dir string, apply func(*metisnode.Node) error) (err error) {
	lock, err := lockDestination(dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if err := checkConflict(dir); err != nil {
		return err
	}
	n, err := metisnode.OpenNodeContext(ctx, dir, image)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, n.Close()) }()
	return apply(n)
}

func lockDestination(dir string) (*flock.Flock, error) {
	if dir == "" {
		return nil, errors.New("replay datadir required")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(dir, storage.ObserverLockFile))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		return nil, errors.Join(err, errors.New("replay destination is locked"), lock.Close())
	}
	return lock, nil
}

func checkConflict(dir string) error {
	if _, err := os.Lstat(filepath.Join(dir, storage.ReplayConflictFile)); err == nil {
		return consensus.ErrSafetyHalt
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func replayDestination(target string, resume bool) (string, error) {
	dir := filepath.Dir(target)
	if err := checkConflict(dir); err != nil {
		return "", err
	}
	_, err := os.Lstat(target)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	case !resume:
		return "", errors.New("replay destination already exists; use --resume")
	}
	previous, err := storage.ReplayGeneration(dir)
	if err == nil && previous == "" {
		return "", errors.New("replay destination is not an offline replay workspace")
	}
	return previous, err
}

func copyReplaySnapshot(destination, source string) error {
	lock := flock.New(filepath.Join(source, storage.ObserverLockFile))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		return errors.Join(err, errors.New("snapshot seed directory is locked"), lock.Close())
	}
	sourceGenesis := filepath.Join(source, "genesis")
	cl, err := pebblev2.LockDirectory(filepath.Join(sourceGenesis, "cl"), vfs.Default)
	if err != nil {
		return errors.Join(fmt.Errorf("lock snapshot seed consensus database: %w", err), lock.Close())
	}
	return errors.Join(os.CopyFS(filepath.Join(destination, "genesis"), replaySourceFS{os.DirFS(sourceGenesis)}), cl.Close(), lock.Close())
}

type replaySourceFS struct{ fs.FS }

func (source replaySourceFS) ReadDir(dir string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(source.FS, dir)
	return slices.DeleteFunc(entries, func(entry fs.DirEntry) bool {
		// Closing another descriptor for the same file releases a POSIX lock.
		// Each cloned database creates its own LOCK file when opened.
		return entry.Name() == "LOCK"
	}), err
}

func (w *replayWorkspace) publish(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := w.node.Close()
	w.node = nil
	if err != nil {
		return err
	}
	stageLink := filepath.Join(w.dir, "publish-link")
	if err := os.Symlink(filepath.Join(filepath.Base(w.dir), "genesis"), stageLink); err != nil {
		return err
	}
	// Sync copied files as well as node writes before exposing the new generation.
	if err := syncReplayWorkspace(w.dir); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(stageLink, w.target); err != nil {
		return err
	}
	w.published = true
	parent, err := os.Open(filepath.Dir(w.target))
	if err != nil {
		return err
	}
	if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
		return err
	}
	if w.previous != "" {
		err := w.previousCL.Close()
		w.previousCL = nil
		if err != nil {
			return err
		}
		_ = os.RemoveAll(w.previous)
	}
	return nil
}

func (w *replayWorkspace) close() (err error) {
	if w.lock != nil {
		defer func() { err = errors.Join(err, w.lock.Close()) }()
	}
	if w.previousCL != nil {
		defer func() { err = errors.Join(err, w.previousCL.Close()) }()
	}
	if w.node != nil {
		halted := w.node.Halted()
		err = w.node.Close()
		w.node = nil
		if halted {
			if retainErr := w.retainConflict(); retainErr != nil {
				return errors.Join(err, fmt.Errorf("retain replay conflict from %s: %w", w.dir, retainErr))
			}
		}
	}
	if !w.published && w.dir != "" {
		err = errors.Join(err, os.RemoveAll(w.dir))
	}
	return err
}

// Retain an authenticated halt while leaving the previous Common Head installed.
func (w *replayWorkspace) retainConflict() error {
	stage, err := pebble.New(filepath.Join(w.dir, "genesis", "cl"), 16, 16, "", true)
	if err != nil {
		return err
	}
	evidence, err := storage.ReadConflictEvidence(stage)
	if err := errors.Join(err, stage.Close()); err != nil {
		return err
	}
	if w.previous != "" {
		return storage.StoreLockedReplayConflict(filepath.Join(w.target, "cl"), w.previousCL, evidence)
	}
	root, err := os.OpenRoot(filepath.Dir(w.target))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	marker, err := root.OpenFile(storage.ReplayConflictFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = marker.Write(evidence)
	if err := errors.Join(err, marker.Sync(), marker.Close()); err != nil {
		return err
	}
	parent, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}

func syncReplayWorkspace(path string) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var directories []string
	if err := fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			directories = append(directories, path)
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		file, err := root.Open(path)
		if err != nil {
			return err
		}
		return errors.Join(file.Sync(), file.Close())
	}); err != nil {
		return err
	}
	for _, path := range slices.Backward(directories) {
		dir, err := root.Open(path)
		if err != nil {
			return err
		}
		if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
			return err
		}
	}
	return nil
}
