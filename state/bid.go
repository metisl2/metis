package state

import (
	"encoding/binary"
	"errors"
	"maps"
	"math"

	"github.com/metisl2/metis/protocol"

	"github.com/holiman/uint256"
	dynssz "github.com/pk910/dynamic-ssz"
)

const (
	SequencerBondNamespace uint16 = 5
	CustodyNamespace       uint16 = 7
	DisciplineNamespace    uint16 = 11
)

// These values use the canonical SSZ field order in the Genesis profile.
type Bond struct {
	ActiveGwei, PendingGwei uint64
	EverQualified           bool
}
type Custody struct{ BondGwei, RewardPoolGwei, PendingPenaltyGwei, UnpaidPrincipalGwei uint64 }

type Discipline struct {
	JailUntil                        uint64
	SlashRestricted, Exiting, Exited bool
}
type Member struct {
	Discipline
	Bond
	Identity
	Nomination
}
type NativeConfig struct {
	Ledger                              Ledger
	ValidatorKey                        protocol.KeyRecord
	Delay, KeyRevealTimeout             uint64
	DA                                  protocol.DAParameters
	ConsumedSequence                    uint64
	FixedReward, SlashGwei, JailSeconds uint64
	Custody                             Custody
	MinBond, MaxBid                     uint64
	Validator                           Address
	Execution                           protocol.ExecutionParameters
}
type BidState struct {
	NativeConfig

	Tree    Tree
	Members map[uint64]Member
}

var nativeCodec = dynssz.NewDynSsz(nil)

// ApplyBid returns the isolated successor. Only the winning transition is installed.
func (parent BidState) ApplyBid(index, amount uint64) (BidState, error) {
	if err := parent.ValidateBid(index, amount); err != nil {
		return BidState{}, err
	}
	next, err := parent.beginHeight()
	if err != nil {
		return BidState{}, err
	}
	err = next.award(index, amount)
	return next, err
}

func (parent BidState) beginHeight() (BidState, error) {
	next := parent
	next.Members = maps.Clone(parent.Members)
	err := next.qualifyMembers()
	return next, err
}

func (next *BidState) award(index, amount uint64) error {
	member := next.Members[index]
	member.ActiveGwei -= amount
	next.Members[index] = member
	if next.FixedReward > 0 && next.Custody.RewardPoolGwei >= next.FixedReward {
		next.Custody.RewardPoolGwei -= next.FixedReward
		key := RewardKey{Kind: SequencerRewardClaimable, Index: index, Beneficiary: member.Beneficiary}
		if err := next.credit(key, next.FixedReward); err != nil {
			return err
		}
	}
	next.Custody.PendingPenaltyGwei = 0
	next.Custody.BondGwei -= amount
	if err := next.writeBalances(index, member); err != nil {
		return err
	}
	key := RewardKey{Kind: ValidatorBidClaimable, Beneficiary: next.Validator}
	if amount > 0 {
		return next.credit(key, amount)
	}
	return nil
}

// SequencerBeneficiary resolves the payout before any requests at this height.
func (parent BidState) SequencerBeneficiary(index, openTime uint64) (Address, error) {
	m := parent.Members[index]
	if m.JailUntil > openTime {
		return Address{}, errors.New("sequencer jailed at open")
	}
	if err := parent.ValidateBid(index, 0); err != nil {
		return Address{}, err
	}
	if m.Beneficiary == (Address{}) || m.Exited {
		return Address{}, errors.New("invalid sequencer beneficiary or exited member")
	}
	return m.Beneficiary, nil
}

func (parent BidState) ValidateBid(index, amount uint64) error {
	member, ok := parent.Members[index]
	if !ok || member.Exiting || member.SlashRestricted || !member.Permission || member.Exited || amount > parent.MaxBid || member.ActiveGwei < parent.MinBond || amount > member.ActiveGwei-parent.MinBond {
		return errors.New("bid outside parent budget")
	}
	return nil
}

func (next *BidState) writeBalances(index uint64, member Member) error {
	bondRoot, err := nativeCodec.HashTreeRoot(&member.Bond)
	if err != nil {
		return err
	}
	custodyRoot, err := nativeCodec.HashTreeRoot(&next.Custody)
	if err != nil {
		return err
	}
	if _, err = next.Tree.PutTypedValue(SequencerBondNamespace, binary.LittleEndian.AppendUint64(nil, index), bondRoot); err != nil {
		return err
	}
	if _, err = next.Tree.PutTypedValue(CustodyNamespace, nil, custodyRoot); err != nil {
		return err
	}
	return nil
}

func (parent BidState) ApplyDiscipline(index, now uint64, kind protocol.CommitResult) (BidState, error) {
	next, err := parent.beginHeight()
	if err != nil {
		return BidState{}, err
	}
	m := next.Members[index]
	switch kind {
	case protocol.NoReveal:
		if now > math.MaxUint64-parent.JailSeconds {
			return BidState{}, errors.New("jail deadline overflow")
		}
		m.JailUntil = now + parent.JailSeconds
	case protocol.InvalidPayload:
		if m.ActiveGwei < parent.SlashGwei {
			return BidState{}, errors.New("insufficient slash liability")
		}
		m.ActiveGwei -= parent.SlashGwei
		next.Custody.BondGwei -= parent.SlashGwei
		next.Custody.PendingPenaltyGwei += parent.SlashGwei
		m.SlashRestricted = true
		m.Qualify(next.MinBond)
		if err := next.writeBalances(index, m); err != nil {
			return BidState{}, err
		}
	default:
		return BidState{}, errors.New("invalid discipline outcome")
	}
	next.Members[index] = m
	value, err := nativeCodec.HashTreeRoot(&m.Discipline)
	if err != nil {
		return BidState{}, err
	}
	_, err = next.Tree.PutTypedValue(DisciplineNamespace, binary.LittleEndian.AppendUint64(nil, index), value)
	return next, err
}

func (s *BidState) credit(k RewardKey, amount uint64) error {
	return s.Tree.Apply([]Operation{{Key: k, Action: Credit, Amount: *uint256.NewInt(amount)}})
}

// RestoreCommitments rebuilds the mutable native leaves on a fresh Genesis tree.
func (s *BidState) RestoreCommitments() error {
	if err := s.Execution.Validate(s.Execution.TargetGasLimit); err != nil {
		return err
	}
	if len(s.Members) == 0 || len(s.Members) > protocol.MaxSequencers {
		return errors.New("invalid native snapshot size")
	}
	for i := uint64(1); i <= uint64(len(s.Members)); i++ {
		if err := s.putMember(i, s.Members[i]); err != nil {
			return err
		}
	}
	if err := s.commitConfig(); err != nil {
		return err
	}
	return s.CommitLedger()
}
