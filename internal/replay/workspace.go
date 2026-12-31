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
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/storage"
)

type replayWorkspace struct {
	dir, target, previous, generation string
	node                              *metisnode.Node
	lock                              *flock.Flock
	previousCL                        *pebblev2.Lock
	published                         bool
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
	if err := w.register(); err != nil {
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

// Make the entire copy durable before registering it. After the rename
// and parent directory sync, recovery can rely on the staged CL even if
// the process stops before opening the node.
func (w *replayWorkspace) register() error {
	if err := syncReplayWorkspace(w.dir); err != nil {
		return fmt.Errorf("sync replay workspace before registration: %w", err)
	}
	w.generation = w.dir
	return w.move(storage.ReplayStagingDir)
}

func lockDestination(dir string) (*flock.Flock, error) {
	if dir == "" {
		return nil, errors.New("replay datadir required")
	}
	if err := os.MkdirAll(dir, 0700); err != nil { // #nosec G703 -- the operator selects the complete replay destination.
		return nil, err
	}
	lock := flock.New(filepath.Join(dir, storage.ObserverLockFile))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		return nil, errors.Join(err, errors.New("replay destination is locked"), lock.Close())
	}
	return lock, nil
}

const pendingConflict = storage.ReplayPendingConflict

// The destination lock serializes publication and any retry after an I/O error.
func checkConflict(dir string) error {
	pending, err := storage.PendingReplay(dir)
	if err != nil || pending == "" {
		return err
	}
	if filepath.Base(pending) == storage.ReplayConflictFile {
		return consensus.ErrSafetyHalt
	}
	w := replayWorkspace{dir: pending, target: filepath.Join(dir, "genesis")}
	w.previous, err = storage.ReplayGeneration(dir)
	if err != nil {
		return err
	}
	if w.previous != "" {
		w.previousCL, err = pebblev2.LockDirectory(filepath.Join(w.target, "cl"), vfs.Default)
		if err != nil {
			return err
		}
	}
	err = w.retainConflict()
	if w.previousCL != nil {
		err = errors.Join(err, w.previousCL.Close())
	}
	if err != nil {
		return fmt.Errorf("finish pending replay conflict: %w", err)
	}
	return errors.Join(consensus.ErrSafetyHalt, storage.DiscardReplayStage(w.dir))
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
	if err := checkConflict(source); err != nil {
		return errors.Join(err, lock.Close())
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
	if w.node.Halted() {
		return consensus.ErrSafetyHalt
	}
	err := w.node.Close()
	w.node = nil
	if err != nil {
		return err
	}
	if err := w.move(filepath.Base(w.generation)); err != nil {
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

func (w *replayWorkspace) move(name string) error {
	dir := filepath.Dir(w.target)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Rename(filepath.Base(w.dir), name); err != nil {
		return err
	}
	w.dir = filepath.Join(dir, name)
	return syncRoot(root)
}

func (w *replayWorkspace) close() error {
	cleanup, err := w.finish()
	if cleanup != nil {
		err = errors.Join(err, cleanup())
	}
	return err
}

// finish transfers any halt before unlocking. Only the caller's private,
// unregistered scratch directory may be removed after the lock is released.
func (w *replayWorkspace) finish() (cleanup func() error, err error) {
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
				return nil, errors.Join(err, fmt.Errorf("retain replay conflict from %s: %w", w.dir, retainErr))
			}
		}
	}
	if w.published || w.dir == "" {
		return nil, err
	}
	if w.generation != "" && w.dir != w.generation {
		if moveErr := w.move(filepath.Base(w.generation)); moveErr != nil {
			return nil, errors.Join(err, moveErr)
		}
	}
	dir := w.dir
	return func() error {
		return os.RemoveAll(dir) // #nosec G703 -- private MkdirTemp generation, unregistered and unpublished.
	}, err
}

// Retain an authenticated halt while leaving the previous Common Head installed.
func (w *replayWorkspace) retainConflict() error {
	dir := filepath.Dir(w.target)
	// Once the live node reports a halt, an unreadable or missing marker
	// must block retry on either destination until the CL is recovered.
	if filepath.Base(w.dir) != pendingConflict {
		if err := w.move(pendingConflict); err != nil {
			return err
		}
	}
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
	return publishReplayFile(dir, storage.ReplayConflictFile, func(f *os.File) error {
		_, err := f.Write(evidence)
		return err
	})
}

// Sync the complete file before exposing its name under the destination
// lock. The checkpoint and halt evidence use the same publication order.
func publishReplayFile(dir, name string, write func(*os.File) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	file, err := os.CreateTemp(dir, ".da-replay-tmp-*")
	if err != nil {
		return err
	}
	temp := filepath.Base(file.Name())
	defer func() { _ = root.Remove(temp) }()
	if err := errors.Join(write(file), file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := root.Rename(temp, name); err != nil {
		return err
	}
	return syncRoot(root)
}

func syncRoot(root *os.Root) error {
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
