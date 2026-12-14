package execution

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/protocol"
	native "github.com/metisl2/metis/state"
)

// InstalledRequest joins the Hub or CL record with its same-root Escrow entries.
// Only a queued item carries the complete original Hub preimage.
type InstalledRequest struct {
	Queued  *protocol.HubRequest
	Record  native.RequestRecord
	Deposit *DepositRecord
	Fee     *KeyRevealFeeRecord
}

// OpenRequestQueue verifies the installed release before interpreting packed
// slots. A CL-only height inherits the last executed release.
func OpenRequestQueue(db *state.StateDB, frozen NormalContext, height, consumed uint64) (uint64, error) {
	stage := db.GetState(frozen.Hub, hubReleaseSlot)
	if err := db.Error(); err != nil {
		return 0, err
	}
	release := stage[31]
	if stage != (common.Hash{31: release}) || release > FinalHubRelease || db.GetState(frozen.Hub, hubLayoutSlot) != HubLayoutAt(release) ||
		db.GetCodeHash(frozen.Hub) != frozen.Forks.Releases[release].Hash || db.GetCodeHash(frozen.Escrow) != frozen.EscrowCodeHash {
		return 0, &MissingHistory{Kind: "Hub or Escrow layout", Unit: "H", Height: height}
	}
	exported, allocated, err := ReadHubCursors(db, frozen.Hub)
	if err != nil {
		return 0, err
	}
	if exported != consumed {
		return 0, errors.New("inconsistent Hub export and native consumption")
	}
	return allocated, nil
}

// ReadInstalledRequest is called for a sequence in [1,allocated].
func ReadInstalledRequest(db *state.StateDB, frozen NormalContext, s *native.BidState, height, sequence uint64) (*InstalledRequest, error) {
	const hubInstanceSlot = 2
	instance := db.GetState(frozen.Hub, common.Hash{31: hubInstanceSlot})
	if err := db.Error(); err != nil {
		return nil, err
	}
	var result InstalledRequest
	if sequence > s.ConsumedSequence {
		r, err := ReadQueuedRequest(db, frozen.Hub, sequence, frozen.Forks.Heights[FinalHubRelease-1])
		if err != nil {
			return nil, err
		}
		if r.Instance != instance || r.EnqueuedHeight == 0 || r.EnqueuedHeight > height {
			return nil, errors.New("queued request domain or height mismatch")
		}
		result.Queued = &r
		result.Record = native.RequestRecord{Sequence: sequence, ID: r.ID(frozen.Hub), Kind: r.Kind, Entity: r.Entity, Amount: r.GweiAmount, Applicant: native.Address(r.Applicant), Recipient: native.Address(r.Recipient)}
	} else {
		record, ok := s.Request(sequence)
		if err := s.Tree.Err(); err != nil {
			return nil, err
		}
		if !ok || record.Sequence != sequence || !protocol.ValidRequestKind(record.Kind) {
			return nil, errors.New("missing or invalid consumed request")
		}
		// Genesis-imported principal records carry their own authenticated IDs.
		migrated := record.Kind == protocol.WithdrawPrincipal && record.AcceptedHeight == 0 && (record.Status == native.Reserved || record.Status == native.Paid)
		if !migrated && record.ID != (protocol.HubRequest{Sequence: sequence, Instance: instance}).ID(frozen.Hub) {
			return nil, errors.New("consumed request ID differs from Hub sequence")
		}
		result.Record = record
	}
	r := result.Record
	switch r.Kind {
	case protocol.TopUp, protocol.TopUpBid, protocol.CreateSequencer, protocol.FundRewards:
		held, err := ReadDeposit(db, frozen.Escrow, sequence)
		if err != nil {
			return nil, err
		}
		if held.Payer != common.Address(r.Applicant) || held.Refund != common.Address(r.Recipient) || held.AmountGwei != r.Amount || held.AmountGwei == 0 || held.Payer == (common.Address{}) {
			return nil, errors.New("deposit terms differ from Hub request")
		}
		if !result.matchesDeposit(held) {
			return nil, errors.New("deposit status differs from Hub request")
		}
		result.Deposit = &held
	}
	if (protocol.HubRequest{Kind: r.Kind}).KeyRequest() {
		fee, err := result.checkedFee(db, frozen.Escrow)
		if err != nil {
			return nil, err
		}
		result.Fee = fee
	}
	return &result, nil
}

func (item InstalledRequest) checkedFee(db *state.StateDB, escrow common.Address) (*KeyRevealFeeRecord, error) {
	r := item.Record
	fee, err := ReadKeyRevealFee(db, escrow, r.Sequence)
	if err != nil {
		return nil, err
	}
	if fee.Payer != common.Address(r.Applicant) || fee.Refund == (common.Address{}) || r.Kind == protocol.CreateSequencer && fee.Refund != common.Address(r.Recipient) {
		return nil, errors.New("key fee terms differ from Hub request")
	}
	if !item.matchesFee(fee) {
		return nil, errors.New("key fee status differs from Hub request")
	}
	return &fee, nil
}

func (item InstalledRequest) matchesDeposit(held DepositRecord) bool {
	r := item.Record
	switch r.Kind {
	case protocol.TopUp, protocol.TopUpBid:
		return held.Payer == held.Refund && (item.Queued != nil && held.Status == DepositMemberPending ||
			r.Status == native.Accepted && held.Status == DepositAccepted || r.Status == native.Rejected && held.Status == DepositRefunded)
	case protocol.CreateSequencer:
		return held.Refund != (common.Address{}) && ((item.Queued != nil || r.Status == native.PendingKey) && held.Status == DepositPending ||
			r.Status == native.Accepted && held.Status == DepositAccepted ||
			(r.Status == native.Rejected || r.Status == native.Expired) && (held.Status == DepositRefundable || held.Status == DepositRefunded))
	case protocol.FundRewards:
		return held.Payer == protocol.TreasuryAddress() && r.Entity == 0 && held.Refund == (common.Address{}) &&
			(item.Queued != nil && held.Status == DepositPending || r.Status == native.Accepted && held.Status == DepositAccepted)
	}
	return false
}

func (item InstalledRequest) matchesFee(fee KeyRevealFeeRecord) bool {
	r := item.Record
	valid := false
	switch {
	case item.Queued != nil:
		valid = fee.Status == KeyRevealFeePendingAdmission
	case r.Status == native.PendingKey:
		valid = fee.Status == KeyRevealFeePendingReveal
	case r.PendingSinceH > 0 && (r.Status == native.Accepted || r.Status == native.Rejected):
		valid = fee.Status == KeyRevealFeeSettled
	default:
		valid = fee.Status == KeyRevealFeeRefundable || fee.Status == KeyRevealFeeRefunded
	}
	hasRefund := fee.Status == KeyRevealFeeRefundable || fee.Status == KeyRevealFeeRefunded
	if hasRefund {
		return valid && fee.RefundableWei.Eq(&fee.TipWei)
	}
	return valid && fee.RefundableWei.IsZero()
}

// AuditHub checks the complete installed snapshot. Normal execution only opens
// the affected queue entries and identities.
func AuditHub(db *state.StateDB, frozen NormalContext, s *native.BidState, height uint64) error {
	allocated, err := OpenRequestQueue(db, frozen, height, s.ConsumedSequence)
	if err != nil {
		return err
	}
	pending := make(map[uint64]uint64)
	liability := new(big.Int)
	for i := range allocated {
		seq := i + 1
		item, err := ReadInstalledRequest(db, frozen, s, height, seq)
		if err != nil {
			return fmt.Errorf("installed Hub request %d: %w", seq, err)
		}
		if r := item.Queued; r != nil {
			switch r.Kind {
			case protocol.TopUp, protocol.TopUpBid, protocol.WithdrawPrincipal, protocol.WithdrawBidBalance, protocol.Exit, protocol.SetSequencerKey, protocol.ConfigurePayout, protocol.NominateOwner, protocol.AcceptOwner:
				if r.Entity > s.LastSequencerIndex || pending[r.Entity] != 0 {
					return errors.New("duplicate or unknown queued member")
				}
				pending[r.Entity] = seq
			}
		}
		if d := item.Deposit; d != nil && (d.Status == DepositPending || d.Status == DepositMemberPending || d.Status == DepositRefundable) {
			liability.Add(liability, new(big.Int).Mul(new(big.Int).SetUint64(d.AmountGwei), big.NewInt(params.GWei)))
		}
		if fee := item.Fee; fee != nil && (fee.Status == KeyRevealFeePendingAdmission || fee.Status == KeyRevealFeePendingReveal || fee.Status == KeyRevealFeeRefundable) {
			liability.Add(liability, fee.TipWei.ToBig())
		}
	}
	if err := auditAdmissionSlots(db, frozen.Hub, s, pending); err != nil {
		return err
	}
	stored, err := ReadEscrowLiability(db, frozen.Escrow)
	if err != nil {
		return err
	}
	if stored.ToBig().Cmp(liability) != 0 || db.GetBalance(frozen.Escrow).Lt(stored) {
		return errors.New("inconsistent Escrow liabilities")
	}
	return db.Error()
}

func auditAdmissionSlots(db *state.StateDB, hub common.Address, s *native.BidState, pending map[uint64]uint64) error {
	for i := uint64(0); ; i++ {
		member, ok, err := s.MemberAt(i)
		if err != nil {
			return err
		}
		actual, last, err := ReadHubIdentity(db, hub, i)
		if err != nil {
			return err
		}
		if !ok || actual != member.HubIdentity(i) {
			return fmt.Errorf("inconsistent Hub identity for member %d", i)
		}
		if last <= s.ConsumedSequence {
			last = 0
		}
		// A request may have entered the tail before the final payment
		// deleted the member's admission identity.
		if !member.Exited && last != pending[i] {
			return fmt.Errorf("inconsistent Hub request slot for member %d", i)
		}
		if i == s.LastSequencerIndex {
			return nil
		}
	}
}
