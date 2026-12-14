package genesis

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/big"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/statefile"
)

var legacyController = common.HexToAddress("0x4200000000000000000000000000000000000010")
var legacyTotalSupplyTrieKey = crypto.Keccak256Hash(common.LeftPadBytes([]byte{2}, 32))

var wrappedMetis = common.HexToAddress("0xDeadDeAddeAddEAddeadDEaDDEAdDeaDDeAD0000")

// FinalMigrationManifest binds the audited inputs to this network's separately approved dual Genesis.
type FinalMigrationManifest struct {
	HistoricalQualificationRefs                                            map[uint64]string     `json:",omitempty"`
	WrappedSupplyAudit                                                     *WrappedSupplyAudit   `json:",omitempty"`
	AssetApprovals                                                         []LegacyAssetApproval `json:",omitempty"`
	SourceFreezeRef, BridgeClosureAcceptanceRef, ChainIDRiskDispositionRef string
	AuthorizedNativeSupplyDeltaWei                                         *big.Int `json:",omitempty"`

	WrappedSupplyWei, L2ETHSupplyWei *uint256.Int
	WrappedHolders                   []WrappedHolder
	L2ETHHolders                     []common.Address

	Principals []MigrationPrincipal `json:",omitempty"`

	Claims          []MigrationClaim `json:",omitempty"`
	PreservedTokens []common.Address `json:",omitempty"`
	ToolVersion     string

	SourceGenesis, SourceBlockHash, LegacySourceRoot, L2StateFinalRoot                    common.Hash
	SourceHeight                                                                          uint64
	SourceChainID, SourceFinalTimestamp                                                   uint64
	ToolCommit                                                                            string
	TargetExecutionGenesisRoot, StateDeltaReceipt, ApprovedMappings, WrappedMetisCodeHash common.Hash
}

// WrappedHolder opens an approved balance slot in the source ERC20 layout.
type WrappedHolder struct {
	Address common.Address
	Retain  bool
}

// WrappedSupplyAudit binds the approved historical discrepancy (balance sum minus
// recorded supply) to the upstream audit head and source token runtime.
type WrappedSupplyAudit struct {
	Height                    uint64
	BlockHash, SourceCodeHash common.Hash
	BalanceMinusSupplyWei     *big.Int
}

// Both historical ERC20s store balances in mapping slot zero. State streams
// carry the secure trie key, one additional Keccak over the Solidity slot.
func legacyBalanceTrieKey(holder common.Address) common.Hash {
	return crypto.Keccak256Hash(crypto.Keccak256(common.LeftPadBytes(holder[:], 32), make([]byte, 32)))
}

type wrappedInventory struct {
	slots      map[common.Hash]common.Hash
	conversion statefile.Conversion
}

func (ref FinalMigrationManifest) checkWrappedConversion(source, base wrappedInventory, old, converted map[common.Hash]migrationAccount) error {
	supply := source.slots[legacyTotalSupplyTrieKey].Big()
	var totals wrappedTotals
	seen := make(map[common.Address]bool)
	for _, holder := range ref.WrappedHolders {
		slot := legacyBalanceTrieKey(holder.Address)
		amount := source.slots[slot].Big()
		if seen[holder.Address] || amount.Sign() == 0 {
			return errors.New("missing or duplicate wrapped holder")
		}
		seen[holder.Address] = true
		if err := totals.apply(holder, slot, amount, source, old, converted); err != nil {
			return err
		}
	}
	if totals.retained.Sign() == 0 {
		delete(source.slots, legacyTotalSupplyTrieKey)
	} else {
		source.slots[legacyTotalSupplyTrieKey] = common.BigToHash(&totals.retained)
	}
	e := base.conversion
	delta := new(big.Int).Sub(&totals.total, supply)
	if audit := ref.WrappedSupplyAudit; audit != nil {
		sourceCode := old[crypto.Keccak256Hash(wrappedMetis[:])].CodeHash
		if audit.BalanceMinusSupplyWei == nil || delta.Cmp(audit.BalanceMinusSupplyWei) != 0 || audit.Height > ref.SourceHeight || audit.Height != e.AuditHeight || audit.BlockHash == (common.Hash{}) || audit.BlockHash != e.AuditHash || (audit.Height == ref.SourceHeight && audit.BlockHash != ref.SourceBlockHash) || audit.SourceCodeHash != sourceCode {
			return errors.New("wrapped supply audit differs")
		}
	} else if delta.Sign() != 0 || e.AuditHash != (common.Hash{}) || e.AuditHeight != 0 {
		return errors.New("wrapped supply discrepancy requires approved audit")
	}
	if e.SelfBalance != totals.self.String() || e.EOAs != totals.eoas || e.ConvertedContracts != totals.convertedContracts || e.RetainedContracts != totals.retainedContracts {
		return errors.New("wrapped holder classifications differ")
	}
	if supply.String() != e.OriginalSupply || totals.total.String() != e.BalanceSum || totals.retained.String() != e.RemainingSupply || totals.native.String() != e.MigratedNative || totals.retained.Cmp(ref.WrappedSupplyWei.ToBig()) != 0 || !maps.Equal(source.slots, base.slots) {
		return errors.New("wrapped source balances, conversion accounting or surviving storage differ")
	}
	return nil
}

type wrappedTotals struct {
	total, native, retained, self               big.Int
	eoas, convertedContracts, retainedContracts uint64
}

func (w *wrappedTotals) apply(holder WrappedHolder, slot common.Hash, amount *big.Int, source wrappedInventory, old, converted map[common.Hash]migrationAccount) error {
	key := crypto.Keccak256Hash(holder.Address[:])
	w.total.Add(&w.total, amount)
	if holder.Retain {
		account, ok := old[key]
		if holder.Address != wrappedMetis && converted[key].Balance != account.Balance {
			return errors.New("retained wrapped holder native balance differs")
		}
		if !ok || account.CodeHash == types.EmptyCodeHash {
			return errors.New("retained wrapped holder must be a source contract")
		}
		if holder.Address == wrappedMetis {
			w.self.Set(amount)
		} else {
			w.retainedContracts++
		}
		w.retained.Add(&w.retained, amount)
	} else {
		account := converted[key]
		if holder.Address == wrappedMetis || account.Balance.ToBig().Cmp(amount) != 0 {
			return errors.New("native-only holder credit differs")
		}
		if account, exists := old[key]; exists && account.CodeHash != types.EmptyCodeHash {
			w.convertedContracts++
		} else {
			w.eoas++
		}
		w.native.Add(&w.native, amount)
		delete(source.slots, slot)
	}
	return nil
}

// MigrationPrincipal identifies an already accepted principal obligation by its audited
// identity. Its position in Principals supplies the new Hub sequence starting at one.
type MigrationPrincipal struct {
	ID                           common.Hash
	Entity, AmountGwei, MatureAt uint64
	Applicant, Recipient         common.Address
}

// MigrationClaim retains the earning beneficiary and, for sequencer rewards, its stable index.
type MigrationClaim struct {
	Kind           state.Kind
	SequencerIndex uint64
	Beneficiary    common.Address
	AmountGwei     uint64
}

func (c MigrationClaim) put(tree *state.Tree, network common.Hash) (Record, error) {
	key := state.RewardKey{Kind: c.Kind, Index: c.SequencerIndex, Beneficiary: state.Address(c.Beneficiary)}
	if c.AmountGwei == 0 || c.Beneficiary == (common.Address{}) {
		return Record{}, errors.New("invalid migrated claim")
	}
	if _, exists, err := tree.Get(key); err != nil || exists {
		return Record{}, errors.New("invalid or duplicate historical claim identity")
	}
	value := state.Reward{Total: *uint256.NewInt(c.AmountGwei)}
	if err := tree.Put(key, value); err != nil {
		return Record{}, err
	}
	encoded, err := codec.MarshalSSZ(&value)
	if err != nil {
		return Record{}, err
	}
	var identity []byte
	if c.Kind == state.SequencerRewardClaimable {
		identity = binary.LittleEndian.AppendUint64(nil, c.SequencerIndex)
	}
	identity = append(identity, c.Beneficiary[:]...)
	path, err := key.Path(protocol.NetworkInstanceID(network))
	return Record{Namespace: uint16(c.Kind), Key: identity, Value: encoded, ValueRoot: sha256.Sum256(encoded), Path: common.Hash(path)}, err
}

type migrationAccount struct {
	Nonce                 uint64
	Balance               uint256.Int
	CodeHash, StorageRoot common.Hash
}

func (a *migrationAccount) storageRoot() common.Hash {
	if a == nil {
		return types.EmptyRootHash
	}
	return a.StorageRoot
}

type migrationDisposition struct {
	Address                  common.Address
	Reason, ApprovalRef      string
	Source, Baseline, Target *migrationAccount
	ChangedKeys              []migrationSlotChange `json:",omitempty"`
	Funding                  []fundingAllocation   `json:",omitempty"`
}

// Key is the storage trie key already hashed by the producer.
type migrationSlotChange struct {
	Key, Source, Baseline, Target common.Hash
}

func (d migrationDisposition) verifyStorage(td *triedb.Database, root, owner common.Hash) error {
	source, baseline, target := d.Source.storageRoot(), d.Baseline.storageRoot(), d.Target.storageRoot()
	if len(d.ChangedKeys) == 0 {
		if source != baseline || baseline != target {
			return errors.New("missing changed storage keys")
		}
		return nil
	}
	t, err := trie.New(trie.StorageTrieID(root, owner, target), td)
	if err != nil {
		return err
	}
	// Rewind the declared changes from the authenticated target. Matching both
	// earlier roots also proves that no undeclared slot changed.
	old, base := t.Copy(), t.Copy()
	seen := make(map[common.Hash]bool, len(d.ChangedKeys))
	for _, c := range d.ChangedKeys {
		if seen[c.Key] || (c.Source == c.Baseline && c.Baseline == c.Target) {
			return errors.New("duplicate or unchanged storage key")
		}
		seen[c.Key] = true
		actual, err := t.Get(c.Key[:])
		if err != nil {
			return err
		}
		if !bytes.Equal(actual, migrationStorageRLP(c.Target)) {
			return errors.New("target storage word differs")
		}
		if err := old.Update(c.Key[:], migrationStorageRLP(c.Source)); err != nil {
			return err
		}
		if err := base.Update(c.Key[:], migrationStorageRLP(c.Baseline)); err != nil {
			return err
		}
	}
	if old.Hash() != source || base.Hash() != baseline {
		return errors.New("changed storage keys do not reproduce approved roots")
	}
	return nil
}

func migrationStorageRLP(word common.Hash) []byte {
	if word == (common.Hash{}) {
		return nil // Update with an empty value removes the slot.
	}
	value, _ := rlp.EncodeToBytes(common.TrimLeftZeroes(word[:]))
	return value
}

type fundingDestination struct {
	Class       string
	Entity      uint64         `json:",omitempty"`
	Beneficiary common.Address `json:",omitzero"`
	PrincipalID common.Hash    `json:",omitzero"`
}
type fundingAllocation struct {
	fundingDestination
	AmountGwei uint64
}

func (m Manifest) fundingLiabilities() map[fundingDestination]uint64 {
	liabilities := map[fundingDestination]uint64{{Class: "reward-pool"}: m.RewardPoolGwei}
	for j, member := range m.Sequencers {
		liabilities[fundingDestination{Class: "bond", Entity: uint64(j + 1), Beneficiary: member.Owner}] = member.BondGwei
	}
	for _, p := range m.Migration.Principals {
		liabilities[fundingDestination{Class: "unpaid-principal", Entity: p.Entity, Beneficiary: p.Recipient, PrincipalID: p.ID}] = p.AmountGwei
	}
	for _, c := range m.Migration.Claims {
		class := "validator-bid"
		if c.Kind == state.SequencerRewardClaimable {
			class = "sequencer-reward"
		}
		liabilities[fundingDestination{Class: class, Entity: c.SequencerIndex, Beneficiary: c.Beneficiary}] = c.AmountGwei
	}
	return liabilities
}

type migrationImage struct {
	directory  string
	block      *types.Block
	accounts   map[common.Hash]migrationAccount
	artifacts  string
	codeHashes map[common.Address]common.Hash
}

func readMigrationInventory(directory string, ref FinalMigrationManifest, baseline bool, wrapped *wrappedInventory, addresses map[common.Hash]common.Address) (map[common.Hash]migrationAccount, error) {
	name := "source.l2state"
	if baseline {
		name = "baseline.l2state"
	}
	file, err := os.DirFS(directory).Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	r, err := statefile.NewReader(context.Background(), file)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	h := r.Header()
	if h.Header.Hash() != ref.SourceBlockHash || h.Metadata.ToolVersion != ref.ToolVersion || h.Metadata.Genesis != ref.SourceGenesis || !h.Header.Number.IsUint64() || h.Header.Number.Uint64() != ref.SourceHeight || h.Header.Time != ref.SourceFinalTimestamp || (h.Metadata.IndexVersion == 1) != baseline {
		return nil, fmt.Errorf("%s: migration source identity differs", name)
	}
	if h.Header.Root != ref.LegacySourceRoot {
		return nil, fmt.Errorf("%s: historical state root differs", name)
	}
	wrapped.slots = make(map[common.Hash]common.Hash)
	inventory := make(map[common.Hash]migrationAccount)
	// The source token uses ERC20 balance mapping slot zero. Opening all
	// declared holders against its total supply establishes completeness.
	l2ethBalances := make(map[common.Hash]bool)
	l2ethTotal := new(big.Int)
	if !baseline {
		for _, addr := range ref.L2ETHHolders {
			key := legacyBalanceTrieKey(addr)
			if l2ethBalances[key] {
				return nil, errors.New("duplicate L2ETH holder")
			}
			l2ethBalances[key] = true
		}
	}
	l2ethSupply, err := readInventoryAccounts(r, baseline, wrapped, addresses, inventory, l2ethBalances, l2ethTotal)
	if err != nil {
		return nil, err
	}
	s, err := r.Result()
	if err != nil {
		return nil, err
	}
	if baseline && s.FinalStateRoot != ref.L2StateFinalRoot {
		return nil, errors.New("migration baseline root differs")
	}
	if !baseline && (len(l2ethBalances) != 0 || l2ethTotal.Cmp(l2ethSupply.Big()) != 0 || l2ethSupply.Big().Cmp(ref.L2ETHSupplyWei.ToBig()) != 0) {
		return nil, errors.New("L2ETH holder inventory differs from supply")
	}
	wrapped.conversion = s.Conversion
	return inventory, nil
}

func readInventoryAccounts(r *statefile.Reader, baseline bool, wrapped *wrappedInventory, addresses map[common.Hash]common.Address, inventory map[common.Hash]migrationAccount, l2ethBalances map[common.Hash]bool, l2ethTotal *big.Int) (l2ethSupply common.Hash, err error) {
	var a statefile.Account
	for {
		record, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return l2ethSupply, err
		}
		switch record.Kind {
		case statefile.AccountStart:
			a = record.Account
		case statefile.StorageEntry:
			if !baseline && a.Address == systemAddresses.L2ETH && common.Hash(record.Storage.Key) == legacyTotalSupplyTrieKey {
				l2ethSupply = record.Storage.Value
			}
			if a.Address == systemAddresses.L2ETH && l2ethBalances[common.Hash(record.Storage.Key)] {
				l2ethTotal.Add(l2ethTotal, record.Storage.Value.Big())
				delete(l2ethBalances, common.Hash(record.Storage.Key))
			}
			if a.Address == wrappedMetis {
				wrapped.slots[common.Hash(record.Storage.Key)] = record.Storage.Value
			}
		case statefile.AccountEnd:
			key := crypto.Keccak256Hash(a.Address[:])
			addresses[key] = a.Address
			inventory[key] = migrationAccount{a.Nonce, *uint256.MustFromBig(a.Balance), a.CodeHash, record.StorageRoot}
		}
	}
	return l2ethSupply, nil
}

// Walk only the reachable trie and its referenced code. Rehash every standalone node,
// even for hash-keyed databases: the database key is not proof of the stored bytes.
func walkMigrationState(directory string, root common.Hash, scheme string, stateDest, codeDest ethdb.KeyValueWriter, visit func(common.Hash, migrationAccount) error) error {
	kv, err := pebble.New(filepath.Join(directory, "target-state"), 16, 16, "", true)
	if err != nil {
		return err
	}
	db := rawdb.NewDatabase(kv)
	defer func() { _ = db.Close() }()
	td := triedb.NewDatabase(db, triedb.HashDefaults)
	defer func() { _ = td.Close() }()
	reader := migrationTrieReader{td, stateDest, scheme}
	return reader.walk(trie.StateTrieID(root), func(owner common.Hash, value []byte) error {
		var a types.StateAccount
		if err := rlp.DecodeBytes(value, &a); err != nil {
			return err
		}
		if a.Balance == nil || len(a.CodeHash) != common.HashLength || a.Root == (common.Hash{}) {
			return errors.New("invalid migration account")
		}
		codeHash := common.BytesToHash(a.CodeHash)
		if codeHash != types.EmptyCodeHash {
			code := rawdb.ReadCode(db, codeHash)
			if crypto.Keccak256Hash(code) != codeHash {
				return errors.New("migration bytecode missing or corrupt")
			}
			if codeDest != nil {
				rawdb.WriteCode(codeDest, codeHash, code)
			}
		}
		if stateDest != nil && scheme == rawdb.PathScheme {
			rawdb.WriteAccountSnapshot(stateDest, owner, types.SlimAccountRLP(a))
		}
		if err := reader.copyStorage(root, owner, a.Root); err != nil {
			return err
		}
		return visit(owner, migrationAccount{a.Nonce, *a.Balance, codeHash, a.Root})
	})
}

type migrationTrieReader struct {
	td        *triedb.Database
	stateDest ethdb.KeyValueWriter
	scheme    string
}

func (r migrationTrieReader) walk(id *trie.ID, leaf func(common.Hash, []byte) error) error {
	t, err := trie.New(id, r.td)
	if err != nil {
		return err
	}
	it, err := t.NodeIterator(nil)
	if err != nil {
		return err
	}
	for it.Next(true) {
		if h := it.Hash(); h != (common.Hash{}) {
			blob := it.NodeBlob()
			if crypto.Keccak256Hash(blob) != h {
				return errors.New("migration trie node hash differs")
			}
			if r.stateDest != nil {
				rawdb.WriteTrieNode(r.stateDest, id.Owner, it.Path(), h, blob, r.scheme)
			}
		}
		if it.Leaf() {
			if len(it.LeafKey()) != common.HashLength {
				return errors.New("invalid migration trie key")
			}
			if err := leaf(common.BytesToHash(it.LeafKey()), it.LeafBlob()); err != nil {
				return err
			}
		}
	}
	return it.Error()
}

func (r migrationTrieReader) copyStorage(root, owner, storageRoot common.Hash) error {
	return r.walk(trie.StorageTrieID(root, owner, storageRoot), func(key common.Hash, value []byte) error {
		var word []byte
		if err := rlp.DecodeBytes(value, &word); err != nil || len(word) == 0 || len(word) > 32 || word[0] == 0 {
			return errors.New("invalid migration storage word")
		}
		if r.stateDest != nil && r.scheme == rawdb.PathScheme {
			rawdb.WriteStorageSnapshot(r.stateDest, owner, key, value)
		}
		return nil
	})
}

func loadMigration(directory string, m Manifest, el *core.Genesis, expected map[common.Address]common.Hash, installed bool) (*migrationImage, error) {
	ref := *m.Migration
	commit, decodeErr := hex.DecodeString(ref.ToolCommit)
	if ref.SourceFreezeRef == "" || ref.BridgeClosureAcceptanceRef == "" || ref.ChainIDRiskDispositionRef == "" || ref.WrappedSupplyWei == nil || ref.L2ETHSupplyWei == nil || ref.SourceChainID != m.ChainID || ref.SourceHeight == 0 || ref.SourceHeight != el.Number || ref.SourceFinalTimestamp > el.Timestamp || ref.SourceGenesis == m.Instance || decodeErr != nil || len(commit) != 20 || ref.WrappedMetisCodeHash == (common.Hash{}) {
		return nil, errors.New("invalid migration manifest identity")
	}
	receipt, err := fs.ReadFile(os.DirFS(directory), "state-delta.json")
	if err != nil {
		return nil, err
	}
	if crypto.Keccak256Hash(receipt) != ref.StateDeltaReceipt {
		return nil, errors.New("migration delta receipt differs")
	}
	original := el.ToBlock()
	header := original.Header()
	header.Root = ref.TargetExecutionGenesisRoot
	block := types.NewBlockWithHeader(header).WithBody(*original.Body())
	if block.Hash() == ref.SourceBlockHash {
		return nil, errors.New("execution genesis aliases source block")
	}
	if installed {
		return &migrationImage{directory: directory, block: block}, nil
	}
	addresses := map[common.Hash]common.Address{}
	var oldWrapped, convertedWrapped wrappedInventory
	source, err := readMigrationInventory(directory, ref, false, &oldWrapped, addresses)
	if err != nil {
		return nil, err
	}
	base, err := readMigrationInventory(directory, ref, true, &convertedWrapped, addresses)
	if err != nil {
		return nil, err
	}
	if err := ref.checkWrappedConversion(oldWrapped, convertedWrapped, source, base); err != nil {
		return nil, err
	}
	var changes []migrationDisposition
	decoder := json.NewDecoder(bytes.NewReader(receipt))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&changes); err != nil {
		return nil, err
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errors.New("trailing migration disposition data")
	}
	target := map[common.Hash]migrationAccount{}
	total := new(big.Int)
	err = walkMigrationState(directory, ref.TargetExecutionGenesisRoot, rawdb.HashScheme, nil, nil, func(k common.Hash, a migrationAccount) error {
		target[k] = a
		total.Add(total, a.Balance.ToBig())
		return nil
	})
	if err != nil {
		return nil, err
	}
	inv := migrationInventories{source, base, target, map[common.Hash]bool{}}
	funded := new(big.Int)
	remaining := m.fundingLiabilities()
	kv, err := pebble.New(filepath.Join(directory, "target-state"), 16, 16, "", true)
	if err != nil {
		return nil, err
	}
	db := rawdb.NewDatabase(kv)
	defer func() { _ = db.Close() }()
	td := triedb.NewDatabase(db, triedb.HashDefaults)
	defer func() { _ = td.Close() }()
	if err := inv.verifyChanges(td, ref.TargetExecutionGenesisRoot, changes, addresses, remaining, funded); err != nil {
		return nil, err
	}
	if err := inv.checkUndeclared(); err != nil {
		return nil, err
	}
	if err := inv.checkSupply(m, total, funded); err != nil {
		return nil, err
	}
	if err := inv.checkSystemAccounts(el, expected, ref); err != nil {
		return nil, err
	}
	hashes := make(map[common.Address]common.Hash)
	for key, a := range target {
		if a.CodeHash != types.EmptyCodeHash {
			hashes[addresses[key]] = a.CodeHash
		}
	}
	return &migrationImage{directory: directory, block: block, accounts: target, codeHashes: hashes}, nil
}

type migrationInventories struct {
	source, base, target map[common.Hash]migrationAccount
	approved             map[common.Hash]bool
}

func (d migrationDisposition) chargeFunding(before, after migrationAccount, remaining map[fundingDestination]uint64, funded *big.Int) error {
	if len(d.Funding) == 0 {
		return nil
	}
	debit := new(big.Int)
	for _, f := range d.Funding {
		if f.AmountGwei == 0 || remaining[f.fundingDestination] < f.AmountGwei {
			return errors.New("unapproved consensus funding destination")
		}
		remaining[f.fundingDestination] -= f.AmountGwei
		debit.Add(debit, wei(f.AmountGwei))
	}

	if new(big.Int).Sub(before.Balance.ToBig(), after.Balance.ToBig()).Cmp(debit) != 0 {
		return errors.New("consensus funding debit differs")
	}
	funded.Add(funded, debit)
	return nil
}

func (v migrationInventories) verifyChanges(td *triedb.Database, root common.Hash, changes []migrationDisposition, addresses map[common.Hash]common.Address, remaining map[fundingDestination]uint64, funded *big.Int) error {
	matches := func(inventory map[common.Hash]migrationAccount, k common.Hash, want *migrationAccount) bool {
		a, ok := inventory[k]
		if want == nil {
			return !ok
		}
		return ok && a == *want
	}
	for _, d := range changes {
		key := crypto.Keccak256Hash(d.Address[:])
		if d.ApprovalRef == "" || d.Reason == "" || v.approved[key] || !matches(v.source, key, d.Source) || !matches(v.base, key, d.Baseline) || !matches(v.target, key, d.Target) {
			return fmt.Errorf("legacy disposition differs at %s", d.Address)
		}
		if err := d.verifyStorage(td, root, key); err != nil {
			return fmt.Errorf("legacy disposition at %s: %w", d.Address, err)
		}
		v.approved[key] = true
		addresses[key] = d.Address
		if err := d.chargeFunding(v.base[key], v.target[key], remaining, funded); err != nil {
			return err
		}
	}
	return nil
}

func (v migrationInventories) checkUndeclared() error {
	for _, inv := range []map[common.Hash]migrationAccount{v.source, v.base, v.target} {
		for key := range inv {
			if !v.approved[key] && (v.source[key] != v.base[key] || v.base[key] != v.target[key]) {
				return errors.New("migration account change lacks approval")
			}
		}
	}
	return nil
}

func (v migrationInventories) checkSupply(m Manifest, total, funded *big.Int) error {
	ref := m.Migration
	baseTotal := new(big.Int)
	for _, a := range v.base {
		baseTotal.Add(baseTotal, a.Balance.ToBig())
	}
	if ref.AuthorizedNativeSupplyDeltaWei != nil {
		baseTotal.Add(baseTotal, ref.AuthorizedNativeSupplyDeltaWei)
	}
	if baseTotal.Cmp(wei(m.SupplyGwei)) != 0 {
		return errors.New("migrated baseline native supply differs")
	}
	custody := wei(m.RewardPoolGwei)
	for _, p := range ref.Principals {
		custody.Add(custody, wei(p.AmountGwei))
	}
	for _, c := range ref.Claims {
		custody.Add(custody, wei(c.AmountGwei))
	}
	for _, token := range ref.PreservedTokens {
		k := crypto.Keccak256Hash(token[:])
		a, exists := v.source[k]
		if !exists || a.CodeHash == types.EmptyCodeHash || !v.approved[k] || a != v.target[k] || a != v.base[k] {
			return fmt.Errorf("historical token differs at %s", token)
		}
	}

	for _, member := range m.Sequencers {
		custody.Add(custody, wei(member.BondGwei))
	}
	if custody.Cmp(funded) != 0 || total.Add(total, custody).Cmp(wei(m.SupplyGwei)) != 0 {
		return errors.New("migration funding or native supply differs")
	}
	return nil
}

func (v migrationInventories) checkSystemAccounts(el *core.Genesis, expected map[common.Address]common.Hash, ref FinalMigrationManifest) error {
	for address, account := range el.Alloc {
		key := crypto.Keccak256Hash(address[:])
		got := v.target[key]
		storageRoot := expected[address]
		historicalLayout := address == systemAddresses.L2ETH || address == legacyController
		if historicalLayout {
			if a, ok := v.source[key]; !ok || a.CodeHash == types.EmptyCodeHash || !v.approved[key] {
				return fmt.Errorf("missing historical disposition for %s", address)
			}
			storageRoot = v.source[key].StorageRoot
			account.Nonce = v.source[key].Nonce
		}
		if got.CodeHash != crypto.Keccak256Hash(account.Code) || got.StorageRoot != storageRoot || got.Nonce != account.Nonce || (!historicalLayout && got.Balance.ToBig().Cmp(account.Balance) != 0) {
			return fmt.Errorf("migration system account differs at %s", address)
		}
	}
	wk := crypto.Keccak256Hash(wrappedMetis[:])
	wrapped := v.target[wk]
	if a, ok := v.source[wk]; !ok || a.CodeHash == types.EmptyCodeHash || v.base[wk] != wrapped || !wrapped.Balance.Eq(ref.WrappedSupplyWei) || !v.approved[wk] || v.target[wk].CodeHash != ref.WrappedMetisCodeHash {
		return errors.New("WrappedMetis disposition differs")
	}
	return nil
}

// verifyInstalled reads the installed MPT rather than the source database or its flat-state cache.
func (i *migrationImage) verifyInstalled(td *triedb.Database, db ethdb.Database) error {
	root := i.block.Root()
	accounts, err := trie.NewStateTrie(trie.StateTrieID(root), td)
	if err != nil {
		return err
	}
	for owner, want := range i.accounts {
		got, err := accounts.GetAccountByHash(owner)
		if err != nil {
			return err
		}
		if got == nil || want != (migrationAccount{got.Nonce, *got.Balance, common.BytesToHash(got.CodeHash), got.Root}) {
			return errors.New("installed migration account differs")
		}
		if crypto.Keccak256Hash(rawdb.ReadCode(db, want.CodeHash)) != want.CodeHash {
			return errors.New("installed migration code differs")
		}
		if err := verifyInstalledStorage(td, root, owner, got.Root); err != nil {
			return err
		}
	}
	return nil
}

func verifyInstalledStorage(td *triedb.Database, root, owner, storageRoot common.Hash) error {
	t, err := trie.New(trie.StorageTrieID(root, owner, storageRoot), td)
	if err != nil {
		return err
	}
	it, err := t.NodeIterator(nil)
	if err != nil {
		return err
	}
	for it.Next(true) {
		if h := it.Hash(); h != (common.Hash{}) && crypto.Keccak256Hash(it.NodeBlob()) != h {
			return errors.New("installed migration storage differs")
		}
	}
	return it.Error()
}

// PublishMigration copies the reachable sealed MPT into a new offline network. The
// supplied dual commitments are checked in the staging directory before publication.
func PublishMigration(candidate, destination, artifacts string) error {
	if _, err := os.Lstat(destination); err == nil {
		return errors.New("migration network already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(destination), ".migration-network-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	source := os.DirFS(candidate)
	dest, err := os.OpenRoot(tmp)
	if err != nil {
		return err
	}
	defer func() { _ = dest.Close() }()
	for _, name := range []string{"manifest.json", "commitments.json", "authority.json", "evidence.json", "state-delta.json", "source.l2state", "baseline.l2state"} {
		from, err := source.Open(name)
		if err != nil {
			return err
		}
		to, err := dest.Create(name)
		if err != nil {
			_ = from.Close()
			return err
		}
		_, err = io.Copy(to, from)
		if err = errors.Join(err, to.Close(), from.Close()); err != nil {
			return err
		}
	}
	m, err := ReadManifest(filepath.Join(tmp, "manifest.json"))
	if err != nil {
		return err
	}
	if m.Migration == nil {
		return errors.New("missing migration manifest")
	}
	db, err := pebble.New(filepath.Join(tmp, "target-state"), 16, 16, "", false)
	if err != nil {
		return err
	}
	err = walkMigrationState(candidate, m.Migration.TargetExecutionGenesisRoot, rawdb.HashScheme, db, db, func(common.Hash, migrationAccount) error { return nil })
	if err = errors.Join(err, db.Close()); err != nil {
		return err
	}
	if _, err := BuildApproved(tmp, artifacts); err != nil {
		return err
	}
	return os.Rename(tmp, destination)
}
