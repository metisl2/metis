package genesis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/statefile"
)

const executionDump = "execution.l2state"

func releaseFile(dir string, hash common.Hash) string { return filepath.Join(dir, hash.Hex()+".bin") }

// Generate builds in isolation. The dump is the last file published; future
// Hub releases are immutable and addressed by their registered code hash.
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
	scheduled := img.forks.Releases[int(img.forks.Stage(0))+1:]
	for _, release := range scheduled {
		if err = os.WriteFile(releaseFile(stage, release.Hash), release.Code, 0644); err != nil { // #nosec G306 -- public runtime distributed with the Genesis dump.
			return nil, err
		}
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
	for _, release := range scheduled {
		hash := release.Hash
		if err = os.Rename(releaseFile(stage, hash), releaseFile(network, hash)); err != nil {
			return nil, err
		}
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

func openFresh(path string, el *core.Genesis, bridge *GenericBridge) (*freshState, error) {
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
	template := el.ToBlock()
	head := template.Header()
	head.Root = h.Header.Root
	if h.Metadata.IndexVersion != 0 || h.Metadata.Genesis != head.Hash() || h.Header.Hash() != head.Hash() {
		return nil, errors.New("fresh Genesis dump header differs from manifest")
	}
	fresh := &freshState{path: path, block: types.NewBlockWithHeader(head).WithBody(*template.Body()), accounts: make(types.GenesisAlloc), roots: make(map[common.Address]common.Hash)}
	hashes := map[common.Address]common.Hash{}
	codes := map[common.Hash][]byte{}
	outbox := make(map[common.Hash]common.Hash)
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
			if addr == systemAddresses.L2Outbox {
				outbox[common.Hash(rec.Storage.Key)] = rec.Storage.Value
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
	if bridge != nil {
		if err := bridge.checkReceiver(func(slot common.Hash) common.Hash {
			return outbox[crypto.Keccak256Hash(slot[:])]
		}); err != nil {
			return nil, err
		}
	}
	for addr, h := range hashes {
		a := fresh.accounts[addr]
		a.Code = codes[h]
		fresh.accounts[addr] = a
	}
	return fresh, nil
}

func (f *freshState) hubForks(m Manifest) (execution.HubForks, error) {
	forks := execution.HubForks{Heights: m.HubUpgrades}
	for i := int(forks.Stage(0)); i < len(forks.Releases); i++ {
		hash := development.HubCodeHashes[i]
		code := f.accounts[systemAddresses.L2RequestHub].Code
		if i > int(forks.Stage(0)) {
			var err error
			code, err = os.ReadFile(releaseFile(filepath.Dir(f.path), hash))
			if err != nil {
				return forks, err
			}
		}
		if crypto.Keccak256Hash(code) != hash {
			return forks, fmt.Errorf("unapproved Hub runtime for release %d", i)
		}
		forks.Releases[i] = execution.HubRelease{Code: code, Hash: hash}
	}
	return forks, forks.Validate()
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
