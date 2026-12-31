package execution

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/ethereum/go-ethereum/triedb/database"

	"github.com/metisl2/metis/storage"
)

// OpenState creates a read view that keeps its root when an execution commit
// moves that root from the PathDB live layer to the historical freezer.
func OpenState(ctx context.Context, root common.Hash, db state.Database, code *state.CodeDB) (*state.StateDB, error) {
	return state.New(root, pathStateView{db, ctx, state.NewHistoricDatabase(db.TrieDB(), code)})
}

type pathStateView struct {
	state.Database
	ctx     context.Context
	history *state.HistoricDB
}

func (v pathStateView) Reader(root common.Hash) (state.Reader, error) {
	reader, err := v.Database.Reader(root)
	if err != nil {
		if err := storage.WaitPathHistory(v.ctx, v.TrieDB()); err != nil {
			return nil, err
		}
		return v.history.Reader(root)
	}
	return &pathStateReader{Reader: reader, view: v, root: root}, nil
}

func (v pathStateView) OpenTrie(root common.Hash) (state.Trie, error) {
	return trie.NewStateTrie(trie.StateTrieID(root), pathNodeSource{v.TrieDB(), v.ctx})
}

func (v pathStateView) OpenStorageTrie(root common.Hash, addr common.Address, slotRoot common.Hash, _ state.Trie) (state.Trie, error) {
	return trie.NewStateTrie(trie.StorageTrieID(root, crypto.Keccak256Hash(addr[:]), slotRoot), pathNodeSource{v.TrieDB(), v.ctx})
}

type pathStateReader struct {
	state.Reader
	view       pathStateView
	root       common.Hash
	once       sync.Once
	historical state.Reader
}

func (r *pathStateReader) fallback() state.Reader {
	r.once.Do(func() { r.historical, _ = r.view.history.Reader(r.root) })
	return r.historical
}

func (r *pathStateReader) Account(address common.Address) (*types.StateAccount, error) {
	a, err := r.Reader.Account(address)
	if err != nil {
		if historic := r.fallback(); historic != nil {
			return historic.Account(address)
		}
	}
	return a, err
}

func (r *pathStateReader) Storage(address common.Address, slot common.Hash) (common.Hash, error) {
	value, err := r.Reader.Storage(address, slot)
	if err != nil {
		if historic := r.fallback(); historic != nil {
			return historic.Storage(address, slot)
		}
	}
	return value, err
}

type pathNodeSource struct {
	*triedb.Database
	ctx context.Context
}

func (db pathNodeSource) NodeReader(root common.Hash) (database.NodeReader, error) {
	reader, err := db.Database.NodeReader(root)
	if err != nil {
		if err := storage.WaitPathHistory(db.ctx, db.Database); err != nil {
			return nil, err
		}
		return db.HistoricNodeReader(root)
	}
	return &pathNodeReader{reader: reader, db: db.Database, root: root}, nil
}

type pathNodeReader struct {
	reader     database.NodeReader
	db         *triedb.Database
	root       common.Hash
	once       sync.Once
	historical database.NodeReader
}

func (r *pathNodeReader) Node(owner common.Hash, path []byte, hash common.Hash) ([]byte, error) {
	value, err := r.reader.Node(owner, path, hash)
	if err != nil {
		r.once.Do(func() {
			if h, err := r.db.HistoricNodeReader(r.root); err == nil {
				r.historical = h
			}
		})
		if r.historical != nil {
			return r.historical.Node(owner, path, hash)
		}
		if nodeRowAbsent(r.db.Disk(), owner, path) {
			return nil, fmt.Errorf("%w: no row of the node: %w", database.ErrStateUnavailable, err)
		}
	}
	return value, err
}

// nodeRowAbsent reports that the path database holds no row at the place of a
// trie node. PathDB reports such a node as one of another hash, as it does a
// row of other bytes, so the row is looked up to tell the two apart. A
// database that fails to answer does not confirm the absence.
func nodeRowAbsent(disk ethdb.KeyValueReader, owner common.Hash, path []byte) bool {
	// The keys geth keeps the nodes of the account trie and of a storage
	// trie under.
	key := append(bytes.Clone(rawdb.TrieNodeAccountPrefix), path...)
	if owner != (common.Hash{}) {
		key = append(append(bytes.Clone(rawdb.TrieNodeStoragePrefix), owner.Bytes()...), path...)
	}
	held, err := disk.Has(key)

	return err == nil && !held
}
