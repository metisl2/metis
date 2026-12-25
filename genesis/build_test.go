package genesis

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

const (
	manifestPath  = "../spec/genesis/manifest.json"
	authorityPath = "../spec/genesis/authority.json"
	evidencePath  = "../spec/genesis/evidence.json"
)

// The current development archives carry signed histories for standalone
// replay. Receipt verification alone does not read their Genesis manifests.
func TestSettlementFixtureGenesis(t *testing.T) {
	for _, archive := range []struct{ name, opening string }{
		{"history.tar.gz", "capacity.inputs.json"},
		{"history-256.tar.gz", "capacity.inputs.json"},
		{"maximum-recovery-history.tar.gz", "parent-0.inputs.json"},
	} {
		t.Run(archive.name, func(t *testing.T) {
			dir := t.TempDir()
			testarchive.Extract(t, filepath.Join("../spec/testvectors/settlement-capacity", archive.name), dir, archive.opening,
				"source/manifest.json", "source/authority.json", "source/evidence.json", "source/commitments.json")
			source := func(file string) string { return filepath.Join(dir, "source", file+".json") }
			img, err := Build(source("manifest"), source("authority"), source("evidence"), "../contracts/out")
			if err != nil {
				t.Fatal(err)
			}
			if err := img.CheckCommitments(source("commitments")); err != nil {
				t.Fatal(err)
			}
			first, err := jsonfile.Read[struct{ Parent protocol.Head }](filepath.Join(dir, archive.opening))
			if err != nil {
				t.Fatal(err)
			}
			c := img.Commitments
			want := protocol.Head{
				E: img.Execution.Number, Time: img.Execution.Timestamp,
				BlockID: c.GenesisBlockID, ConsensusRoot: c.ConsensusStateRoot,
				ExecutionHash: c.ExecutionBlockHash, ExecutionRoot: c.ExecutionStateRoot,
			}
			if first.Parent != want {
				t.Fatalf("first settlement starts from another Genesis: have %+v, want %+v", first.Parent, want)
			}
		})
	}
}

func image(t *testing.T, m string) *Image {
	t.Helper()
	i, err := Build(m, authorityPath, evidencePath, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	return i
}
func approvedFixture(t *testing.T) *Image {
	t.Helper()
	i, err := BuildApproved(filepath.Dir(manifestPath), "")
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func writeManifest(t *testing.T, edit func(*Manifest)) string {
	t.Helper()
	m, err := jsonfile.Read[Manifest](manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	edit(&m)
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	return file
}
func TestFreshGenesis(t *testing.T) {
	expected, err := jsonfile.Read[Commitments]("../spec/genesis/commitments.json")
	if err != nil {
		t.Fatal(err)
	}
	vector, err := jsonfile.Read[[]Record]("../spec/testvectors/genesis_state.json")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		i := approvedFixture(t)
		got, _ := json.Marshal(i.Records)
		want, _ := json.Marshal(vector)
		if _, allocated := i.Execution.Alloc[common.HexToAddress("0x4200000000000000000000000000000000001106")]; allocated {
			t.Fatal("retired predeploy address remains allocated")
		}
		if i.Commitments != expected || !bytes.Equal(got, want) {
			t.Fatal("published genesis commitments or records differ")
		}
		dir := t.TempDir()
		if err = i.Install(dir); err != nil {
			t.Fatal(err)
		}
		if err = i.Verify(dir); err != nil {
			t.Fatal(err)
		}
		if err = i.Install(dir); err == nil || err.Error() != "both genesis databases already exist; use verify" {
			t.Fatalf("reinstall existing Genesis: %v", err)
		}
		if err = i.Verify(dir); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGenesisWorkingStateOwnership(t *testing.T) {
	i := approvedFixture(t)
	a, err := i.BidState()
	if err != nil {
		t.Fatal(err)
	}
	first := a.Registered[0]
	member := a.Members[first]
	delete(a.Members, first)
	a.Registered[0]++
	b, err := i.BidState()
	if err != nil || b.Registered[0] != first || b.Members[first] != member {
		t.Fatal("opening Genesis reused mutable ledger state", err)
	}
	if err = b.RestoreCommitments(); err != nil || common.Hash(b.Tree.Root()) != i.Commitments.ConsensusStateRoot {
		t.Fatal("working state does not reproduce committed rows", err)
	}
}

// Preserve total supply so only bid eligibility can invalidate these manifests.
func setAllBonds(m *Manifest, bond uint64) {
	for i, member := range m.Sequencers {
		m.LiquidGwei += member.BondGwei
		m.LiquidGwei -= bond
		m.Sequencers[i].BondGwei = bond
	}
}
func TestGenesisBondAdmission(t *testing.T) {
	path := writeManifest(t, func(m *Manifest) {
		m.LiquidGwei += m.Sequencers[0].BondGwei - (m.MinBondGwei - 1)
		m.Sequencers[0].BondGwei = m.MinBondGwei - 1
	})
	if _, err := Build(path, authorityPath, evidencePath, "../contracts/out"); err == nil || err.Error() != "genesis bond below minimum" {
		t.Fatal(err)
	}
}
func TestRewardPoolBoundaries(t *testing.T) {
	for _, pool := range []uint64{0, 4, 5} {
		path := writeManifest(t, func(m *Manifest) {
			m.LiquidGwei += m.RewardPoolGwei - pool
			m.RewardPoolGwei = pool
			m.Economics.FixedRewardGwei = 5
		})
		i := image(t, path)
		s, err := i.BidState()
		if err != nil {
			t.Fatal(err)
		}
		next, _, err := s.BeginNormal(1)
		if err != nil {
			t.Fatal(err)
		}
		out, err := next.EndNormal(state.RequestContext{Parent: &s, Height: 1, ExecutionHeight: 1}, state.WinningBid(0, 1), nil)
		want := uint64(0)
		if pool == 5 {
			want = 5
		}
		if err != nil || out.Rewards.PaidFixedRewardGwei != want || out.Rewards.BidGwei != 1 || out.Rewards.Coinbase != common.Address(s.Members[0].Beneficiary) || next.Custody.RewardPoolGwei != pool-want || next.Members[1] != s.Members[1] {
			t.Fatal(out, err)
		}
		if s.Custody.RewardPoolGwei != pool || s.Members[1].ActiveGwei != 21000 {
			t.Fatal("mutated parent")
		}
	}
}

// Each role proof binds the network, index, owner and beneficiary.
func signFixtureRole(t *testing.T, instance common.Hash, index uint64, owner common.Address, role *Role) {
	t.Helper()
	for seed := byte(1); seed <= 16; seed++ {
		k, err := crypto.ToECDSA(common.LeftPadBytes([]byte{seed}, 32))
		if err != nil {
			t.Fatal(err)
		}
		key := testkeys.Key{Private: k}
		pub := key.PublicKey()
		if !bytes.Equal(pub.PublicKey, role.Key) {
			continue
		}
		network := protocol.NetworkInstanceID(instance)
		var digest common.Hash
		if owner == (common.Address{}) {
			digest = protocol.ValidatorGenesisProofDigest(network, role.Beneficiary, pub)
		} else {
			digest = protocol.SequencerGenesisProofDigest(network, index, owner, role.Beneficiary, pub)
		}
		pop, err := key.SignDigest(t.Context(), digest)
		if err != nil {
			t.Fatal(err)
		}
		role.ProofOfPossession = hexutil.Bytes(pop)
		return
	}
	t.Fatal("missing fixture key")
}
func signFixtureNetwork(t *testing.T, m *Manifest) {
	t.Helper()
	signFixtureRole(t, m.Instance, 0, common.Address{}, &m.Validator)
	for i := range m.Sequencers {
		member := &m.Sequencers[i]
		signFixtureRole(t, m.Instance, uint64(i), member.Owner, &member.Role)
	}
}
func TestGenesisAtMinimumBond(t *testing.T) {
	image, err := Build(writeManifest(t, func(m *Manifest) { setAllBonds(m, m.MinBondGwei) }), authorityPath, evidencePath, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	s, err := image.BidState()
	if err != nil || s.ValidateBid(1, 0) != nil || s.ValidateBid(1, 1) != nil {
		t.Fatal("independently funded bids should be eligible", err)
	}
}

func TestRejectGenesisInputs(t *testing.T) {
	badKey := make([]byte, 1951)
	for _, tc := range []struct {
		name, want string
		edit       func(*Manifest)
	}{
		{"bond below minimum", "genesis bond below minimum", func(m *Manifest) { setAllBonds(m, m.MinBondGwei-1) }},
		{"jail duration outside protocol range", "genesis duration outside protocol range", func(m *Manifest) { m.Economics.JailSeconds = state.MaxDurationSeconds + 1 }},
		{"principal delay outside protocol range", "genesis duration outside protocol range", func(m *Manifest) { m.Economics.WithdrawalDelaySeconds = state.MaxDurationSeconds + 1 }},
		{"missing operations owner", "missing genesis role", func(m *Manifest) { m.OperationsVaultOwner = common.Address{} }},
		{"missing key reveal fee", "invalid genesis key reveal fee or timeout", func(m *Manifest) { m.KeyRevealDAFeeWei = nil }},
		{"zero key reveal timeout", "invalid genesis key reveal fee or timeout", func(m *Manifest) { m.Economics.KeyRevealTimeout = 0 }},
		{"one-height key reveal timeout", "invalid genesis key reveal fee or timeout", func(m *Manifest) { m.Economics.KeyRevealTimeout = 1 }},
		{"key reveal timeout outside protocol range", "invalid genesis key reveal fee or timeout", func(m *Manifest) {
			m.Economics.KeyRevealTimeout = state.MaxKeyRevealTimeout + 1
		}},
		{"no positive bid", "invalid genesis auction parameters", func(m *Manifest) { m.MaxBidGwei = 0 }},
		{"invalid validator", "incorrect native public key length", func(m *Manifest) { m.Validator.Key = badKey }},
		{"invalid second sequencer key", "incorrect native public key length", func(m *Manifest) { m.Sequencers[1].Key = badKey }},
		{"duplicate sequencer key", "invalid sequencer identity", func(m *Manifest) {
			m.Sequencers[1].Key = m.Sequencers[0].Key
			signFixtureRole(t, m.Instance, 1, m.Sequencers[1].Owner, &m.Sequencers[1].Role)
		}},
		{"double counted bond", "native supply mismatch", func(m *Manifest) { m.SupplyGwei += m.Sequencers[0].BondGwei }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Build(writeManifest(t, tc.edit), authorityPath, evidencePath, "../contracts/out")
			if err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
func TestRejectDatabaseMismatch(t *testing.T) {
	i := approvedFixture(t)
	dir := t.TempDir()
	if err := i.Install(dir); err != nil {
		t.Fatal(err)
	}
	foreign := image(t, writeManifest(t, func(m *Manifest) { m.OperationsVaultOwner = m.TreasuryOwner }))
	other := t.TempDir()
	if err := foreign.Install(other); err != nil {
		t.Fatal(err)
	}
	el := filepath.Join(dir, "genesis", "el")
	if err := os.Rename(el, filepath.Join(dir, "saved")); err != nil {
		t.Fatal(err)
	}
	if err := i.Verify(dir); err == nil || !strings.HasPrefix(err.Error(), "open EL:") {
		t.Fatalf("missing EL: %v", err)
	}
	if err := i.Install(dir); err == nil || !strings.Contains(err.Error(), "missing or inaccessible el database") {
		t.Fatalf("partial installation: %v", err)
	}
	if err := os.Rename(filepath.Join(other, "genesis", "el"), el); err != nil {
		t.Fatal(err)
	}
	if err := i.Verify(dir); err == nil || err.Error() != "EL genesis header mismatch" {
		t.Fatalf("mixed genesis installations: %v", err)
	}
	if err := os.Rename(el, filepath.Join(other, "genesis", "el")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "saved"), el); err != nil {
		t.Fatal(err)
	}
	if err := i.Verify(dir); err != nil {
		t.Fatal("restored database pair", err)
	}
	db, err := pebble.New(filepath.Join(dir, "genesis", "cl"), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Delete(i.Records[0].Path[:]); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err = i.Verify(dir); err == nil || err.Error() != fmt.Sprintf("CL namespace %d differs", i.Records[0].Namespace) {
		t.Fatal("missing CL preimage", err)
	}
}
func TestMissingExecutionCode(t *testing.T) {
	i := approvedFixture(t)
	dir := t.TempDir()
	if err := i.Install(dir); err != nil {
		t.Fatal(err)
	}
	db, err := pebble.New(filepath.Join(dir, "genesis", "el"), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	rawdb.DeleteCode(db, crypto.Keccak256Hash(i.FreshExecutionAccount(systemAddresses.L1Origin).Code))
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err = i.Verify(dir); err == nil || err.Error() != fmt.Sprintf("EL account %s differs", systemAddresses.L1Origin) {
		t.Fatalf("missing L1Origin runtime: %v", err)
	}
}

// Recompute the block commitments after each alteration. A root equality check
// alone would accept these images; the installed-state checks must reject them.
func TestRejectInvalidCommittedPredeploy(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		alter      func(*Image)
	}{
		{"wrong operations vault runtime", "unapproved operations vault runtime", func(i *Image) {
			acc := i.Execution.Alloc[systemAddresses.L2OperationsVault]
			acc.Code = append(acc.Code, 0)
			i.Execution.Alloc[systemAddresses.L2OperationsVault] = acc
		}},
		{"wrong operations vault owner", fmt.Sprintf("predeploy %s owner() differs", systemAddresses.L2OperationsVault), func(i *Image) {
			acc := i.Execution.Alloc[systemAddresses.L2OperationsVault]
			acc.Storage[common.Hash{}] = common.BytesToHash(i.manifest.TreasuryOwner[:])
		}},
		{"pending operations owner", fmt.Sprintf("predeploy %s pendingOwner() differs", systemAddresses.L2OperationsVault), func(i *Image) {
			acc := i.Execution.Alloc[systemAddresses.L2OperationsVault]
			acc.Storage[common.HexToHash("0x01")] = common.BytesToHash(i.manifest.TreasuryOwner[:])
		}},
		{"wrong L1Origin", fmt.Sprintf("predeploy %s latest() differs", systemAddresses.L1Origin), func(i *Image) {
			acc := i.Execution.Alloc[systemAddresses.L1Origin]
			for k, v := range acc.Storage {
				if v == i.origin.StateRoot {
					acc.Storage[k] = common.HexToHash("0x01")
					return
				}
			}
		}},
		{"enabled reserve", fmt.Sprintf("predeploy %s is not disabled", systemAddresses.L2NativeReserve), func(i *Image) {
			acc := i.Execution.Alloc[systemAddresses.L2NativeReserve]
			acc.Code = []byte{0}
			i.Execution.Alloc[systemAddresses.L2NativeReserve] = acc
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := image(t, manifestPath)
			tc.alter(i)
			b := i.Execution.ToBlock()
			if i.Commitments.ExecutionBlockHash == b.Hash() {
				t.Fatal("test failed to alter execution state")
			}
			i.Commitments.ExecutionStateRoot = b.Root()
			i.Commitments.ExecutionBlockHash = b.Hash()
			configRoot, err := protocol.HashTreeRoot(&initialExecutionConfig)
			if err != nil {
				t.Fatal(err)
			}
			i.Commitments.GenesisBlockID, err = headerID(i.manifest, i.Commitments, configRoot)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err = i.Install(dir); err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if _, err = os.Stat(filepath.Join(dir, "genesis")); !os.IsNotExist(err) {
				t.Fatal("invalid image was published")
			}
		})
	}
}

func TestL2ETHStorageLayout(t *testing.T) {
	var artifact struct {
		StorageLayout struct {
			Storage []struct {
				Label, Slot string
				Offset      int
			}
		}
	}
	src, err := os.ReadFile("../contracts/out/L2ETH.sol/L2ETH.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(src, &artifact); err != nil {
		t.Fatal(err)
	}
	fields := []string{"_balances", "_allowances", "_totalSupply", "_name", "_symbol", "l1Token", "l2Bridge"}
	slots := artifact.StorageLayout.Storage
	if len(slots) != len(fields) {
		t.Fatalf("unexpected layout: %v", slots)
	}
	for index, slot := range slots {
		if slot.Label != fields[index] || slot.Slot != strconv.Itoa(index) || slot.Offset != 0 {
			t.Fatalf("slot %d differs: %v", index, slot)
		}
	}
}

func TestGenesisAddressConflicts(t *testing.T) {
	for _, recipient := range []common.Address{systemAddresses.L2Outbox, params.BeaconRootsAddress} {
		t.Run(recipient.Hex(), func(t *testing.T) {
			manifest := writeManifest(t, func(m *Manifest) { m.LiquidRecipient = recipient })
			_, err := Build(manifest, authorityPath, evidencePath, "../contracts/out")
			if err == nil || !strings.Contains(err.Error(), "liquid account collides with system deployment") {
				t.Fatalf("expected address rejection, got %v", err)
			}
		})
	}
}

func TestGenesisAuctionBounds(t *testing.T) {
	for _, source := range []string{"../spec/genesis/manifest.json", "../spec/testvectors/migration/network/manifest.json"} {
		m, err := ReadManifest(source)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range []uint64{0, 1, 300, 301, 600, state.MaxDurationSeconds} {
			m.Economics.JailSeconds = d
			if _, err := m.validateNativeGenesis(); err != nil {
				t.Fatal(source, d, err)
			}
		}
		for _, boost := range []uint64{0, 1999, 2000, 2001, 5000} {
			m.MaxBondBoostBPS = boost
			_, err := m.validateNativeGenesis()
			if boost <= 2000 && err != nil || boost > 2000 && (err == nil || err.Error() != "invalid genesis auction parameters") {
				t.Fatal(source, boost, err)
			}
		}
	}
}

func TestManifestSlashPresence(t *testing.T) {
	for _, source := range []string{manifestPath, "../spec/testvectors/migration/network/manifest.json"} {
		t.Run(filepath.Base(filepath.Dir(source)), func(t *testing.T) {
			original, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			base, err := ReadManifest(source)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			file := filepath.Join(dir, "manifest.json")
			const slashField = "Economics.SlashBPS"
			const invalidBounds = "invalid genesis auction parameters"
			for _, tc := range []struct{ name, field, value, wantErr string }{
				{"no economics", "Economics", "", slashField},
				{"null economics", "Economics", "null", slashField},
				{"invalid economics", "Economics", "[]", slashField},
				{"missing", "SlashBPS", "", slashField},
				{"null", "SlashBPS", "null", slashField},
				{"negative", "SlashBPS", "-1", slashField},
				{"string", "SlashBPS", `"1"`, slashField},
				{"fraction", "SlashBPS", "1.25", slashField},
				{"overflow", "SlashBPS", "18446744073709551616", slashField},
				{"zero", "SlashBPS", "0", ""},
				{"minimum", "SlashBPS", strconv.FormatUint(base.MinBondGwei, 10), ""},
				{"full rate", "SlashBPS", "10000", ""}, {"above 100 percent", "SlashBPS", "10001", invalidBounds},
				{"missing minimum", "MinBondGwei", "", invalidBounds},
				{"missing maximum", "MaxBidGwei", "", invalidBounds},
				{"missing cap", "MaxBondGwei", "", invalidBounds},
				{"missing boost", "MaxBondBoostBPS", "", "missing auction boost"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var manifest, econ map[string]json.RawMessage
					if err := json.Unmarshal(original, &manifest); err != nil {
						t.Fatal(err)
					}
					target := manifest
					if tc.field == "SlashBPS" {
						if err := json.Unmarshal(manifest["Economics"], &econ); err != nil {
							t.Fatal(err)
						}
						target = econ
					}
					if tc.value == "" {
						delete(target, tc.field)
					} else {
						target[tc.field] = json.RawMessage(tc.value)
					}
					if econ != nil {
						raw, err := json.Marshal(econ)
						if err != nil {
							t.Fatal(err)
						}
						manifest["Economics"] = raw
					}
					raw, err := json.Marshal(manifest)
					if err != nil {
						t.Fatal(err)
					}
					if err = os.WriteFile(file, raw, 0600); err != nil {
						t.Fatal(err)
					}
					m, err := ReadManifest(file)
					if tc.wantErr != "" && tc.wantErr != invalidBounds {
						if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
							t.Fatalf("want %s, got %v", tc.wantErr, err)
						}
						for _, build := range []func(string, string) (*Image, error){BuildNetwork, BuildInstalled} {
							if _, err := build(dir, ""); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
								t.Fatal("build or restart", err)
							}
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if tc.field == "SlashBPS" && strconv.FormatUint(m.Economics.SlashBPS, 10) != tc.value {
						t.Fatal("changed slash")
					}
					_, err = m.validateNativeGenesis()
					if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
						t.Fatal("auction bounds", err)
					}
				})
			}
		})
	}
}
