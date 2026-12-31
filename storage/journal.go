package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
)

func OpenSignerJournal(dir string) (ethdb.KeyValueStore, error) {
	return pebble.New(dir, 16, 16, "", false)
}

func readOptional(db ethdb.KeyValueReader, key []byte) ([]byte, error) {
	ok, err := db.Has(key)
	if err != nil || !ok {
		return nil, err
	}
	return db.Get(key)
}

// ErrMissingRow reports a row a reader needs and the store no longer holds.
// It is distinct from a failing database, which callers propagate as is.
var ErrMissingRow = errors.New("required row missing")

// ReadRequired reads a row a replay needs. An absent row is ErrMissingRow.
func ReadRequired(db ethdb.KeyValueReader, key []byte) ([]byte, error) {
	raw, err := db.Get(key)
	if err == nil {
		return raw, nil
	}
	ok, hasErr := db.Has(key)
	if hasErr != nil || ok {
		return nil, err
	}
	return nil, fmt.Errorf("%w: %x", ErrMissingRow, key)
}

func putSynced(db ethdb.KeyValueStore, key, value []byte) error {
	if err := db.Put(key, value); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

// DatabaseFileBytes sums database file lengths, allowing for Pebble obsolete-file cleanup.
func DatabaseFileBytes(dir string) (int64, error) {
	root, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var total int64
	err = filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err == nil {
			total += info.Size()
		}
		return err
	})
	return total, err
}

// MeasureCompaction reports the net database file-size change across the operation.
func MeasureCompaction(dir string, compact func() error) (int64, error) {
	before, err := DatabaseFileBytes(dir)
	if err != nil {
		return 0, err
	}
	if err := compact(); err != nil {
		return 0, err
	}
	after, err := DatabaseFileBytes(dir)
	return after - before, err
}
