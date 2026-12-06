package keystore

import (
	"crypto"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func Load(path string, password []byte) (crypto.Signer, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	return Decrypt(data, password)
}

func Save(path string, key crypto.Signer, password []byte, params KDFParams) error {
	return writeFile(path, key, password, params, false)
}

func Replace(path string, key crypto.Signer, password []byte, params KDFParams) error {
	return writeFile(path, key, password, params, true)
}

type temporaryFile interface {
	io.WriteCloser
	Name() string
	Chmod(os.FileMode) error
	Sync() error
}

func writeFile(path string, key crypto.Signer, password []byte, params KDFParams, replace bool) (err error) {
	if err := writablePlatform(); err != nil {
		return err
	}
	data, err := Encrypt(key, password, params)
	if err != nil {
		return err
	}
	return commitFile(path, data, replace, func(dir string) (temporaryFile, error) {
		return os.CreateTemp(dir, ".metis-keystore-*")
	}, (*os.File).Sync)
}

func commitFile(path string, data []byte, replace bool, createTemp func(string) (temporaryFile, error), syncDirectory func(*os.File) error) (err error) {
	dir := filepath.Dir(path)
	parent, err := os.Open(dir) // #nosec G304 -- operator-selected, trusted directory.
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	temp, err := createTemp(dir)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if cleanup := os.Remove(temp.Name()); cleanup != nil && !errors.Is(cleanup, os.ErrNotExist) {
				err = errors.Join(err, cleanup)
			}
		}
	}()
	if err := writeAndSyncTemp(temp, data); err != nil {
		return err
	}
	if replace {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return ErrInvalidFormat
		}
		if err := os.Rename(temp.Name(), path); err != nil {
			return err
		}
	} else if err := os.Link(temp.Name(), path); err != nil {
		return err
	}
	var cleanup error
	if !replace {
		cleanup = os.Remove(temp.Name())
	}
	if err := errors.Join(cleanup, syncDirectory(parent)); err != nil {
		return fmt.Errorf("keystore target may already be committed: %w", err)
	}
	return nil
}

func writeAndSyncTemp(file temporaryFile, data []byte) (err error) {
	if err = file.Chmod(0600); err == nil {
		var written int
		written, err = file.Write(data)
		if err == nil && written != len(data) {
			err = io.ErrShortWrite
		}
	}
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}
