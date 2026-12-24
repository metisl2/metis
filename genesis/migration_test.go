package genesis

import (
	"bytes"
	"encoding/json"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"

	"github.com/metisl2/metis/statefile"
)

func fixtureInventory(alloc types.GenesisAlloc) (map[common.Address]*migrationAccount, []statefile.Record, statefile.Counts) {
	addresses := make([]common.Address, 0, len(alloc))
	for addr := range alloc {
		addresses = append(addresses, addr)
	}
	slices.SortFunc(addresses, func(a, b common.Address) int { return bytes.Compare(crypto.Keccak256(a[:]), crypto.Keccak256(b[:])) })
	inventory := map[common.Address]*migrationAccount{}
	var records []statefile.Record
	counts := statefile.Counts{Accounts: uint64(len(alloc))}
	codes := map[common.Hash][]byte{}
	for _, addr := range addresses {
		a := alloc[addr]
		code := crypto.Keccak256Hash(a.Code)
		if len(a.Code) > 0 {
			codes[code] = a.Code
		}
		records = append(records, statefile.Record{Kind: statefile.AccountStart, Account: statefile.Account{Address: addr, Nonce: a.Nonce, Balance: a.Balance, CodeHash: code}})
		keys := make([]common.Hash, 0, len(a.Storage))
		for k, v := range a.Storage {
			if v != (common.Hash{}) {
				keys = append(keys, k)
			}
		}
		slices.SortFunc(keys, func(a, b common.Hash) int { return bytes.Compare(crypto.Keccak256(a[:]), crypto.Keccak256(b[:])) })
		slots := trie.NewStackTrie(nil)
		for _, k := range keys {
			key := crypto.Keccak256Hash(k[:])
			v := a.Storage[k]
			rlpValue, _ := rlp.EncodeToBytes(common.TrimLeftZeroes(v[:]))
			if err := slots.Update(key[:], rlpValue); err != nil {
				panic(err)
			}
			records = append(records, statefile.Record{Kind: statefile.StorageEntry, Storage: statefile.Storage{Key: statefile.StorageKeyHash(key), Value: v}})
		}
		root := slots.Hash()
		records = append(records, statefile.Record{Kind: statefile.AccountEnd, StorageRoot: root, StorageCount: uint64(len(keys))})
		counts.StorageSlots += uint64(len(keys))
		inventory[addr] = &migrationAccount{a.Nonce, *uint256.MustFromBig(a.Balance), code, root}
	}
	hashes := make([]common.Hash, 0, len(codes))
	for h := range codes {
		hashes = append(hashes, h)
	}
	slices.SortFunc(hashes, func(a, b common.Hash) int { return bytes.Compare(a[:], b[:]) })
	for _, h := range hashes {
		records = append(records, statefile.Record{Kind: statefile.CodeEntry, CodeHash: h, Code: codes[h]})
		counts.Codes++
		counts.CodeBytes += uint64(len(codes[h]))
	}
	return inventory, records, counts
}

type migrationFixture uint8

const (
	initialMigration migrationFixture = iota
	historicalExits
	historicalAssets
)

func TestFinalizedMigration(t *testing.T) {
	checkFinalizedMigration(t, initialMigration)
}

func TestMigrationWithoutRegisteredMembers(t *testing.T) {
	checkFinalizedMigration(t, historicalExits)
}

func TestMigrationAssetContinuity(t *testing.T) {
	checkFinalizedMigration(t, historicalAssets)
}

func checkFinalizedMigration(t *testing.T, fixture migrationFixture) {
	allExiting := fixture == historicalExits
	legacyHolder := common.HexToAddress("0xF7Edc8FA1eCc32967F827C9043FcAe6ba73afA5c")
	m, err := jsonfile.Read[Manifest](manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	m.ExecutionGenesisHeight = 41
	m.Instance = crypto.Keccak256Hash([]byte("M9 controlled network"))
	if allExiting {
		m.Instance = crypto.Keccak256Hash([]byte("M9 controlled network with historical exits"))
	}
	signFixtureNetwork(t, &m)
	route := BridgeDeployment{common.HexToAddress("0x1234"), common.HexToHash("0x1111")}
	authority, err := jsonfile.Read[l1source.Authority](authorityPath)
	if err != nil {
		t.Fatal(err)
	}
	m.GenericBridge = &GenericBridge{RegistryOwner: m.HubOwner, DispatcherOwner: m.TreasuryOwner, OutboxOwner: m.OperationsVaultOwner, Registry: route, L1METISToken: common.HexToAddress("0x7890"), L1ChainID: authority.Chain.ChainID.Uint64(), Settlement: route, Hub: route, Receiver: route, Escrow: route, HistoryRegistry: route, HistoryInstance: common.Hash{7}, HistoryVersion: 1, SettlementInstance: common.HexToHash("0x44"), L1BridgeVersion: 1, L2BridgeVersion: 1, L1OutboxInstanceID: common.HexToHash("0x66"), L2OutboxInstanceID: common.HexToHash("0x77"), EpochCapacity: 300, MaxTargetGas: 100000, MaxDataBytes: 4096, FixedFeeWei: big.NewInt(13)}
	dir := t.TempDir()
	write := func(name string, v any) []byte {
		t.Helper()
		b, e := json.MarshalIndent(v, "", "  ")
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(dir, name), b, 0600); e != nil {
			t.Fatal(e)
		}
		return b
	}
	write("manifest.json", m)
	fresh := image(t, filepath.Join(dir, "manifest.json"))
	ref := FinalMigrationManifest{
		SourceChainID:              m.ChainID,
		ToolCommit:                 "8c4faa6cc955b39f56189df893afdda2f93443da",
		SourceGenesis:              common.HexToHash("0x123"),
		SourceHeight:               m.ExecutionGenesisHeight,
		SourceFinalTimestamp:       fresh.Execution.Timestamp,
		L2ETHHolders:               []common.Address{legacyHolder},
		WrappedSupplyWei:           uint256.NewInt(19),
		L2ETHSupplyWei:             uint256.NewInt(25),
		SourceFreezeRef:            "fixture/source-freeze",
		BridgeClosureAcceptanceRef: "fixture/old-bridge-closure",
		ChainIDRiskDispositionRef:  "fixture/same-chain-id",
	}
	ref.ToolVersion = ref.ToolCommit
	ref.Principals = []MigrationPrincipal{{ID: crypto.Keccak256Hash([]byte("historic accepted principal")), Entity: 0, Applicant: legacyHolder, Recipient: m.TreasuryOwner, AmountGwei: 9, MatureAt: ref.SourceFinalTimestamp}}
	if allExiting {
		// Keep two historical entities. Entity zero also has an earlier
		// already-due item, equal maturities and a later item submitted first.
		for _, p := range []struct {
			name       string
			amount, at uint64
		}{
			{"last", 4, ref.SourceFinalTimestamp + 50}, {"tie one", 6, ref.SourceFinalTimestamp + 20},
			{"already due", 1, ref.SourceFinalTimestamp - 1}, {"tie two", 2, ref.SourceFinalTimestamp + 20},
		} {
			ref.Principals = append(ref.Principals, MigrationPrincipal{ID: crypto.Keccak256Hash([]byte(p.name)), Entity: 0, Applicant: legacyHolder, Recipient: m.TreasuryOwner, AmountGwei: p.amount, MatureAt: p.at})
		}
	}
	ref.Principals = append(ref.Principals, MigrationPrincipal{ID: crypto.Keccak256Hash([]byte("later principal")), Entity: 1, Applicant: legacyHolder, Recipient: common.HexToAddress("0xf1f6619b38a98d6de0800f1defc0a6399eb6d30c"), AmountGwei: 4, MatureAt: ref.SourceFinalTimestamp + 3600})
	for j := range m.Sequencers {
		m.LiquidGwei += m.Sequencers[j].BidBalanceGwei
		m.Sequencers[j].BidBalanceGwei = 0
	}
	var principal uint64
	for _, p := range ref.Principals {
		principal += p.AmountGwei
	}
	type migrationTotals struct {
		principal, memberZero, due, deferred, funding, liquid uint64
	}
	want := migrationTotals{principal: 13, memberZero: 9, due: 1, deferred: 1, funding: 22_044, liquid: 999_998_956}
	if allExiting {
		want = migrationTotals{principal: 26, memberZero: 22, due: 2, deferred: 4, funding: 22_057, liquid: 999_998_943}
	}
	if principal != want.principal {
		t.Fatal(principal)
	}
	m.LiquidGwei -= principal
	m.Migration = &ref
	ref.HistoricalExitRefs = map[uint64]string{1: "fixture/confirmed-owner-exit"}
	if allExiting {
		ref.HistoricalExitRefs[0] = "fixture/first-owner-exit"
	}
	m.LiquidGwei += m.Sequencers[1].BondGwei - (m.MinBondGwei - 1)
	m.Sequencers[1].BondGwei = m.MinBondGwei - 1
	target, err := executionGenesis(m, fresh.origin, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	var preserved types.GenesisAlloc
	if fixture == historicalAssets {
		// The Controller is fixed before the approval. The final Registry is
		// constructed only after freezing the inherited liability and its leaf.
		preserved = inheritedRepresentations(t, m, fresh.origin.EthereumNetworkIdentity, legacyHolder, target.Alloc[legacyController].Code)
		target, err = executionGenesis(m, fresh.origin, "../contracts/out")
		if err != nil {
			t.Fatal(err)
		}
		maps.Copy(target.Alloc, preserved)
	}
	l2eth := systemAddresses.L2ETH
	funding := m.RewardPoolGwei + principal
	for _, s := range m.Sequencers {
		funding += s.BondGwei
	}
	runtime, err := os.ReadFile("../spec/testvectors/migration/wrapped.hex")
	if err != nil {
		t.Fatal(err)
	}
	wrap := types.Account{Nonce: 1, Code: common.FromHex(strings.TrimSpace(string(runtime))), Balance: big.NewInt(19), Storage: map[common.Hash]common.Hash{common.HexToHash("0x2"): common.HexToHash("0x13"), crypto.Keccak256Hash(common.LeftPadBytes(legacyController[:], 32), make([]byte, 32)): common.HexToHash("0x13")}}
	target.Alloc[m.LiquidRecipient] = types.Account{Balance: new(big.Int).Sub(wei(m.LiquidGwei), big.NewInt(19))}
	ref.WrappedMetisCodeHash = crypto.Keccak256Hash(wrap.Code)
	target.Alloc[wrappedMetis] = wrap
	balances := map[common.Hash]common.Hash{common.HexToHash("0x2"): common.HexToHash("0x19"), crypto.Keccak256Hash(common.LeftPadBytes(legacyHolder[:], 32), make([]byte, 32)): common.HexToHash("0x19"), common.HexToHash("0x6"): common.BytesToHash(legacyController[:])}
	allowanceSlot := crypto.Keccak256Hash(common.LeftPadBytes(legacyHolder[:], 32), common.LeftPadBytes([]byte{1}, 32))
	balances[crypto.Keccak256Hash(common.LeftPadBytes(m.TreasuryOwner[:], 32), allowanceSlot[:])] = common.HexToHash("0x09")
	ethAccount := target.Alloc[l2eth]
	ethAccount.Storage = balances
	target.Alloc[l2eth] = ethAccount
	source := types.GenesisAlloc{
		wrappedMetis: wrap, l2eth: {Nonce: 1, Code: []byte{1}, Balance: big.NewInt(0), Storage: balances},
		legacyController:                {Nonce: 1, Code: []byte{2}, Balance: big.NewInt(0)},
		m.LiquidRecipient:               {Balance: new(big.Int).Sub(wei(m.LiquidGwei+funding), big.NewInt(19))},
		systemAddresses.L2NativeReserve: {Balance: wei(m.ReserveGwei)},
	}
	if fixture == historicalAssets {
		balances[common.Hash{31: 3}] = common.Hash{'E', 't', 'h', 'e', 'r', 31: 10}
		balances[common.Hash{31: 4}] = common.Hash{'W', 'E', 'T', 'H', 31: 8}
		bridgeSlots := map[common.Hash]common.Hash{
			{}: common.BytesToHash(oldMessenger[:]), {31: 1}: common.BytesToHash(oldTokenBridge[:]),
		}
		for _, alloc := range []types.GenesisAlloc{source, target.Alloc} {
			controller := alloc[legacyController]
			controller.Storage = bridgeSlots
			alloc[legacyController] = controller
		}
	}
	maps.Copy(source, preserved)
	base := maps.Clone(source)
	legacyCoin := wrap
	legacyCoin.Code = []byte{3}
	legacyCoin.Balance = big.NewInt(0)
	legacyCoin.Storage = maps.Clone(wrap.Storage)
	nativeCredit := base[m.LiquidRecipient].Balance
	sourceSupply := new(big.Int).Add(nativeCredit, big.NewInt(19))
	legacyCoin.Storage[common.HexToHash("0x2")] = common.BigToHash(sourceSupply)
	legacyCoin.Storage[crypto.Keccak256Hash(common.LeftPadBytes(m.LiquidRecipient[:], 32), make([]byte, 32))] = common.BigToHash(nativeCredit)
	delete(source, m.LiquidRecipient)
	ref.WrappedHolders = []WrappedHolder{{Address: legacyController, Retain: true}, {Address: m.LiquidRecipient}}
	source[wrappedMetis] = legacyCoin
	old := *target
	old.Alloc = source
	sourceBlock := old.ToBlock()
	ref.SourceBlockHash = sourceBlock.Hash()
	ref.LegacySourceRoot = sourceBlock.Root()
	old.Alloc = base
	ref.L2StateFinalRoot = old.ToBlock().Root()
	raw, _ := rlp.EncodeToBytes(sourceBlock.Header())
	oldAccounts, sourceRecords, sourceCounts := fixtureInventory(source)
	baseAccounts, baseRecords, baseCounts := fixtureInventory(base)
	for _, filename := range []string{"source.l2state", "baseline.l2state"} {
		records, counts, root := sourceRecords, sourceCounts, ref.LegacySourceRoot
		if filename == "baseline.l2state" {
			records, counts, root = baseRecords, baseCounts, ref.L2StateFinalRoot
		}
		f, e := os.Create(filepath.Join(dir, filename))
		if e != nil {
			t.Fatal(e)
		}
		meta := statefile.Metadata{Genesis: ref.SourceGenesis, ToolVersion: ref.ToolCommit}
		if filename == "baseline.l2state" {
			meta.IndexVersion = 1
			meta.IndexHeadNumber = ref.SourceHeight
			meta.IndexHeadHash = ref.SourceBlockHash
			meta.IndexDigest = common.HexToHash("0x2")
		}
		w, e := statefile.NewWriter(t.Context(), f, raw, meta, statefile.CompressionZstd)
		if e != nil {
			t.Fatal(e)
		}
		for _, r := range records {
			if e = w.WriteRecord(r); e != nil {
				t.Fatal(e)
			}
		}
		conv := statefile.Conversion{OriginalSupply: "0", BalanceSum: "0", MigratedNative: "0", RemainingSupply: "0", SelfBalance: "0"}
		if filename == "baseline.l2state" {
			conv = statefile.Conversion{OriginalSupply: sourceSupply.String(), BalanceSum: sourceSupply.String(), RemainingSupply: "19", MigratedNative: nativeCredit.String(), SelfBalance: "0", RetainedContracts: 1, EOAs: 1}
		}
		if e = w.Close(statefile.Summary{SourceRoot: sourceBlock.Root(), ConvertedStateRoot: root, FinalStateRoot: root, Counts: counts, ConvertedCounts: counts, Conversion: conv}); e != nil {
			t.Fatal(e)
		}
		if e = f.Close(); e != nil {
			t.Fatal(e)
		}
	}
	kv, err := pebble.New(filepath.Join(dir, "target-state"), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	db := rawdb.NewDatabase(kv)
	td := triedb.NewDatabase(db, triedb.HashDefaults)
	sealed, err := commitExecutionGenesis(target, db, td)
	if err != nil {
		t.Fatal(err)
	}
	if err = td.Close(); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	ref.TargetExecutionGenesisRoot = sealed.Root()
	after, _, _ := fixtureInventory(target.Alloc)
	var changes []migrationDisposition
	for addr, account := range after {
		d := migrationDisposition{Address: addr, Reason: "controlled genesis allocation", ApprovalRef: "controlled-fixture", Source: oldAccounts[addr], Baseline: baseAccounts[addr], Target: account}
		keys := make(map[common.Hash]bool)
		for _, alloc := range []types.GenesisAlloc{source, base, target.Alloc} {
			for key := range alloc[addr].Storage {
				keys[key] = true
			}
		}
		for key := range keys {
			c := migrationSlotChange{crypto.Keccak256Hash(key[:]), source[addr].Storage[key], base[addr].Storage[key], target.Alloc[addr].Storage[key]}
			if c.Source != c.Baseline || c.Baseline != c.Target {
				d.ChangedKeys = append(d.ChangedKeys, c)
			}
		}
		slices.SortFunc(d.ChangedKeys, func(a, b migrationSlotChange) int { return bytes.Compare(a.Key[:], b.Key[:]) })
		if addr == m.LiquidRecipient {
			for k, v := range m.fundingLiabilities() {
				d.Funding = append(d.Funding, fundingAllocation{k, v})
			}
			slices.SortFunc(d.Funding, func(a, b fundingAllocation) int {
				left, _ := json.Marshal(a)
				right, _ := json.Marshal(b)
				return bytes.Compare(left, right)
			})
		}
		changes = append(changes, d)
	}
	slices.SortFunc(changes, func(a, b migrationDisposition) int { return bytes.Compare(a.Address[:], b.Address[:]) })
	ref.StateDeltaReceipt = crypto.Keccak256Hash(write("state-delta.json", changes))
	write("manifest.json", m)
	img := image(t, filepath.Join(dir, "manifest.json"))
	initial, err := img.BidState()
	if err != nil {
		t.Fatal(err)
	}
	if initial.Custody.UnpaidPrincipalGwei != want.principal || initial.ConsumedSequence != want.due+want.deferred || initial.Ledger.Meta.Tail != want.due || initial.Ledger.HeapSize != want.deferred || initial.Members[0].PendingGwei != want.memberZero {
		t.Fatalf("migrated principal at the timestamp boundary: %+v", initial.NativeConfig)
	}
	historical := initial.Members[1]
	wantRegistered := []uint64{0}
	if allExiting {
		wantRegistered = nil
	}
	if !initial.HasSequencerIndex || initial.LastSequencerIndex != 1 || !slices.Equal(initial.Registered, wantRegistered) || historical.ActiveGwei != 999 || funding != want.funding || m.LiquidGwei != want.liquid || !historical.Exiting || historical.Exited || historical.PendingGwei != 4 {
		t.Fatalf("historical bond discipline differs: %+v", historical)
	}
	if err := initial.RestoreCommitments(); err != nil || common.Hash(initial.Tree.Root()) != img.Commitments.ConsensusStateRoot {
		t.Fatalf("historical member state differs from authenticated records: %v", err)
	}
	if img.Commitments.ExecutionBlockHash != sealed.Hash() {
		t.Fatal("sealed header differs")
	}
	out := os.Getenv("M9_VECTOR_DIR")
	if allExiting {
		out = os.Getenv("M9_EXIT_VECTOR_DIR")
	}
	if out != "" && fixture != historicalAssets {
		write("commitments.json", img.Commitments)
		write("records.json", img.Records)
		for _, name := range []string{"manifest.json", "commitments.json", "records.json", "state-delta.json", "source.l2state", "baseline.l2state"} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(out, name), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		data, err := json.MarshalIndent(target, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(out, "execution.json"), append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("commitments.json", img.Commitments)
	installed := t.TempDir()
	if err := img.Install(installed); err != nil {
		t.Fatal(err)
	}
	if err := img.VerifyBase(installed); err != nil {
		t.Fatal(err)
	}
	if fixture == historicalAssets {
		if err := img.Verify(installed); err != nil {
			t.Fatal(err)
		}
		checkInstalledAssetRights(t, img, installed, legacyHolder)
		// Even the pending token is bound in the installed Registry state.
		tokens := ref.PreservedTokens
		for i := range tokens {
			ref.PreservedTokens = []LegacyPair{tokens[i]}
			write("manifest.json", m)
			_, err := Build(filepath.Join(dir, "manifest.json"), authorityPath, evidencePath, "../contracts/out")
			if err == nil || !strings.Contains(err.Error(), "migration system account differs at "+systemAddresses.L2AssetMappingRegistry.Hex()) {
				t.Fatalf("omitted historical representation with only %v retained: %v", tokens[i], err)
			}
		}
		return
	}
	if allExiting {
		return
	}
	for j := range changes {
		if changes[j].Address != legacyController {
			continue
		}
		original := changes[j].Target
		changed := *original
		changed.StorageRoot = common.HexToHash("0xbad")
		changes[j].Target = &changed
		ref.StateDeltaReceipt = crypto.Keccak256Hash(write("state-delta.json", changes))
		write("manifest.json", m)
		if _, err := Build(filepath.Join(dir, "manifest.json"), authorityPath, evidencePath, "../contracts/out"); err == nil || !strings.Contains(err.Error(), "disposition differs") {
			t.Fatalf("unexecuted approved delta: %v", err)
		}
		changes[j].Target = original
		ref.StateDeltaReceipt = crypto.Keccak256Hash(write("state-delta.json", changes))
		break
	}
	for j := range changes {
		if changes[j].Address != wrappedMetis {
			continue
		}
		complete := changes[j].ChangedKeys
		changes[j].ChangedKeys = complete[1:]
		ref.StateDeltaReceipt = crypto.Keccak256Hash(write("state-delta.json", changes))
		write("manifest.json", m)
		if _, err := Build(filepath.Join(dir, "manifest.json"), authorityPath, evidencePath, "../contracts/out"); err == nil || !strings.Contains(err.Error(), "changed storage keys") {
			t.Fatalf("omitted wrapped storage change: %v", err)
		}
		changes[j].ChangedKeys = complete
		ref.StateDeltaReceipt = crypto.Keccak256Hash(write("state-delta.json", changes))
		break
	}
	ref.WrappedHolders[1].Address = legacyHolder
	write("manifest.json", m)
	if _, err := Build(filepath.Join(dir, "manifest.json"), authorityPath, evidencePath, "../contracts/out"); err == nil || !strings.Contains(err.Error(), "wrapped holder") {
		t.Fatalf("wrong native recipient: %v", err)
	}
	ref.WrappedHolders[1].Address = m.LiquidRecipient
	ref.L2ETHHolders = nil
	ref.L2ETHSupplyWei.Clear()
	write("manifest.json", m)
	if _, err := Build(filepath.Join(dir, "manifest.json"), authorityPath, evidencePath, "../contracts/out"); err == nil || !strings.Contains(err.Error(), "L2ETH holder inventory") {
		t.Fatalf("omitted holder and understated supply: %v", err)
	}
	ref.L2ETHHolders = []common.Address{legacyHolder}
	ref.L2ETHSupplyWei.SetUint64(25)
	ref.SourceChainID++
	write("manifest.json", m)
	if _, err := Build(filepath.Join(dir, "manifest.json"), authorityPath, evidencePath, "../contracts/out"); err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("chain ID rejection: %v", err)
	}
	ref.SourceChainID--
	for j := range changes {
		if len(changes[j].Funding) > 0 {
			changes[j].Funding[0].AmountGwei--
			break
		}
	}
	ref.StateDeltaReceipt = crypto.Keccak256Hash(write("state-delta.json", changes))
	write("manifest.json", m)
	if _, err := Build(filepath.Join(dir, "manifest.json"), authorityPath, evidencePath, "../contracts/out"); err == nil || !strings.Contains(err.Error(), "funding debit") {
		t.Fatalf("funding rejection: %v", err)
	}
}

func TestFrozenMappingApproval(t *testing.T) {
	v := readApprovalVector(t)
	m := v.manifest()
	inventory := v.inventory()
	check := func() error {
		return m.verifyMappingApprovals("../contracts/out", v.L1Network, v.ControllerCodeHash, inventory)
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	m.Migration.AssetApprovals[0].Registration.Directions = 1
	if err := check(); err == nil || !strings.Contains(err.Error(), "both directions") {
		t.Fatalf("unapproved direction: %v", err)
	}
	m.Migration.AssetApprovals[0].Registration.Directions = 3
	m.Migration.PreservedTokens = nil
	if err := check(); err == nil || !strings.Contains(err.Error(), "historical inventory") {
		t.Fatalf("unapproved token: %v", err)
	}
}

func TestWrappedSupplyAudit(t *testing.T) {
	holder := common.HexToAddress("0x42")
	holderKey := crypto.Keccak256Hash(holder[:])
	sourceCode := crypto.Keccak256Hash([]byte{1})
	auditHash := common.HexToHash("0xca")
	ref := FinalMigrationManifest{
		SourceHeight:     11,
		WrappedSupplyWei: uint256.NewInt(0), WrappedHolders: []WrappedHolder{{Address: holder}},
		WrappedSupplyAudit: &WrappedSupplyAudit{Height: 9, BlockHash: auditHash, SourceCodeHash: sourceCode, BalanceMinusSupplyWei: big.NewInt(-1)},
	}
	old := map[common.Hash]migrationAccount{crypto.Keccak256Hash(wrappedMetis[:]): {CodeHash: sourceCode}}
	base := map[common.Hash]migrationAccount{holderKey: {Balance: *uint256.NewInt(3)}}
	check := func() error {
		// Independent cast index / cast keccak values for address 0x42 and supply slot 2.
		source := wrappedInventory{slots: map[common.Hash]common.Hash{
			common.HexToHash("0x7fee52be808ad4d3db20b64eb2bdf244417949c58f38ef1e188cabceb12ec95b"): common.HexToHash("0x3"),
			common.HexToHash("0x405787fa12a823e0f2b7631cc41b3ba8828b3321ca811111fa75cd3aa3bb5ace"): common.HexToHash("0x4"),
		}}
		return ref.checkWrappedConversion(source, wrappedInventory{conversion: statefile.Conversion{OriginalSupply: "4", BalanceSum: "3", RemainingSupply: "0", MigratedNative: "3", SelfBalance: "0", EOAs: 1, AuditHeight: 9, AuditHash: auditHash}}, old, base)
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	ref.WrappedSupplyAudit.Height--
	if err := check(); err == nil || !strings.Contains(err.Error(), "audit differs") {
		t.Fatalf("unapproved audit head: %v", err)
	}
	ref.WrappedSupplyAudit.Height++
	delete(base, holderKey)
	base[common.HexToHash("0xdead")] = migrationAccount{Balance: *uint256.NewInt(3)}
	if err := check(); err == nil || !strings.Contains(err.Error(), "native-only holder credit") {
		t.Fatalf("misdirected native credit: %v", err)
	}
}

func TestMigrationPrincipalEntity(t *testing.T) {
	const source = "../spec/testvectors/migration/network/manifest.json"
	m, err := ReadManifest(source)
	if err != nil {
		t.Fatal(err)
	}
	p := m.Migration.Principals[0]
	if p.Entity != 0 || p.AmountGwei != 9 || len(m.Sequencers) != 2 {
		t.Fatal(p)
	}
	principal, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	alloc := fundingAllocation{fundingDestination{"unpaid-principal", 0, p.Recipient, p.ID}, p.AmountGwei}
	funding, err := json.Marshal(alloc)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	field := []byte(`"Entity":0,`)
	if !bytes.Contains(principal, field) || !bytes.Contains(funding, field) {
		t.Fatal("member zero omitted")
	}
	for _, tc := range []struct{ name, replacement string }{
		{"zero", `"Entity":0,`}, {"omitted", ""}, {"null", `"Entity":null,`}, {"outside list", `"Entity":2,`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "manifest.json")
			updated := bytes.Replace(principal, field, []byte(tc.replacement), 1)
			if err := os.WriteFile(file, bytes.Replace(data, principal, updated, 1), 0600); err != nil {
				t.Fatal(err)
			}
			got, readErr := ReadManifest(file)
			var a fundingAllocation
			fundingErr := json.Unmarshal(bytes.Replace(funding, field, []byte(tc.replacement), 1), &a)
			if tc.name == "omitted" || tc.name == "null" {
				if readErr == nil || readErr.Error() != "missing principal entity" || fundingErr == nil || fundingErr.Error() != "invalid funding entity" {
					t.Fatal(readErr, fundingErr)
				}
				return
			}
			if readErr != nil || fundingErr != nil {
				t.Fatal(readErr, fundingErr)
			}
			_, _, _, byMember, queueErr := got.principalQueues(0)
			d := migrationDisposition{Funding: []fundingAllocation{a}}
			before := migrationAccount{Balance: *uint256.NewInt(9000000000)}
			err := d.chargeFunding(before, migrationAccount{}, m.fundingLiabilities(), new(big.Int))
			if tc.name == "zero" {
				if queueErr != nil || byMember[0] != 9 || a != alloc || err != nil {
					t.Fatal(queueErr, byMember, a, err)
				}
			} else if queueErr == nil || queueErr.Error() != "invalid migrated principal identity or amount" || err == nil || err.Error() != "unapproved consensus funding destination" {
				t.Fatal(queueErr, err)
			}
		})
	}
}
