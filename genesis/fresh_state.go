package genesis

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/metisl2/metis/statefile"
)

const executionDump = "execution.l2state"

// Generate publishes the execution dump after independently verifying the package.
func Generate(network, artifacts string) (*Image, error) {
	manifest := filepath.Join(network, "manifest.json")
	m, err := ReadManifest(manifest)
	if err != nil {
		return nil, err
	}
	if m.Migration != nil {
		return nil, errors.New("generate requires a fresh manifest")
	}
	img, err := Build(manifest, filepath.Join(network, "authority.json"), filepath.Join(network, "evidence.json"), artifacts)
	if err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(network, ".generate-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	file, err := os.Create(filepath.Join(stage, executionDump)) // #nosec G304 -- private staging directory and fixed package filename.
	if err != nil {
		return nil, err
	}
	if err = errors.Join(writeFreshDump(file, img.Execution), file.Close()); err != nil {
		return nil, err
	}
	packaged, err := buildImage(manifest, filepath.Join(network, "authority.json"), filepath.Join(network, "evidence.json"), artifacts, false, stage)
	if err != nil {
		return nil, err
	}
	if packaged.Commitments != img.Commitments {
		return nil, errors.New("generated dump differs from constructed Genesis")
	}
	if err = packaged.Install(stage); err != nil {
		return nil, err
	}
	if err = os.Rename(filepath.Join(stage, executionDump), filepath.Join(network, executionDump)); err != nil {
		return nil, err
	}
	packaged.fresh.path = filepath.Join(network, executionDump)
	return packaged, nil
}

func writeFreshDump(out io.Writer, el *core.Genesis) error {
	block := el.ToBlock()
	header, err := rlp.EncodeToBytes(block.Header())
	if err != nil {
		return err
	}
	w, err := statefile.NewWriter(context.Background(), out, header, statefile.Metadata{ToolVersion: "metis-genesis", Genesis: block.Hash()}, statefile.CompressionZstd)
	if err != nil {
		return err
	}
	defer w.Abort()
	accounts := slices.Collect(maps.Keys(el.Alloc))
	slices.SortFunc(accounts, func(a, b common.Address) int { return bytes.Compare(crypto.Keccak256(a[:]), crypto.Keccak256(b[:])) })
	var counts statefile.Counts
	codes := map[common.Hash][]byte{}
	for _, addr := range accounts {
		a := el.Alloc[addr]
		hash := crypto.Keccak256Hash(a.Code)
		if len(a.Code) > 0 {
			codes[hash] = a.Code
		}
		if err = w.WriteRecord(statefile.Record{Kind: statefile.AccountStart, Account: statefile.Account{Address: addr, Nonce: a.Nonce, Balance: a.Balance, CodeHash: hash}}); err != nil {
			return err
		}
		n, err := writeFreshStorage(w, a.Storage)
		if err != nil {
			return err
		}
		counts.StorageSlots += n
		counts.Accounts++
	}
	for _, hash := range slices.SortedFunc(maps.Keys(codes), common.Hash.Cmp) {
		code := codes[hash]
		if err = w.WriteRecord(statefile.Record{Kind: statefile.CodeEntry, CodeHash: hash, Code: code}); err != nil {
			return err
		}
		counts.Codes++
		counts.CodeBytes += uint64(len(code))
	}
	root := block.Root()
	return w.Close(statefile.Summary{SourceRoot: root, ConvertedStateRoot: root, FinalStateRoot: root, Counts: counts, ConvertedCounts: counts, Conversion: statefile.Conversion{OriginalSupply: "0", BalanceSum: "0", MigratedNative: "0", RemainingSupply: "0", SelfBalance: "0"}})
}

func writeFreshStorage(w *statefile.Writer, words map[common.Hash]common.Hash) (uint64, error) {
	slots := map[common.Hash]common.Hash{}
	for key, word := range words {
		if word != (common.Hash{}) {
			slots[crypto.Keccak256Hash(key[:])] = word
		}
	}
	storage := trie.NewStackTrie(nil)
	for _, key := range slices.SortedFunc(maps.Keys(slots), common.Hash.Cmp) {
		word := slots[key]
		if err := storage.Update(key[:], migrationStorageRLP(word)); err != nil {
			return 0, err
		}
		if err := w.WriteRecord(statefile.Record{Kind: statefile.StorageEntry, Storage: statefile.Storage{Key: statefile.StorageKeyHash(key), Value: word}}); err != nil {
			return 0, err
		}
	}
	if err := w.WriteRecord(statefile.Record{Kind: statefile.AccountEnd, StorageRoot: storage.Hash(), StorageCount: uint64(len(slots))}); err != nil {
		return 0, err
	}
	return uint64(len(slots)), nil
}

type freshState struct {
	path     string
	block    *types.Block
	accounts types.GenesisAlloc // Scalar fields and verified runtime; storage keys in the file are already hashed.
	roots    map[common.Address]common.Hash
}

func (i *Image) openFresh(path string) (*freshState, error) {
	f, err := os.Open(path) // #nosec G304 -- selected network package.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	r, err := statefile.NewReader(context.Background(), f)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	h := r.Header()
	template := i.Execution.ToBlock()
	head := template.Header()
	head.Root = h.Header.Root
	if h.Metadata.IndexVersion != 0 || h.Metadata.Genesis != head.Hash() || h.Header.Hash() != head.Hash() {
		return nil, errors.New("fresh Genesis dump header differs from manifest")
	}
	fresh := &freshState{path: path, block: types.NewBlockWithHeader(head).WithBody(*template.Body()), accounts: make(types.GenesisAlloc), roots: make(map[common.Address]common.Hash)}
	hashes := map[common.Address]common.Hash{}
	codes := map[common.Hash][]byte{}
	bindings := map[common.Address]map[common.Hash]common.Hash{
		systemAddresses.L2Outbox:           {},
		systemAddresses.L2BridgeDispatcher: {},
	}
	var addr common.Address
	for {
		rec, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch rec.Kind {
		case statefile.AccountStart:
			a := rec.Account
			addr = a.Address
			fresh.accounts[addr] = types.Account{Nonce: a.Nonce, Balance: a.Balance}
			hashes[addr] = a.CodeHash
		case statefile.StorageEntry:
			if words := bindings[addr]; words != nil {
				words[common.Hash(rec.Storage.Key)] = rec.Storage.Value
			}
		case statefile.AccountEnd:
			fresh.roots[addr] = rec.StorageRoot
		case statefile.CodeEntry:
			codes[rec.CodeHash] = rec.Code
		}
	}
	if _, err = r.Result(); err != nil {
		return nil, err
	}
	if hashes[systemAddresses.L2RequestHub] != development.HubCodeHash {
		return nil, errors.New("unapproved Hub runtime")
	}
	for addr, h := range hashes {
		a := fresh.accounts[addr]
		a.Code = codes[h]
		fresh.accounts[addr] = a
	}
	if i.manifest.GenericBridge != nil {
		if err := i.checkBridgeBindings(fresh.accounts[systemAddresses.L2BridgeDispatcher].Code, func(addr common.Address, slot common.Hash) common.Hash {
			return bindings[addr][crypto.Keccak256Hash(slot[:])]
		}); err != nil {
			return nil, err
		}
	}
	return fresh, nil
}

// InstallFreshExecution installs the verified package into empty execution and
// PathDB stores. Callers own both databases and publish them after success.
func (i *Image) InstallFreshExecution(disk ethdb.Database, td *triedb.Database) error {
	f := i.fresh
	if f == nil {
		return errors.New("fresh execution package required")
	}
	if td.Scheme() != rawdb.PathScheme {
		return errors.New("fresh execution requires PathDB")
	}
	if rawdb.ReadHeadHeaderHash(disk) != (common.Hash{}) {
		return errors.New("execution database already initialized")
	}
	stream, err := os.Open(f.path)
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	r, err := statefile.NewReader(context.Background(), stream)
	if err != nil {
		return err
	}
	defer r.Close()
	h := r.Header()
	if h.Metadata.IndexVersion != 0 || h.Metadata.Genesis != f.block.Hash() || h.Header.Hash() != f.block.Hash() {
		return errors.New("fresh Genesis dump changed")
	}
	// Record the empty-to-genesis transition through PathDB so its history
	// index can rewind and reapply the very first successor during WAL recovery.
	nodes := trienode.NewMergedNodeSet()
	states := triedb.NewStateSet()
	sink := trieSink{
		node: func(owner common.Hash, path []byte, hash common.Hash, blob []byte) {
			set := nodes.Sets[owner]
			if set == nil {
				set = trienode.NewNodeSet(owner)
				nodes.Sets[owner] = set
			}
			set.AddNode(path, trienode.NewNodeWithPrev(hash, bytes.Clone(blob), nil))
		},
		account: func(addr common.Address, owner common.Hash, value []byte) {
			states.Accounts[owner] = value
			states.AccountsOrigin[addr] = nil
		},
		slot: func(addr common.Address, owner, key common.Hash, value []byte) {
			if states.Storages[owner] == nil {
				states.Storages[owner] = make(map[common.Hash][]byte)
				states.StoragesOrigin[addr] = make(map[common.Hash][]byte)
			}
			states.Storages[owner][key] = value
			states.StoragesOrigin[addr][key] = nil
		},
		code: func(hash common.Hash, code []byte) { rawdb.WriteCode(disk, hash, code) },
	}
	if err := reconstructTrie(r, f.block.Root(), sink); err != nil {
		return err
	}
	if err := td.Update(f.block.Root(), types.EmptyRootHash, f.block.NumberU64(), nodes, states); err != nil {
		return err
	}
	if err := td.Commit(f.block.Root(), false); err != nil {
		return err
	}
	return writeExecutionOrigin(disk, f.block, i.Execution.Config, nil)
}
