// Package genesis builds the fixed fresh development profile.
package genesis

import (
	"bytes"
	"cmp"

	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/holiman/uint256"
	dynssz "github.com/pk910/dynamic-ssz"

	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

type Role struct {
	Algorithm         uint16
	ProofOfPossession hexutil.Bytes
	Key               hexutil.Bytes
	Beneficiary       common.Address
}
type Member struct {
	Role
	Owner    common.Address
	BondGwei uint64
}

// initialMember supplies both the authenticated rows and the node's working state.
func (r Role) signingKey() protocol.SigningKey {
	return protocol.SigningKey{Algorithm: r.Algorithm, PublicKey: bytes.Clone(r.Key)}
}

func (m Manifest) initialMember(index, pending uint64) state.Member {
	input := m.Sequencers[index-1]
	var member state.Member
	member.Key = input.signingKey().Record(protocol.NetworkInstanceID(m.Instance))
	member.Owner, member.Beneficiary = state.Address(input.Owner), state.Address(input.Beneficiary)
	member.Permission = true
	member.ActiveGwei, member.PendingGwei = input.BondGwei, pending
	if m.Migration != nil {
		_, member.EverQualified = m.Migration.HistoricalQualificationRefs[index]
	}
	member.Qualify(m.MinBondGwei)
	return member
}

type Manifest struct {
	Migration              *FinalMigrationManifest `json:",omitempty"`
	GenericBridge          *GenericBridge          `json:",omitempty"`
	ExecutionGenesisHeight uint64                  `json:",omitempty"`
	HubUpgrades            HubSchedule
	ExecutionProfileID     common.Hash
	Instance               common.Hash
	ChainID                uint64
	Validator              Role
	Sequencers             []Member
	LiquidRecipient        common.Address
	HubOwner               common.Address
	KeyRevealDAFeeWei      *hexutil.Big
	TreasuryOwner          common.Address
	OperationsVaultOwner   common.Address
	FeeLedgerOwner         common.Address
	Economics              economics
	DA                     protocol.DAParameters
	MinBondGwei            uint64
	MaxBidGwei             uint64
	RewardPoolGwei         uint64
	ReserveGwei            uint64
	LiquidGwei             uint64
	SupplyGwei             uint64
}
type Commitments struct {
	ConsensusStateRoot, ExecutionStateRoot, GenesisBlockID, ExecutionBlockHash common.Hash
	MigrationManifestHash                                                      common.Hash `json:",omitzero"`
}

const (
	sourceAnchor  uint16 = 9
	initialSupply uint16 = 17
)

type Record struct {
	Namespace       uint16
	Key, Value      hexutil.Bytes
	Path, ValueRoot common.Hash
	Proof           hexutil.Bytes
}
type origin struct {
	BlockNumber, Timestamp                                               uint64
	BlockHash, StateRoot, EthereumNetworkIdentity, AuthenticationVersion common.Hash
}
type sequencer = state.SequencerRole
type bond = state.Bond
type discipline = state.Discipline
type economics struct{ SlashGwei, FixedRewardGwei, JailSeconds, WithdrawalDelaySeconds, KeyRevealTimeout uint64 }
type auction struct{ MinBondGwei, MaxBidGwei uint64 }
type custody = state.Custody
type queues struct{ FIFOHead, FIFOTail, NextWithdrawalIndex uint64 }
type anchorValue struct {
	Origin           origin
	BeaconRoot       common.Hash
	BeaconSlot       uint64
	BaseFee, BlobFee [32]byte
	ForkVersion      [4]byte
}

var codec = dynssz.NewDynSsz(nil)

//go:embed profile.json
var profileBytes []byte
var development struct {
	ExecutionConfig         executionConfig
	HubCodeHashes           [3]common.Hash
	DepositEscrowCodeHash   common.Hash
	OperationsVaultCodeHash common.Hash
	SystemAddresses         json.RawMessage // Fixed protocol addresses are also published for Rust and JavaScript.

	ProtocolProfileID, ExecutionProfileID, AuthenticationVersion, BlockIDDomain common.Hash
	ExecutionParameters                                                         protocol.ExecutionParameters
	OriginCapacity                                                              uint64
}

func init() {
	decoder := json.NewDecoder(bytes.NewReader(profileBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&development); err != nil {
		panic(err)
	}
}

func projection(a l1source.Anchor, authority l1source.Authority) origin {
	return origin{a.Number, a.Time, a.Execution, a.State, authority.Genesis, development.AuthenticationVersion}
}
func (r Role) verify(instance common.Hash, index uint64, owner common.Address, policy protocol.SignaturePolicy) error {
	key := r.signingKey()
	digest := protocol.GenesisProofDigest(protocol.NetworkInstanceID(instance), index, owner, r.Beneficiary, key)
	return policy.VerifyDigest(protocol.SignDigest(digest), r.ProofOfPossession, key)
}
func (m Manifest) validateMembers() (*big.Int, error) {
	id, _ := profileIDs(m.ExecutionProfileID, m.HubUpgrades, 0)
	policy := protocol.SignaturePolicyFor(id)
	if err := m.Validator.verify(m.Instance, 0, common.Address{}, policy); err != nil {
		return nil, err
	}
	if m.Migration != nil {
		for index, ref := range m.Migration.HistoricalQualificationRefs {
			if index == 0 || index > uint64(len(m.Sequencers)) || ref == "" {
				return nil, errors.New("invalid historical qualification reference")
			}
		}
	}
	totalBond := new(big.Int)
	keys := make(map[protocol.Hash]bool)
	eligible := false
	for i, member := range m.Sequencers {
		if err := member.verify(m.Instance, uint64(i+1), member.Owner, policy); err != nil {
			return nil, err
		}

		if keys[member.signingKey().ID(protocol.NetworkInstanceID(m.Instance))] || member.Beneficiary == (common.Address{}) || member.Owner == (common.Address{}) {
			return nil, errors.New("invalid sequencer identity")
		}
		keys[member.signingKey().ID(protocol.NetworkInstanceID(m.Instance))] = true
		eligible = eligible || member.BondGwei >= m.MinBondGwei
		totalBond.Add(totalBond, new(big.Int).SetUint64(member.BondGwei))
	}
	if len(m.Sequencers) > protocol.MaxSequencers || !eligible || m.MinBondGwei == 0 || m.MaxBidGwei == 0 {
		return nil, errors.New("no eligible bidder or zero maximum bid")
	}
	return totalBond, nil
}

type nativeEntry struct {
	ns    uint16
	key   []byte
	value any
}

func (v nativeEntry) put(tree *state.Tree) (Record, error) {
	encoded, err := codec.MarshalSSZ(v.value)
	if err != nil {
		return Record{}, err
	}
	root, err := codec.HashTreeRoot(v.value)
	if err != nil {
		return Record{}, err
	}
	path, err := tree.PutTypedValue(v.ns, v.key, root)
	if err != nil {
		return Record{}, err
	}
	return Record{v.ns, v.key, encoded, common.Hash(path), root, nil}, nil
}

func native(m Manifest, a l1source.Anchor, authority l1source.Authority) ([]Record, common.Hash, error) {
	var zero common.Hash
	if err := development.ExecutionParameters.Validate(development.ExecutionParameters.TargetGasLimit); err != nil {
		return nil, zero, err
	}
	totalBond, err := m.validateNativeGenesis()
	if err != nil {
		return nil, zero, err
	}
	tree := state.New(protocol.NetworkInstanceID(m.Instance))

	due, pending, unpaid, byMember, err := m.principalQueues(a.Time)
	if err != nil {
		return nil, zero, err
	}
	network := protocol.NetworkInstanceID(m.Instance)
	validatorKey := m.Validator.signingKey().Record(network)
	validatorID := validatorKey.KeyID
	entries := []nativeEntry{
		{state.ValidatorNamespace, nil, &state.ValidatorRole{KeyID: validatorID, Beneficiary: state.Address(m.Validator.Beneficiary)}},
		{state.KeyRecordNamespace, validatorID[:], &validatorKey},
		{state.AuctionNamespace, nil, &auction{m.MinBondGwei, m.MaxBidGwei}},
		{state.CustodyNamespace, nil, &custody{BondGwei: totalBond.Uint64(), RewardPoolGwei: m.RewardPoolGwei, UnpaidPrincipalGwei: unpaid}},
		{state.QueueNamespace, nil, &queues{FIFOTail: uint64(len(due))}},
		{sourceAnchor, nil, anchorRecord(a, authority)},
		{state.LastIndexNamespace, nil, &struct{ LastIndex uint64 }{uint64(len(m.Sequencers))}},
		{state.HeapNamespace, nil, &struct{ HeapSize uint64 }{uint64(len(pending))}},
		{state.HubConsumptionNamespace, nil, &struct{ ConsumedSequence uint64 }{uint64(len(due) + len(pending))}},
		{state.PendingKeyCountNamespace, nil, new(uint64)},
		{state.PendingKeySequencesNamespace, nil, new(state.PendingKeySequences)},
		{state.EconomicsNamespace, nil, &m.Economics},
		{state.DANamespace, nil, &m.DA},
		{state.ExecutionNamespace, nil, &development.ExecutionParameters},
		{initialSupply, nil, &struct{ InitialSupplyGwei uint64 }{m.SupplyGwei}},
	}
	registered := map[protocol.Hash]bool{validatorID: true}
	for i := range m.Sequencers {
		idx := binary.LittleEndian.AppendUint64(nil, uint64(i+1))
		initial := m.initialMember(uint64(i+1), byMember[uint64(i+1)])
		id := initial.Key.KeyID
		role := initial.Role(id)
		if !registered[id] {
			entries = append(entries, nativeEntry{state.KeyRecordNamespace, id[:], &initial.Key})
			registered[id] = true
		}
		entries = append(entries, nativeEntry{state.IdentityNamespace, idx, &role},
			nativeEntry{state.SequencerBondNamespace, idx, &initial.Bond},
			nativeEntry{state.DisciplineNamespace, idx, &initial.Discipline}, nativeEntry{state.NominationNamespace, idx, &struct {
				Nominee         common.Address
				RequestSequence uint64
			}{}})
	}
	for j, r := range due {
		entries = append(entries, nativeEntry{state.RequestRecordNamespace, binary.LittleEndian.AppendUint64(nil, r.Sequence), &r}, nativeEntry{state.PaymentItemNamespace, binary.LittleEndian.AppendUint64(nil, uint64(j)), &r.Sequence})
	}
	for j, r := range pending {
		entries = append(entries, nativeEntry{state.RequestRecordNamespace, binary.LittleEndian.AppendUint64(nil, r.Sequence), &r}, nativeEntry{state.HeapNodeNamespace, binary.LittleEndian.AppendUint64(nil, uint64(j)), &struct{ At, Sequence uint64 }{r.MatureAt, r.Sequence}})
	}
	var records []Record
	for _, v := range entries {
		r, err := v.put(tree)
		if err != nil {
			return nil, zero, err
		}
		records = append(records, r)
	}
	if m.Migration != nil {
		for _, c := range m.Migration.Claims {
			r, err := c.put(tree, m.Instance)
			if err != nil {
				return nil, zero, err
			}
			records = append(records, r)
		}
	}
	for i := range records {
		records[i].Proof = tree.SiblingProof(protocol.Hash(records[i].Path))
	}
	return records, common.Hash(tree.Root()), nil
}
func headerID(m Manifest, c Commitments, executionConfigRoot common.Hash) (common.Hash, error) {
	proto, exec := profileIDs(m.ExecutionProfileID, m.HubUpgrades, 0)
	h := struct {
		Instance, ProtocolProfile, ExecutionProfile common.Hash
		HubUpgrades                                 [2]uint64
		HubCodeHashes                               [3]common.Hash
		H, E, ChainID                               uint64
		ConsensusStateRoot, ExecutionBlockHash      common.Hash
		ExecutionConfigRoot                         common.Hash
	}{m.Instance, proto, exec, m.HubUpgrades, development.HubCodeHashes, 0, m.ExecutionGenesisHeight, m.ChainID, c.ConsensusStateRoot, c.ExecutionBlockHash, executionConfigRoot}
	root, err := codec.HashTreeRoot(&h)
	if err != nil {
		return common.Hash{}, fmt.Errorf("header: %w", err)
	}
	domain := protocol.BlockIDDomain(development.BlockIDDomain)
	return common.Hash(protocol.DeriveBlockID(root, domain)), nil
}

func anchorRecord(a l1source.Anchor, authority l1source.Authority) *anchorValue {
	base, _ := uint256.FromBig(a.BaseFee)
	blob, _ := uint256.FromBig(a.BlobFee)
	var baseLE, blobLE [32]byte
	_, _ = base.MarshalSSZInto(baseLE[:])
	_, _ = blob.MarshalSSZInto(blobLE[:])
	return &anchorValue{projection(a, authority), a.Finality, a.BeaconSlot, baseLE, blobLE, a.ForkVersion}
}

func (m Manifest) validateNativeGenesis() (*big.Int, error) {
	var zero common.Hash
	if m.Instance == zero || m.ChainID == 0 {
		return nil, errors.New("missing network identity")
	}
	if slices.Contains([]common.Address{m.Validator.Beneficiary, m.HubOwner, m.TreasuryOwner, m.OperationsVaultOwner, m.FeeLedgerOwner}, common.Address{}) || m.Migration == nil && m.LiquidRecipient == (common.Address{}) {
		return nil, errors.New("missing genesis role")
	}
	totalBond, err := m.validateMembers()
	if err != nil {
		return nil, err
	}
	if m.Economics.JailSeconds > state.MaxDurationSeconds || m.Economics.WithdrawalDelaySeconds > state.MaxDurationSeconds {
		return nil, errors.New("genesis duration outside profile range")
	}
	if m.KeyRevealDAFeeWei == nil || m.KeyRevealDAFeeWei.ToInt().Sign() < 0 || m.KeyRevealDAFeeWei.ToInt().BitLen() > 256 ||
		m.Economics.KeyRevealTimeout < state.MinKeyRevealTimeout || m.Economics.KeyRevealTimeout > state.MaxKeyRevealTimeout {
		return nil, errors.New("invalid genesis key reveal fee or timeout")
	}
	if m.Economics.SlashGwei > m.MinBondGwei || m.DA.Rate == 0 || m.DA.BlobWeight|m.DA.ExecutionWeight == 0 || m.DA.Minimum > m.DA.Maximum {
		return nil, errors.New("invalid genesis parameters")
	}
	sum := new(big.Int).Add(totalBond, new(big.Int).SetUint64(m.RewardPoolGwei))
	sum.Add(sum, new(big.Int).SetUint64(m.ReserveGwei))
	if m.Migration == nil {
		sum.Add(sum, new(big.Int).SetUint64(m.LiquidGwei))
		if sum.Cmp(new(big.Int).SetUint64(m.SupplyGwei)) != 0 {
			return nil, errors.New("native supply mismatch")
		}
	} else if !totalBond.IsUint64() {
		return nil, errors.New("migration bond total overflows custody")
	}
	return totalBond, nil
}

func (m Manifest) principalQueues(timestamp uint64) (due, pending []state.RequestRecord, unpaid uint64, byMember map[uint64]uint64, err error) {
	byMember = map[uint64]uint64{}
	if m.Migration != nil {
		seen := map[common.Hash]bool{}
		for j, p := range m.Migration.Principals {
			if p.ID == (common.Hash{}) || seen[p.ID] || p.Entity == 0 || p.Entity > uint64(len(m.Sequencers)) || p.AmountGwei == 0 || p.AmountGwei > math.MaxUint64-unpaid || p.Applicant == (common.Address{}) || p.Recipient == (common.Address{}) {
				return nil, nil, 0, nil, errors.New("invalid migrated principal identity or amount")
			}
			seen[p.ID] = true
			unpaid += p.AmountGwei
			byMember[p.Entity] += p.AmountGwei

			r := state.RequestRecord{ID: p.ID, Sequence: uint64(j + 1), Entity: p.Entity, Amount: p.AmountGwei, MatureAt: p.MatureAt, Kind: protocol.WithdrawPrincipal, Status: state.Reserved, Applicant: state.Address(p.Applicant), Recipient: state.Address(p.Recipient)}
			if p.MatureAt <= timestamp {
				r.EnqueueE = m.ExecutionGenesisHeight
				r.QueuePosition = uint64(len(due))
				due = append(due, r)
			} else {
				pending = append(pending, r)
			}
		}
		slices.SortFunc(pending, func(a, b state.RequestRecord) int {
			if c := cmp.Compare(a.MatureAt, b.MatureAt); c != 0 {
				return c
			}
			return cmp.Compare(a.Sequence, b.Sequence)
		})
	}
	return due, pending, unpaid, byMember, nil
}
