package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/gofrs/flock"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/storage"
)

type replayWorkspace struct {
	dir, target, previous string
	node                  *metisnode.Node
	lock                  *flock.Flock
	published             bool
}

func newReplayWorkspace(ctx context.Context, dir string, image *genesis.Image, resume bool, snapshot string) (_ *replayWorkspace, err error) {
	if dir == "" {
		return nil, errors.New("replay datadir required")
	}
	if snapshot != "" && resume {
		return nil, errors.New("snapshot seed and --resume are mutually exclusive")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	w := &replayWorkspace{target: filepath.Join(dir, "genesis"), lock: flock.New(filepath.Join(dir, storage.ObserverLockFile))}
	locked, err := w.lock.TryLock()
	if err != nil || !locked {
		return nil, errors.Join(err, errors.New("replay destination is locked"))
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, w.close())
		}
	}()
	w.previous, err = replayDestination(w.target, resume)
	if err != nil {
		return nil, err
	}
	w.dir, err = os.MkdirTemp(dir, storage.ReplayGenerationPrefix)
	if err != nil {
		return nil, err
	}
	if snapshot != "" {
		err = copyReplaySnapshot(w.dir, snapshot)
	} else if w.previous == "" {
		err = image.Install(w.dir)
	} else {
		// Clone the closed generation so failed replay leaves it intact.
		err = os.CopyFS(filepath.Join(w.dir, "genesis"), os.DirFS(w.target))
	}
	if err != nil {
		return nil, err
	}
	w.node, err = metisnode.OpenNodeContext(ctx, w.dir, image)
	if err != nil {
		return nil, err
	}
	if w.node.Halted() {
		err := w.node.Close()
		w.node = nil
		return nil, errors.Join(consensus.ErrSafetyHalt, err)
	}
	return w, nil
}

func replayDestination(target string, resume bool) (string, error) {
	dir := filepath.Dir(target)
	if _, err := os.Lstat(filepath.Join(dir, storage.ReplayConflictFile)); err == nil {
		return "", consensus.ErrSafetyHalt
	} else if !errors.Is(err, os.ErrNotExist) {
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
		return errors.Join(err, errors.New("snapshot seed directory is locked"))
	}
	return errors.Join(os.CopyFS(filepath.Join(destination, "genesis"), os.DirFS(filepath.Join(source, "genesis"))), lock.Close())
}

func (w *replayWorkspace) publish() error {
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
		_ = os.RemoveAll(w.previous)
	}
	return nil
}

func (w *replayWorkspace) close() error {
	var err error
	if w.node != nil {
		halted := w.node.Halted()
		err = w.node.Close()
		w.node = nil
		if halted {
			if retainErr := w.retainConflict(); retainErr != nil {
				return errors.Join(err, fmt.Errorf("retain replay conflict from %s: %w", w.dir, retainErr), w.lock.Close())
			}
		}
	}
	if !w.published && w.dir != "" {
		err = errors.Join(err, os.RemoveAll(w.dir))
	}
	return errors.Join(err, w.lock.Close())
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
		db, err := pebble.New(filepath.Join(w.target, "cl"), 16, 16, "", false)
		if err != nil {
			return err
		}
		return errors.Join(storage.StoreConflictEvidence(db, evidence), db.Close())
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
