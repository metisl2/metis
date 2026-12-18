package genesis

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	evmstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/ethereum/go-ethereum/triedb/pathdb"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

type Image struct {
	fresh       *freshState
	migration   *migrationImage
	forks       execution.HubForks
	Commitments Commitments
	Records     []Record
	// Execution carries chain rules and header inputs. Packaged states live in the verified trie.
	Execution         *core.Genesis
	manifest          Manifest
	origin            origin
	anchor            l1source.Anchor
	originStorageRoot common.Hash
	authority         l1source.Authority
}

// BuildApproved builds the image and checks it against the selected source archive.
func BuildApproved(network, artifacts string) (*Image, error) {
	img, err := BuildNetwork(network, artifacts)
	if err != nil {
		return nil, err
	}
	if err = img.CheckCommitments(filepath.Join(network, "commitments.json")); err != nil {
		return nil, err
	}
	return img, nil
}

func (i *Image) CheckCommitments(path string) error {
	expected, err := jsonfile.Read[Commitments](path)
	if err != nil {
		return err
	}
	if expected != i.Commitments {
		return errors.New("expected genesis commitments differ")
	}
	return nil
}

// BuildInstalled authenticates an offline-approved network for restart, including the
// receipt retained alongside its manifest. Installation always requires a full image.
func BuildInstalled(network, artifacts string) (*Image, error) {
	img, err := buildImage(filepath.Join(network, "manifest.json"), filepath.Join(network, "authority.json"), filepath.Join(network, "evidence.json"), artifacts, true, network)
	if err != nil {
		return nil, err
	}
	if err = img.CheckCommitments(filepath.Join(network, "commitments.json")); err != nil {
		return nil, err
	}
	return img, nil
}

// BuildNetwork rebuilds the candidate from one selected network directory.
func BuildNetwork(network, artifacts string) (*Image, error) {
	if network == "" {
		return nil, errors.New("network directory required")
	}
	return buildImage(filepath.Join(network, "manifest.json"), filepath.Join(network, "authority.json"), filepath.Join(network, "evidence.json"), artifacts, false, network)
}

func ReadManifest(manifest string) (Manifest, error) {
	input, err := os.ReadFile(manifest) // #nosec G304 -- user-selected genesis manifest.
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&m); err != nil {
		if invalid, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && invalid.Field == "Economics" {
			return Manifest{}, fmt.Errorf("invalid Economics.SlashGwei container: %w", err)
		}
		return Manifest{}, err
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return Manifest{}, errors.New("trailing manifest data")
	}
	var required struct {
		Economics       *struct{ SlashGwei *uint64 }
		MaxBondBoostBPS *uint64
		Sequencers      []struct{ BidBalanceGwei *uint64 }
		Migration       *struct{ Principals []struct{ Entity *uint64 } }
	}
	if err = json.Unmarshal(input, &required); err != nil {
		return Manifest{}, err
	}
	if required.Economics == nil || required.Economics.SlashGwei == nil {
		return Manifest{}, errors.New("missing Economics.SlashGwei")
	}
	if required.MaxBondBoostBPS == nil {
		return Manifest{}, errors.New("missing auction boost")
	}
	for _, row := range required.Sequencers {
		if row.BidBalanceGwei == nil {
			return Manifest{}, errors.New("missing sequencer bid balance")
		}
	}
	if required.Migration != nil {
		for _, row := range required.Migration.Principals {
			if row.Entity == nil {
				return Manifest{}, errors.New("missing principal entity")
			}
		}
	}
	return m, nil
}

func Build(manifest, authority, evidence, artifacts string) (*Image, error) {
	return buildImage(manifest, authority, evidence, artifacts, false, "")
}

func buildImage(manifest, authority, evidence, artifacts string, installed bool, packageDir string) (*Image, error) {
	m, err := ReadManifest(manifest)
	if err != nil {
		return nil, err
	}
	if m.ExecutionProfileID != development.ExecutionProfileID {
		return nil, fmt.Errorf("unsupported execution profile %s", m.ExecutionProfileID)
	}
	auth, anchor, err := authenticateOrigin(authority, evidence)
	if err != nil {
		return nil, err
	}
	if m.GenericBridge != nil {
		if auth.Chain.ChainID.Cmp(new(big.Int).SetUint64(m.GenericBridge.L1ChainID)) != 0 {
			return nil, errors.New("bridge L1 chain ID differs from authenticated Ethereum authority")
		}
		if err = m.GenericBridge.validate(m); err != nil {
			return nil, err
		}
	}
	rows, root, err := native(m, anchor, auth)
	if err != nil {
		return nil, err
	}
	img := &Image{Records: rows, manifest: m, origin: projection(anchor, auth), anchor: anchor, authority: auth}
	block, err := img.loadExecution(filepath.Dir(manifest), artifacts, packageDir, installed)
	if err != nil {
		return nil, err
	}
	c := Commitments{ConsensusStateRoot: root, ExecutionStateRoot: block.Root(), ExecutionBlockHash: block.Hash()}
	if m.Migration != nil {
		data, err := json.Marshal(m.Migration)
		if err != nil {
			return nil, err
		}
		c.MigrationManifestHash = crypto.Keccak256Hash(data)
	}
	configRoot, err := protocol.HashTreeRoot(&development.ExecutionConfig)
	if err != nil {
		return nil, err
	}
	c.GenesisBlockID, err = headerID(m, c, configRoot)
	img.Commitments = c
	if err != nil {
		return nil, err
	}
	if img.migration != nil && !installed {
		if err := img.verifyMigrationContracts(); err != nil {
			return nil, err
		}
	}
	return img, nil
}

func (i *Image) loadExecution(directory, artifacts, packageDir string, installed bool) (*types.Block, error) {
	m := i.manifest
	var err error
	if m.Migration == nil && packageDir != "" {
		i.Execution = executionTemplate(m, i.origin)
		i.fresh, err = openFresh(filepath.Join(packageDir, executionDump), i.Execution, m.GenericBridge)
		if err != nil {
			return nil, err
		}
		i.forks, err = i.fresh.hubForks(m)
		i.originStorageRoot = i.fresh.roots[systemAddresses.L1Origin]
		return i.fresh.block, err
	}
	i.forks, err = loadForks(artifacts, m.HubUpgrades)
	if err != nil {
		return nil, err
	}
	i.Execution, err = executionGenesis(m, i.origin, artifacts)
	if err != nil {
		return nil, err
	}
	var block *types.Block
	block, i.originStorageRoot, i.migration, err = buildExecutionOrigin(directory, artifacts, m, i.Execution, installed)
	return block, err
}

func authenticateOrigin(authority, evidence string) (l1source.Authority, l1source.Anchor, error) {
	auth, err := jsonfile.Read[l1source.Authority](authority)
	if err != nil {
		return l1source.Authority{}, l1source.Anchor{}, err
	}
	proof, err := jsonfile.Read[l1source.Evidence](evidence)
	if err != nil {
		return l1source.Authority{}, l1source.Anchor{}, err
	}
	anchor, err := l1source.Authenticate(auth, proof)
	if err != nil {
		return l1source.Authority{}, l1source.Anchor{}, err
	}
	return auth, anchor, nil
}

func buildExecutionOrigin(directory, artifacts string, m Manifest, el *core.Genesis, installed bool) (*types.Block, common.Hash, *migrationImage, error) {
	disk := rawdb.NewMemoryDatabase()
	defer func() { _ = disk.Close() }()
	td := triedb.NewDatabase(disk, &triedb.Config{PathDB: pathdb.Defaults})
	defer func() { _ = td.Close() }()
	block, err := commitExecutionGenesis(el, disk, td)
	if err != nil {
		return nil, common.Hash{}, nil, err
	}
	db, err := evmstate.New(block.Root(), evmstate.NewDatabase(td, evmstate.NewCodeDB(disk)))
	if err != nil {
		return nil, common.Hash{}, nil, err
	}
	originRoot := db.GetStorageRoot(systemAddresses.L1Origin)
	if err := db.Error(); err != nil {
		return nil, common.Hash{}, nil, err
	}
	var migration *migrationImage
	if m.Migration != nil {
		expected := make(map[common.Address]common.Hash)
		for addr := range el.Alloc {
			expected[addr] = db.GetStorageRoot(addr)
		}
		if err := db.Error(); err != nil {
			return nil, common.Hash{}, nil, err
		}
		migration, err = loadMigration(directory, m, el, expected, installed)
		if err != nil {
			return nil, common.Hash{}, nil, err
		}
		migration.artifacts = artifacts
		block = migration.block
	}
	return block, originRoot, migration, nil
}

func (img *Image) verifyMigrationContracts() (retErr error) {
	migration, el, block := img.migration, img.Execution, img.migration.block
	if err := img.manifest.verifyMappingApprovals(migration.artifacts, img.origin.EthereumNetworkIdentity, crypto.Keccak256Hash(el.Alloc[legacyController].Code), migration.accounts); err != nil {
		return err
	}
	kv, err := pebble.New(filepath.Join(migration.directory, "target-state"), 16, 16, "", true)
	if err != nil {
		return err
	}
	sealed := rawdb.NewDatabase(kv)
	defer func() { retErr = errors.Join(retErr, sealed.Close()) }()
	trieDB := triedb.NewDatabase(sealed, triedb.HashDefaults)
	defer func() { retErr = errors.Join(retErr, trieDB.Close()) }()
	stateDB, err := evmstate.New(block.Root(), evmstate.NewDatabase(trieDB, evmstate.NewCodeDB(sealed)))
	if err != nil {
		return err
	}
	return img.checkContracts(&runtime.Config{ChainConfig: el.Config, State: stateDB, Time: block.Time(), BlockNumber: block.Number()})
}

func (i *Image) executionAccounts() types.GenesisAlloc {
	if i.fresh != nil {
		return i.fresh.accounts
	}
	return i.Execution.Alloc
}

// FreshExecutionAccount returns the fresh allocation's scalar fields and code.
// Migration images and unallocated addresses return the zero account.
func (i *Image) FreshExecutionAccount(addr common.Address) types.Account {
	if i.migration != nil {
		return types.Account{}
	}
	return i.executionAccounts()[addr]
}

// CodeHashes returns the runtimes installed in the approved target state.
func (i *Image) CodeHashes() map[common.Address]common.Hash {
	if i.migration != nil {
		return i.migration.codeHashes
	}
	hashes := make(map[common.Address]common.Hash)
	for addr, a := range i.executionAccounts() {
		if len(a.Code) > 0 {
			hashes[addr] = crypto.Keccak256Hash(a.Code)
		}
	}
	return hashes
}

// BidState reconstructs the member and custody ledgers at the approved Genesis root.
func (i *Image) BidState() (state.BidState, error) {
	m := i.manifest
	tree := state.New(protocol.NetworkInstanceID(m.Instance))
	if err := i.restoreNativeTree(tree); err != nil {
		return state.BidState{}, err
	}
	if common.Hash(tree.Root()) != i.Commitments.ConsensusStateRoot {
		return state.BidState{}, errors.New("native genesis root mismatch")
	}
	config := state.NativeConfig{
		Execution:        development.ExecutionParameters,
		DA:               m.DA,
		Delay:            m.Economics.WithdrawalDelaySeconds,
		KeyRevealTimeout: m.Economics.KeyRevealTimeout,
		ValidatorKey:     m.Validator.signingKey().Record(protocol.NetworkInstanceID(m.Instance)),
		MinBond:          m.MinBondGwei,
		MaxBid:           m.MaxBidGwei, MaxBondGwei: m.MaxBondGwei, MaxBondBoostBPS: m.MaxBondBoostBPS, Registered: m.registration(), LastSequencerIndex: uint64(len(m.Sequencers)) - 1,
		Validator:   state.Address(m.Validator.Beneficiary),
		FixedReward: m.Economics.FixedRewardGwei,
		SlashGwei:   m.Economics.SlashGwei,
		JailSeconds: m.Economics.JailSeconds,
	}
	s := state.BidState{Tree: *tree, Members: make(map[uint64]state.Member), NativeConfig: config}
	s.Custody.RewardPoolGwei = m.RewardPoolGwei
	pending := make(map[uint64]uint64)
	if m.Migration != nil {
		for _, p := range m.Migration.Principals {
			pending[p.Entity] += p.AmountGwei
			s.Custody.UnpaidPrincipalGwei += p.AmountGwei
			s.ConsumedSequence++
			if p.MatureAt <= i.origin.Timestamp {
				s.Ledger.Meta.Tail++
			} else {
				s.Ledger.HeapSize++
			}
		}
	}
	for i, member := range m.Sequencers {
		entity := uint64(i)
		s.Members[entity] = m.initialMember(entity, pending[entity])
		s.Custody.BondGwei += member.BondGwei
		s.Custody.BidBalanceGwei += member.BidBalanceGwei
	}
	return s, nil
}

func (i *Image) restoreNativeTree(tree *state.Tree) error {
	for _, r := range i.Records {
		if state.MemberNamespace(r.Namespace) || r.Namespace == state.KeyRecordNamespace || r.Namespace == state.RequestRecordNamespace || r.Namespace == state.PaymentItemNamespace || r.Namespace == state.HeapNodeNamespace || r.Namespace == state.PendingKeyCountNamespace || r.Namespace == state.PendingKeySequencesNamespace {
			if _, err := tree.PutLedgerValue(r.Namespace, r.Key, protocol.Hash(r.ValueRoot), r.Value); err != nil {
				return err
			}
			continue
		}
		if _, err := tree.PutTypedValue(r.Namespace, r.Key, protocol.Hash(r.ValueRoot)); err != nil {
			return err
		}
	}
	return nil
}

// FrozenExecution returns inputs authenticated by this Genesis for the initial L1 projection.
func (i *Image) FrozenExecution() execution.NormalContext {
	a := systemAddresses
	fees := execution.Fees{Treasury: a.L2Treasury, OperationsVault: a.L2OperationsVault, Price: uint256.NewInt(i.manifest.DA.Price(i.anchor.BaseFee, i.anchor.BlobFee))}
	frozen := execution.NormalContext{ExecutionGenesis: i.Execution.Number, Forks: i.forks, Fees: fees, Hub: a.L2RequestHub, Escrow: a.L2DepositEscrow, EscrowCodeHash: development.DepositEscrowCodeHash, Origin: a.L1Origin, OriginStorageRoot: i.originStorageRoot}
	if b := i.manifest.GenericBridge; b != nil {
		frozen.Outbox = a.L2Outbox
		// Build has validated both IDs and executed the matching constructor.
		d := b.domain(i.manifest, i.origin, bridge.MetisToEthereum)
		frozen.OutboxDomain, _ = d.Hash()
		if b.L2Transition.ActivationBlock != 0 {
			d.OutboxInstanceId = b.L2Transition.SuccessorInstance
			frozen.SuccessorOutboxDomain, _ = d.Hash()
			frozen.OutboxActivationE = b.L2Transition.ActivationBlock
		}
	}
	return frozen
}

func (o origin) abiBytes() []byte {
	number := func(n uint64) []byte { return common.LeftPadBytes(new(big.Int).SetUint64(n).Bytes(), 32) }
	return bytes.Join([][]byte{number(o.BlockNumber), number(o.Timestamp), o.BlockHash[:], o.StateRoot[:], o.EthereumNetworkIdentity[:], o.AuthenticationVersion[:]}, nil)
}

// fullImage reloads the approved offline inputs when a restart image is used
// for an operation requiring every target account and contract.
func (i *Image) fullImage() (*Image, error) {
	if i.migration == nil || i.migration.accounts != nil {
		return i, nil
	}
	full, err := BuildApproved(i.migration.directory, i.migration.artifacts)
	if err != nil {
		return nil, err
	}
	if full.Commitments != i.Commitments {
		return nil, errors.New("migration commitments changed since image selection")
	}
	return full, nil
}

func (i *Image) Install(dir string) error {
	i, err := i.fullImage()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// One directory rename publishes both closed databases together, including on retry.
	target := filepath.Join(dir, "genesis")
	if _, err := os.Lstat(target); err == nil {
		for _, side := range []string{"cl", "el"} {
			if _, err := os.Stat(filepath.Join(target, side)); err != nil {
				return fmt.Errorf("existing genesis missing or inaccessible %s database: %w", side, err)
			}
		}
		return errors.New("both genesis databases already exist; use verify")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.MkdirTemp(dir, ".genesis-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err = i.writeCL(filepath.Join(tmp, "cl")); err != nil {
		return err
	}
	if err = i.writeEL(tmp); err != nil {
		return err
	}
	if err = i.check(tmp, true); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}
func (i *Image) writeCL(path string) error {
	db, err := pebble.New(path, 16, 16, "", false)
	if err != nil {
		return err
	}
	rows := db.NewBatch()
	for _, r := range i.Records {
		if err = rows.Put(r.Path[:], r.Value); err != nil {
			break
		}
	}
	if err == nil {
		var meta []byte
		meta, err = json.Marshal(i.Commitments)
		if err == nil {
			err = rows.Put([]byte(storage.GenesisCommitmentsKey), meta)
		}
	}
	if err == nil {
		err = rows.Write()
	}
	rows.Close()
	if err == nil {
		keys := storage.NewPublicKeyStore(db, protocol.NetworkInstanceID(i.manifest.Instance))
		for ref, key := range i.publicKeys() {
			if err = keys.Put(ref.Algorithm, ref.KeyID, key); err != nil {
				break
			}
		}
	}
	return errors.Join(err, db.Close())
}
func (i *Image) writeEL(dir string) (err error) {
	kv, err := pebble.New(filepath.Join(dir, "el"), 16, 16, "", false)
	if err != nil {
		return err
	}
	disk := rawdb.NewDatabase(kv)
	defer func() { err = errors.Join(err, disk.Close()) }()
	stateDB, td, err := storage.OpenPathState(filepath.Join(dir, storage.InitialStateDirectory), false)
	if err != nil {
		return err
	}
	if i.migration != nil {
		// Initialize the geth freezers before seeding the persistent layer.
		if err := storage.ClosePathState(stateDB, td); err != nil {
			return err
		}
		trieKV, err := pebble.New(filepath.Join(dir, storage.InitialStateDirectory, "kv"), 16, 16, "", false)
		if err != nil {
			return err
		}
		defer func() { _ = trieKV.Close() }()
		block := i.migration.block
		if err = walkMigrationState(i.migration.directory, block.Root(), rawdb.PathScheme, trieKV, disk, func(common.Hash, migrationAccount) error { return nil }); err != nil {
			return err
		}
		rawdb.WriteSnapshotRoot(trieKV, block.Root())
		if err := writeExecutionOrigin(disk, block, i.Execution.Config, nil); err != nil {
			return err
		}
		return errors.Join(disk.SyncKeyValue(), trieKV.SyncKeyValue())
	}
	defer func() { err = errors.Join(err, storage.ClosePathState(stateDB, td)) }()
	if i.fresh != nil {
		if err = i.InstallFreshExecution(disk, td); err != nil {
			return err
		}
		return errors.Join(disk.SyncKeyValue(), stateDB.SyncKeyValue())
	}
	if _, err = commitExecutionGenesis(i.Execution, disk, td); err != nil {
		return err
	}
	for _, account := range i.executionAccounts() {
		if len(account.Code) != 0 {
			rawdb.WriteCode(disk, crypto.Keccak256Hash(account.Code), account.Code)
		}
	}
	return errors.Join(disk.SyncKeyValue(), stateDB.SyncKeyValue())
}
func (i *Image) Verify(dir string) error {
	i, err := i.fullImage()
	if err != nil {
		return err
	}
	return i.check(filepath.Join(dir, "genesis"), true)
}

// VerifyBase authenticates Genesis in databases that also contain successors and pending commits.
func (i *Image) VerifyBase(dir string) error { return i.check(filepath.Join(dir, "genesis"), false) }

// VerifyConsensusIdentity checks the approved Genesis commitment against an open CL store.
func (i *Image) VerifyConsensusIdentity(db ethdb.KeyValueReader) error {
	meta, err := db.Get([]byte(storage.GenesisCommitmentsKey))
	if err != nil {
		return err
	}
	var stored Commitments
	if err = json.Unmarshal(meta, &stored); err != nil || stored != i.Commitments {
		return errors.New("CL genesis commitments differ")
	}
	return nil
}

func (i *Image) check(path string, initial bool) error {
	cl, err := pebble.New(filepath.Join(path, "cl"), 16, 16, "", true)
	if err != nil {
		return fmt.Errorf("open CL: %w", err)
	}
	defer func() { _ = cl.Close() }()
	if err := i.VerifyConsensusIdentity(cl); err != nil {
		return err
	}
	ledger, err := i.installedCustody(cl)
	if err != nil {
		return err
	}
	if initial {
		keys := storage.NewPublicKeyStore(cl, protocol.NetworkInstanceID(i.manifest.Instance))
		initialKeys := i.publicKeys()
		for ref, key := range initialKeys {
			if raw, err := keys.Get(ref.Algorithm, ref.KeyID); err != nil || !bytes.Equal(raw, key) {
				return errors.Join(err, errors.New("CL genesis public key differs"))
			}
		}
		iter := cl.NewIterator(nil, nil)
		count := 0
		for iter.Next() {
			count++
		}
		err = iter.Error()
		iter.Release()
		if err != nil || count != len(i.Records)+1+len(initialKeys) {
			return errors.New("CL genesis key set differs")
		}
	}
	return i.checkEL(filepath.Join(path, "el"), ledger, initial)
}

// Check installed role qualification and total native custody independently of EL supply.
func (i *Image) installedCustody(cl *pebble.Database) (custody, error) {
	var ledger custody
	var params auction
	type entity struct {
		identity   sequencer
		stake      bond
		discipline discipline
	}
	members := make(map[string]entity)
	for _, r := range i.Records {
		data, err := cl.Get(r.Path[:])
		if err != nil || !bytes.Equal(data, r.Value) {
			return ledger, fmt.Errorf("CL namespace %d differs", r.Namespace)
		}
		key := string(r.Key)
		m := members[key]
		switch r.Namespace {
		case state.IdentityNamespace:
			err = codec.UnmarshalSSZ(&m.identity, data)
		case state.SequencerBondNamespace:
			err = codec.UnmarshalSSZ(&m.stake, data)
		case state.DisciplineNamespace:
			err = codec.UnmarshalSSZ(&m.discipline, data)
		case state.AuctionNamespace:
			err = codec.UnmarshalSSZ(&params, data)
		case state.CustodyNamespace:
			err = codec.UnmarshalSSZ(&ledger, data)
		default:
			continue
		}
		if err != nil {
			return ledger, err
		}
		if len(key) != 0 {
			members[key] = m
		}
	}
	bid, pending := new(big.Int), new(big.Int)
	total := new(big.Int)
	eligible := false
	for _, m := range members {
		total.Add(total, new(big.Int).SetUint64(m.stake.ActiveGwei))
		bid.Add(bid, new(big.Int).SetUint64(m.stake.BidBalanceGwei))
		pending.Add(pending, new(big.Int).SetUint64(m.stake.PendingGwei))
		if m.identity.Permission && m.stake.ActiveGwei >= params.MinBondGwei && m.discipline == (discipline{}) {
			eligible = true
		}
	}
	if !bid.IsUint64() || !pending.IsUint64() || bid.Uint64() != ledger.BidBalanceGwei || pending.Uint64() != ledger.UnpaidPrincipalGwei || !eligible || params.MaxBidGwei == 0 || total.Cmp(new(big.Int).SetUint64(ledger.BondGwei)) != 0 {
		return ledger, errors.New("installed sequencer ineligible or custody inconsistent")
	}
	return ledger, nil
}
func (i *Image) checkEL(path string, ledger custody, initial bool) error {
	stored := i.Commitments
	kv, err := pebble.New(path, 16, 16, "", true)
	if err != nil {
		return fmt.Errorf("open EL: %w", err)
	}
	disk := rawdb.NewDatabase(kv)
	defer func() { _ = disk.Close() }()
	hash := rawdb.ReadCanonicalHash(disk, i.Execution.Number)
	b := rawdb.ReadBlock(disk, hash, i.Execution.Number)
	if b == nil || b.MixDigest() != (common.Hash{}) || (initial && (rawdb.ReadHeadBlockHash(disk) != hash || rawdb.ReadHeadHeaderHash(disk) != hash)) || hash != stored.ExecutionBlockHash || b.Hash() != hash || b.Root() != stored.ExecutionStateRoot {
		return errors.New("EL genesis header mismatch")
	}
	if i.Execution.Number > 0 && (rawdb.ReadCanonicalHash(disk, 0) != (common.Hash{}) || rawdb.ReadCanonicalHash(disk, i.Execution.Number-1) != (common.Hash{}) || b.ParentHash() != (common.Hash{})) {
		return errors.New("nonzero genesis history boundary differs")
	}
	cfg := rawdb.ReadChainConfig(disk, hash)
	expected, _ := json.Marshal(i.Execution.Config)
	actual, _ := json.Marshal(cfg)
	if !bytes.Equal(expected, actual) {
		return errors.New("EL chain config differs")
	}
	// The approved image authenticates Genesis independently of the active
	// state store, which may have advanced to a finalized checkpoint.
	if !initial {
		return nil
	}
	stateDB, td, err := storage.OpenPathState(filepath.Join(filepath.Dir(path), storage.InitialStateDirectory), true)
	if err != nil {
		return err
	}
	defer func() { _ = storage.ClosePathState(stateDB, td) }()
	db, err := evmstate.New(b.Root(), evmstate.NewDatabase(td, evmstate.NewCodeDB(disk)))
	if err != nil {
		return err
	}
	if i.migration != nil {
		if err := i.migration.verifyInstalled(td, disk); err != nil {
			return err
		}
		return i.checkContracts(&runtime.Config{ChainConfig: cfg, State: db, Time: b.Time(), BlockNumber: b.Number()})
	}
	if err := i.verifyAlloc(db, ledger); err != nil {
		return err
	}
	return i.checkContracts(&runtime.Config{ChainConfig: cfg, State: db, Time: b.Time(), BlockNumber: b.Number()})
}

func (i *Image) verifyAlloc(db *evmstate.StateDB, ledger custody) error {
	if db.GetBalance(systemAddresses.L2NativeReserve).ToBig().Cmp(wei(i.manifest.ReserveGwei)) != 0 ||
		db.GetBalance(i.manifest.LiquidRecipient).ToBig().Cmp(wei(i.manifest.LiquidGwei)) != 0 {
		return errors.New("fresh reserve or liquid allocation differs from manifest")
	}
	for addr, acc := range i.executionAccounts() {
		if db.GetBalance(addr).ToBig().Cmp(acc.Balance) != 0 || db.GetNonce(addr) != acc.Nonce || !bytes.Equal(db.GetCode(addr), acc.Code) {
			return fmt.Errorf("EL account %s differs", addr)
		}
		if i.fresh != nil && db.GetStorageRoot(addr) != i.fresh.roots[addr] {
			return fmt.Errorf("EL storage root %s differs", addr)
		}
		for k, v := range acc.Storage {
			if db.GetState(addr, k) != v {
				return fmt.Errorf("EL storage %s %s differs", addr, k)
			}
		}
	}
	total := new(big.Int).Add(wei(ledger.BondGwei), wei(ledger.RewardPoolGwei))
	total.Add(total, wei(ledger.BidBalanceGwei))
	total.Add(total, wei(ledger.UnpaidPrincipalGwei))
	for addr := range i.executionAccounts() {
		total.Add(total, db.GetBalance(addr).ToBig())
	}
	if total.Cmp(wei(i.manifest.SupplyGwei)) != 0 {
		return errors.New("installed native supply mismatch")
	}
	return nil
}

var (
	originCapacityMethod         = abimethod.New("CAPACITY()")
	latestOriginMethod           = abimethod.New("latest()")
	getOriginMethod              = abimethod.New("getOrigin(bytes32)")
	originRecordCountMethod      = abimethod.New("recordCount()")
	originLatestSequenceMethod   = abimethod.New("latestSequence()")
	ownerMethod                  = abimethod.New("owner()")
	instanceMethod               = abimethod.New("instance()")
	appliedReleaseMethod         = abimethod.New("appliedRelease()")
	releaseMethod                = abimethod.New("release()")
	layoutIDMethod               = abimethod.New("layoutID()")
	requestSchemaMethod          = abimethod.New("requestSchema()")
	allocatedMethod              = abimethod.New("allocated()")
	exportedMethod               = abimethod.New("exported()")
	keyRevealDAFeeMethod         = abimethod.New("keyRevealDAFee()")
	escrowLiabilityMethod        = abimethod.New("escrowLiability()")
	availableBalanceMethod       = abimethod.New("availableBalance()")
	pendingOwnerMethod           = abimethod.New("pendingOwner()")
	totalSupplyMethod            = abimethod.New("totalSupply()")
	genesisExecutionHeightMethod = abimethod.New("genesisExecutionHeight()")
	sourceDomainMethod           = abimethod.New("sourceDomain()")
	baseFeeMethod                = abimethod.New("baseFee()")
	maxTargetGasMethod           = abimethod.New("maxTargetGas()")
	maxDataBytesMethod           = abimethod.New("maxDataBytes()")
	epochCapacityMethod          = abimethod.New("epochCapacity()")
	metisTokenMethod             = abimethod.New("metisToken()")
	sourceMethod                 = abimethod.New("source()")
	dispatcherMethod             = abimethod.New("dispatcher()")
	sendEnabledMethod            = abimethod.New("sendEnabled()")
	executionCheckpointMethod    = abimethod.New("executionCheckpoint()")
	receivePreparedMethod        = abimethod.New("receivePrepared(bytes32)")
	totalEarnedETHWeiMethod      = abimethod.New("totalEarnedETHWei()")
	totalClaimedETHWeiMethod     = abimethod.New("totalClaimedETHWei()")
	disabledError                = abimethod.New("Disabled()")
)

type genesisGetter struct {
	addr       common.Address
	method     abimethod.Method
	args, want []byte
}

func (i *Image) checkContracts(cfg *runtime.Config) error {
	m, o := i.manifest, i.origin
	word := func(addr common.Address) []byte { return common.LeftPadBytes(addr[:], 32) }
	number := func(n uint64) []byte { return common.LeftPadBytes(new(big.Int).SetUint64(n).Bytes(), 32) }
	originBytes := o.abiBytes()
	domain := common.Hash{}
	copy(domain[:], "METIS_L1_ORIGIN")
	id := crypto.Keccak256(domain[:], o.EthereumNetworkIdentity[:], o.AuthenticationVersion[:], number(o.BlockNumber), o.BlockHash[:], o.StateRoot[:], number(o.Timestamp))
	var consumed uint64
	if m.Migration != nil {
		consumed = uint64(len(m.Migration.Principals))
	}
	stage := i.forks.Stage(0)
	schema := protocol.RequestSchema
	if stage != execution.FinalHubRelease {
		schema = protocol.InitialRequestSchema
	}
	hubLayout := execution.HubLayoutAt(stage)
	feeWord := common.LeftPadBytes(m.KeyRevealDAFeeWei.ToInt().Bytes(), 32)
	if cfg.State.GetCodeHash(systemAddresses.L2OperationsVault) != development.OperationsVaultCodeHash {
		return errors.New("unapproved operations vault runtime")
	}
	if cfg.State.GetCodeHash(systemAddresses.L2DepositEscrow) != development.DepositEscrowCodeHash {
		return errors.New("unapproved deposit escrow runtime")
	}
	checks := []genesisGetter{
		{systemAddresses.L1Origin, originCapacityMethod, nil, number(development.OriginCapacity)},
		{systemAddresses.L1Origin, latestOriginMethod, nil, originBytes},
		{systemAddresses.L1Origin, getOriginMethod, id, originBytes},
		{systemAddresses.L1Origin, originRecordCountMethod, nil, number(1)},
		{systemAddresses.L1Origin, originLatestSequenceMethod, nil, number(0)},
		{systemAddresses.L2RequestHub, ownerMethod, nil, word(m.HubOwner)},
		{systemAddresses.L2RequestHub, instanceMethod, nil, m.Instance[:]},
		{systemAddresses.L2RequestHub, appliedReleaseMethod, nil, number(uint64(stage))},
		{systemAddresses.L2RequestHub, releaseMethod, nil, number(uint64(stage))},
		{systemAddresses.L2RequestHub, layoutIDMethod, nil, hubLayout[:]},
		{systemAddresses.L2RequestHub, requestSchemaMethod, nil, schema[:]},
		{systemAddresses.L2RequestHub, allocatedMethod, nil, number(consumed)},
		{systemAddresses.L2RequestHub, exportedMethod, nil, number(consumed)},
		{systemAddresses.L2RequestHub, keyRevealDAFeeMethod, nil, feeWord},
		{systemAddresses.L2DepositEscrow, escrowLiabilityMethod, nil, number(0)},
		{systemAddresses.L2Treasury, ownerMethod, nil, word(m.TreasuryOwner)},
		{systemAddresses.L2OperationsVault, availableBalanceMethod, nil, number(0)},
		{systemAddresses.L2OperationsVault, ownerMethod, nil, word(m.OperationsVaultOwner)},
		{systemAddresses.L2OperationsVault, pendingOwnerMethod, nil, number(0)},
		{systemAddresses.L2FeeLedger, ownerMethod, nil, word(m.FeeLedgerOwner)},
		{systemAddresses.L2FeeLedger, pendingOwnerMethod, nil, number(0)},
		{systemAddresses.L2FeeLedger, totalEarnedETHWeiMethod, nil, number(0)},
		{systemAddresses.L2FeeLedger, totalClaimedETHWeiMethod, nil, number(0)},
	}
	expectedSupply := make([]byte, 32)
	if m.Migration != nil {
		expectedSupply = m.Migration.L2ETHSupplyWei.PaddedBytes(32)
		checks = append(checks, genesisGetter{wrappedMetis, totalSupplyMethod, nil, m.Migration.WrappedSupplyWei.PaddedBytes(32)})
	}
	checks = append(checks, genesisGetter{systemAddresses.L2ETH, totalSupplyMethod, nil, expectedSupply})

	if b := m.GenericBridge; b != nil {
		a := systemAddresses
		if i.fresh == nil {
			if err := b.checkReceiver(func(slot common.Hash) common.Hash { return cfg.State.GetState(a.L2Outbox, slot) }); err != nil {
				return err
			}
		}
		domain, err := b.domain(m, o, bridge.EthereumToMetis).Hash()
		if err != nil {
			return err
		}
		outboxDomain, err := b.domain(m, o, bridge.MetisToEthereum).Hash()
		if err != nil {
			return err
		}
		checks = append(checks, []genesisGetter{
			{a.L2Outbox, ownerMethod, nil, word(b.Owner)},
			{a.L2BridgeDispatcher, ownerMethod, nil, word(b.Owner)},
			{a.L2AssetAdapterRegistry, ownerMethod, nil, word(b.Owner)},
			{a.L2Outbox, genesisExecutionHeightMethod, nil, number(m.ExecutionGenesisHeight)},
			{a.L2BridgeDispatcher, genesisExecutionHeightMethod, nil, number(m.ExecutionGenesisHeight)},
			{a.L2Outbox, sourceDomainMethod, nil, outboxDomain[:]},
			{a.L2Outbox, baseFeeMethod, nil, common.LeftPadBytes(b.FixedFeeWei.Bytes(), 32)},
			{a.L2Outbox, maxTargetGasMethod, nil, number(b.MaxTargetGas)},
			{a.L2Outbox, maxDataBytesMethod, nil, number(b.MaxDataBytes)},
			{a.L2BridgeDispatcher, epochCapacityMethod, nil, number(b.EpochCapacity)},
			{a.L2AssetAdapterRegistry, metisTokenMethod, nil, word(b.L1METISToken)},
			{a.L2AssetAdapterRegistry, sourceMethod, nil, word(a.L2Outbox)},
			{a.L2AssetAdapterRegistry, dispatcherMethod, nil, word(a.L2BridgeDispatcher)},
			{a.L2Outbox, sendEnabledMethod, nil, number(0)},
			{a.L2Outbox, executionCheckpointMethod, nil, make([]byte, 96)},
			{a.L2BridgeDispatcher, receivePreparedMethod, domain[:], number(0)},
			{a.L2CallerFactory, dispatcherMethod, nil, word(a.L2BridgeDispatcher)},
		}...)
	}
	for _, check := range checks {
		input := append(check.method.ID[:], check.args...)
		got, _, err := runtime.Call(check.addr, input, cfg)
		if err != nil || !bytes.Equal(got, check.want) {
			return fmt.Errorf("predeploy %s %s differs", check.addr, check.method.Signature)
		}
	}
	for _, addr := range disabledPredeploys(m) {
		ret, _, err := runtime.Call(addr, nil, cfg)
		if !errors.Is(err, vm.ErrExecutionReverted) || !bytes.Equal(ret, disabledError.ID[:]) {
			return fmt.Errorf("predeploy %s is not disabled", addr)
		}
	}
	if m.Migration != nil && len(m.Migration.AssetApprovals) != 0 {
		if err := m.checkOpeningLiabilities(runtime.NewEnv(cfg)); err != nil {
			return err
		}
	}
	return cfg.State.Error()
}

// ConsensusProfile carries the instance-wide signing domain and authenticated initial anchor.
type ConsensusProfile struct {
	Instance, BlockDomain, AnchorRoot common.Hash
}

func (i *Image) ConsensusProfile() ConsensusProfile {
	var anchorRoot common.Hash
	for _, r := range i.Records {
		if r.Namespace == sourceAnchor {
			anchorRoot = r.ValueRoot
			break
		}
	}
	return ConsensusProfile{i.manifest.Instance, development.BlockIDDomain, anchorRoot}
}

// Anchor is the authenticated source whose header and finality are checked before signing.
func (i *Image) Anchor() l1source.Anchor { return i.anchor }

// SourceAuthority returns the Ethereum trust configuration of this genesis.
func (i *Image) SourceAuthority() l1source.Authority { return i.authority }

// AnchorRoot commits the signed source fields. The observing header belongs to the witness.
func (i *Image) AnchorRoot(a l1source.Anchor) (common.Hash, error) {
	return AnchorRoot(a, i.authority)
}

// AnchorRoot commits the consensus Anchor fields under the Ethereum Authority.
func AnchorRoot(a l1source.Anchor, authority l1source.Authority) (common.Hash, error) {
	return codec.HashTreeRoot(anchorRecord(a, authority))
}

// AnchorBytes returns the canonical SSZ preimage independently of all history witnesses.
func (i *Image) AnchorBytes(a l1source.Anchor) ([]byte, error) {
	return codec.MarshalSSZ(anchorRecord(a, i.authority))
}

// ReadAnchorInput opens the canonical source preimage from genesis or the local source archive.
func (i *Image) ReadAnchorInput(cl ethdb.KeyValueReader, root common.Hash) ([]byte, error) {
	if root == i.ConsensusProfile().AnchorRoot {
		return i.AnchorBytes(i.Anchor())
	}
	return cl.Get(storage.SourceInputKey(root))
}

func (i *Image) PublishAnchor(s *state.BidState, root common.Hash) error {
	_, err := s.Tree.PutTypedValue(sourceAnchor, nil, protocol.Hash(root))
	return err
}

func (i *Image) ParentProjection(a l1source.Anchor) []byte {
	return projection(a, i.authority).abiBytes()
}

// AnchorInputRoot authenticates a published plan preimage without a history witness.
func AnchorInputRoot(raw []byte) (common.Hash, error) {
	var a anchorValue
	if err := codec.UnmarshalSSZ(&a, raw); err != nil {
		return common.Hash{}, err
	}
	return codec.HashTreeRoot(&a)
}

// HistoricalProjection opens the origin carried by an installed publication.
func HistoricalProjection(raw []byte, expected common.Hash) ([]byte, error) {
	a, err := OpenPublishedAnchor(raw, expected)
	if err != nil {
		return nil, err
	}
	return a.Origin.abiBytes(), nil
}

// OpenPublishedAnchor authenticates the canonical SSZ preimage of an installed publication.
func OpenPublishedAnchor(raw []byte, expected common.Hash) (*anchorValue, error) {
	var a anchorValue
	if err := codec.UnmarshalSSZ(&a, raw); err != nil {
		return nil, err
	}
	root, err := codec.HashTreeRoot(&a)
	if err != nil {
		return nil, err
	}
	if root != expected {
		return nil, errors.New("source input differs from signed publication")
	}
	return &a, nil
}

// The validated Genesis manifest supplies preimages independently of the CL tree.
func (i *Image) publicKeys() map[protocol.KeyRecord][]byte {
	network := protocol.NetworkInstanceID(i.manifest.Instance)
	validator := i.manifest.Validator.signingKey()
	keys := map[protocol.KeyRecord][]byte{validator.Record(network): validator.PublicKey}
	for _, role := range i.manifest.Sequencers {
		key := role.signingKey()
		keys[key.Record(network)] = key.PublicKey
	}
	return keys
}
