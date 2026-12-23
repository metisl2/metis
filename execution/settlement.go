package execution

import (
	"encoding/binary"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/protocol"
	native "github.com/metisl2/metis/state"
)

var syncSequencersSelector = abimethod.Selector("syncSequencers((uint64,address,bool,address,uint64)[])")

// credit verifies the immediate balance change independently of the block's
// net BAL delta. No EVM message is dispatched to the recipient.
func (c *Candidate) credit(to common.Address, wei *uint256.Int) error {
	if to == (common.Address{}) {
		return errors.New("zero settlement recipient")
	}
	want, overflow := new(uint256.Int).AddOverflow(c.postState.GetBalance(to), wei)
	if overflow {
		return errors.New("settlement balance overflow")
	}
	c.postState.AddBalance(to, wei, tracing.BalanceChangeTransfer)
	if !c.postState.GetBalance(to).Eq(want) {
		return errors.New("settlement credit mismatch")
	}
	return c.postState.Error()
}

func (c *Candidate) payRewards(evm *vm.EVM, rewards native.Rewards, post uint32, delta *big.Int) error {
	if rewards.Coinbase != c.Header.Coinbase {
		return errors.New("reward recipient differs from Coinbase")
	}
	c.Rewards = rewards
	if rewards.PaidFixedRewardGwei == 0 && rewards.BidGwei == 0 {
		return nil
	}
	rules := evm.GetRules()
	c.postState.SetTxContext(common.Hash{}, 0, post)
	c.postState.Prepare(rules, params.SystemAddress, c.Header.Coinbase, nil, nil, nil)
	for _, payment := range [...]struct {
		to   common.Address
		gwei uint64
	}{
		{rewards.Coinbase, rewards.PaidFixedRewardGwei},
		{rewards.ValidatorBeneficiary, rewards.BidGwei},
	} {
		if payment.gwei == 0 {
			continue
		}
		wei := new(uint256.Int).Mul(uint256.NewInt(payment.gwei), uint256.NewInt(params.GWei))
		if err := c.credit(payment.to, wei); err != nil {
			return err
		}
		delta.Add(delta, wei.ToBig())
	}
	c.Accesses.Merge(c.postState.Finalise(rules))
	return c.postState.Error()
}

func (c *Candidate) resolveDeposit(evm *vm.EVM, escrow common.Address, r protocol.HubRequest, accepted bool, post uint32, delta *big.Int, call systemCaller) error {
	before, after, err := depositTransition(r, accepted)
	if err != nil {
		return err
	}
	want := DepositRecord{Payer: r.Applicant, Refund: r.Recipient, AmountGwei: r.GweiAmount, Status: before}
	held, err := ReadDeposit(c.postState, escrow, r.Sequence)
	if err != nil {
		return err
	}
	if held != want {
		return errors.New("escrow differs from pending deposit")
	}
	liability, err := ReadEscrowLiability(c.postState, escrow)
	if err != nil {
		return err
	}
	wei := new(uint256.Int).Mul(uint256.NewInt(r.GweiAmount), uint256.NewInt(params.GWei))
	balance := new(uint256.Int).Set(c.postState.GetBalance(escrow))
	if balance.Lt(liability) || liability.Lt(wei) {
		return errors.New("insufficient escrow backing")
	}
	if after != DepositRefundable {
		liability.Sub(liability, wei)
	}

	var data [4 + 5*32]byte
	copy(data[:4], resolveDepositSelector[:])
	binary.BigEndian.PutUint64(data[28:36], r.Sequence)
	copy(data[48:68], r.Applicant[:])
	copy(data[80:100], r.Recipient[:])
	binary.BigEndian.PutUint64(data[124:132], r.GweiAmount)
	if accepted {
		data[163] = 1
	}
	out, _, err := call(evm, escrow, data[:], post)
	if err != nil {
		return err
	}
	want.Status = after
	held, err = ReadDeposit(c.postState, escrow, r.Sequence)
	if err != nil {
		return err
	}
	remaining, err := ReadEscrowLiability(c.postState, escrow)
	if err != nil {
		return err
	}
	if len(out) != 0 || held != want || !remaining.Eq(liability) || !balance.Eq(c.postState.GetBalance(escrow)) {
		return errors.New("unexpected deposit settlement")
	}
	if after == DepositRefundable || after == DepositRefunded && r.Applicant == escrow {
		return c.postState.Error()
	}
	rules := evm.GetRules()
	c.postState.SetTxContext(common.Hash{}, 0, post)
	c.postState.Prepare(rules, params.SystemAddress, c.Header.Coinbase, &escrow, nil, nil)
	c.postState.SubBalance(escrow, wei, tracing.BalanceChangeTransfer)
	if !c.postState.GetBalance(escrow).Eq(balance.Sub(balance, wei)) {
		return errors.New("escrow debit mismatch")
	}
	if accepted {
		delta.Sub(delta, wei.ToBig())
	} else if err := c.credit(r.Applicant, wei); err != nil {
		return err
	}
	c.Accesses.Merge(c.postState.Finalise(rules))
	return c.postState.Error()
}

// Encode the ABI array of five-word static tuples. The queue cursor remains
// private to the Hub, even when a newer request is still waiting for export.
func (c *Candidate) syncSequencers(evm *vm.EVM, hub common.Address, updates []native.IdentityUpdate, post uint32, call systemCaller) error {
	if len(updates) == 0 {
		return nil
	}
	if len(updates) > native.MaxIdentityUpdates {
		return errors.New("too many Hub identity updates")
	}
	const tupleBytes = 5 * common.HashLength
	data := make([]byte, 68+tupleBytes*len(updates))
	copy(data, syncSequencersSelector[:])
	data[35] = 32
	data[67] = byte(len(updates)) // #nosec G115 -- at most 48 updates.
	var last [native.MaxIdentityUpdates]uint64
	for i, u := range updates {
		_, prior, err := ReadHubIdentity(c.postState, hub, u.Index)
		if err != nil {
			return err
		}
		if u.Owner != (common.Address{}) {
			last[i] = prior
		}
		item := data[68+i*tupleBytes:]
		binary.BigEndian.PutUint64(item[24:32], u.Index)
		copy(item[44:64], u.Owner[:])
		if u.Exiting {
			item[95] = 1
		}
		copy(item[108:128], u.Nominee[:])
		binary.BigEndian.PutUint64(item[152:160], u.Nomination)
	}
	out, _, err := call(evm, hub, data, post)
	if err != nil {
		return err
	}
	if len(out) != 0 {
		return errors.New("unexpected identity synchronization output")
	}
	for i, u := range updates {
		got, seq, err := ReadHubIdentity(c.postState, hub, u.Index)
		if err != nil {
			return err
		}
		if got != u || seq != last[i] {
			return errors.New("inconsistent Hub identity synchronization")
		}
	}
	return nil
}

func depositTransition(r protocol.HubRequest, accepted bool) (uint8, uint8, error) {
	if r.Sequence == 0 || r.GweiAmount == 0 || r.Applicant == (common.Address{}) {
		return 0, 0, errors.New("invalid deposit terms")
	}
	before, after := DepositPending, DepositAccepted
	switch r.Kind {
	case protocol.TopUp, protocol.TopUpBid:
		if r.Applicant != r.Recipient {
			return 0, 0, errors.New("member deposit payer mismatch")
		}
		before = DepositMemberPending
		if !accepted {
			after = DepositRefunded
		}
	case protocol.FundRewards:
		if r.Entity != 0 || r.Applicant != protocol.TreasuryAddress() || r.Recipient != (common.Address{}) || !accepted {
			return 0, 0, errors.New("invalid Treasury funding resolution")
		}
	case protocol.CreateSequencer:
		if r.Recipient == (common.Address{}) {
			return 0, 0, errors.New("missing creation refund address")
		}
		if !accepted {
			after = DepositRefundable
		}
	default:
		return 0, 0, errors.New("nondeposit resolution")
	}
	return before, after, nil
}
