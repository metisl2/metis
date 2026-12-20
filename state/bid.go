package state

import (
	"errors"
	"math"
	"math/bits"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"

	dynssz "github.com/pk910/dynamic-ssz"
)

const (
	SequencerBondNamespace uint16 = 5
	CustodyNamespace       uint16 = 7
	DisciplineNamespace    uint16 = 11
)

// These values use the canonical SSZ field order in the Genesis specification.
type Bond struct {
	ActiveGwei, PendingGwei uint64
	BidBalanceGwei          uint64
}
type Custody struct{ BondGwei, RewardPoolGwei, PendingPenaltyGwei, UnpaidPrincipalGwei, BidBalanceGwei uint64 }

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
	Ledger                                           Ledger
	ValidatorKey                                     protocol.KeyRecord
	Delay, KeyRevealTimeout                          uint64
	DA                                               protocol.DAParameters
	ConsumedSequence                                 uint64
	FixedReward, SlashBPS, JailSeconds               uint64
	Custody                                          Custody
	MinBond, MaxBid                                  uint64
	Validator                                        Address
	Execution                                        protocol.ExecutionParameters
	MaxBondGwei, MaxBondBoostBPS, LastSequencerIndex uint64
	HasSequencerIndex                                bool
	Registered                                       []uint64
}
type BidState struct {
	// The release schedule selects decoders for original queued bytes. It is not ledger state.
	Schedule protocol.Schedule
	NativeConfig

	Tree    Tree
	Members map[uint64]Member
}

var nativeCodec = dynssz.NewDynSsz(nil)

type Rewards struct {
	Coinbase, ValidatorBeneficiary common.Address
	PaidFixedRewardGwei, BidGwei   uint64
}

func (parent BidState) beginHeight() BidState {
	next := parent
	next.Members = make(map[uint64]Member, len(parent.Registered))
	for _, i := range parent.Registered {
		next.Members[i] = parent.Members[i]
	}
	next.Registered = slices.Clone(parent.Registered)
	return next
}

func (next *BidState) award(index, amount uint64) (Rewards, error) {
	m := next.Members[index]
	if amount > m.BidBalanceGwei || amount > next.Custody.BidBalanceGwei {
		return Rewards{}, errors.New("insufficient bid balance")
	}
	pay := Rewards{Coinbase: common.Address(m.Beneficiary), ValidatorBeneficiary: common.Address(next.Validator), BidGwei: amount}
	m.BidBalanceGwei -= amount
	next.Members[index] = m
	next.Custody.BidBalanceGwei -= amount
	if next.Custody.RewardPoolGwei >= next.FixedReward {
		pay.PaidFixedRewardGwei = next.FixedReward
		next.Custody.RewardPoolGwei -= next.FixedReward
	}
	next.Custody.PendingPenaltyGwei = 0
	return pay, next.writeBalances(index, m)
}

func (m Member) Recoverable(minimum uint64) bool {
	return !m.Exiting && !m.Exited && !m.SlashRestricted && m.Permission && m.ActiveGwei >= minimum
}

func (s BidState) ActiveSequencerIndices(openTime uint64) []uint64 {
	active := make([]uint64, 0, len(s.Registered))
	for _, i := range s.Registered {
		if m := s.Members[i]; m.Recoverable(s.MinBond) && m.JailUntil <= openTime {
			active = append(active, i)
		}
	}
	return active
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
	if !ok || !member.Recoverable(parent.MinBond) || amount > parent.MaxBid || amount > member.BidBalanceGwei {
		return errors.New("bid outside parent budget")
	}
	return nil
}

func (next *BidState) writeBalances(index uint64, member Member) error {
	if err := storeItem(&next.Tree, SequencerBondNamespace, index, &member.Bond); err != nil {
		return err
	}
	return putValue(&next.Tree, CustodyNamespace, nil, &next.Custody)
}

func (parent BidState) ApplyDiscipline(index, amount, now uint64, kind protocol.CommitResult) (BidState, error) {
	if err := parent.ValidateBid(index, amount); err != nil {
		return BidState{}, err
	}
	next := parent.beginHeight()
	m := next.Members[index]
	custody := &next.Custody
	if amount > custody.BidBalanceGwei || amount > math.MaxUint64-custody.PendingPenaltyGwei {
		return BidState{}, errors.New("invalid penalty bid balance")
	}
	custody.BidBalanceGwei -= amount
	m.BidBalanceGwei -= amount
	custody.PendingPenaltyGwei += amount
	switch kind {
	case protocol.NoReveal:
		if now > math.MaxUint64-parent.JailSeconds {
			return BidState{}, errors.New("jail deadline overflow")
		}
		if parent.JailSeconds > 0 {
			m.JailUntil = now + parent.JailSeconds
		}
	case protocol.InvalidPayload:
		if parent.SlashBPS > basisPoints {
			return BidState{}, errors.New("invalid slash rate")
		}
		high, low := bits.Mul64(m.ActiveGwei, parent.SlashBPS)
		slash, remainder := bits.Div64(high, low, basisPoints)
		if remainder != 0 {
			slash++
		}
		if slash > custody.BondGwei || slash > math.MaxUint64-custody.PendingPenaltyGwei {
			return BidState{}, errors.New("invalid penalty bond balance")
		}
		m.ActiveGwei -= slash
		custody.BondGwei -= slash
		custody.PendingPenaltyGwei += slash
		m.SlashRestricted = true
	default:
		return BidState{}, errors.New("invalid discipline outcome")
	}
	next.Members[index] = m
	if err := next.writeBalances(index, m); err != nil {
		return BidState{}, err
	}
	err := storeItem(&next.Tree, DisciplineNamespace, index, &m.Discipline)
	return next, err
}

func (s *BidState) RestoreCommitments() error {
	if err := s.Execution.Validate(s.Execution.TargetGasLimit); err != nil {
		return err
	}
	if !ValidAuction(s.MinBond, s.MaxBid, s.SlashBPS, s.MaxBondGwei, s.MaxBondBoostBPS) || s.JailSeconds > MaxDurationSeconds || s.Delay > MaxDurationSeconds {
		return errors.New("invalid native parameters")
	}
	if err := s.validateRegistered(); err != nil {
		return err
	}
	for i, m := range s.Members {
		if !s.HasMemberIndex(i) || m.Owner == (Address{}) || m.Beneficiary == (Address{}) || m.Exited != m.settled() || m.Exiting == s.IsRegistered(i) {
			return errors.New("inconsistent member")
		}
		if err := s.putMember(i, m); err != nil {
			return err
		}
	}
	if err := putValue(&s.Tree, CustodyNamespace, nil, &s.Custody); err != nil {
		return err
	}
	if err := s.commitConfig(); err != nil {
		return err
	}
	return s.CommitLedger()
}

// Eligible requires a complete authenticated registration before an empty
// result can authorize production. Missing members cannot stand for exclusions.
func (s *BidState) Eligible(openTime uint64) ([]uint64, error) {
	if err := s.Tree.Err(); err != nil {
		return nil, err
	}
	if err := s.validateRegistered(); err != nil {
		return nil, err
	}
	return s.ActiveSequencerIndices(openTime), nil
}
