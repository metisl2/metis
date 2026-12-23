package execution

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/internal/abimethod"
	native "github.com/metisl2/metis/state"
)

const (
	KeyRevealFeeMissing uint8 = iota
	KeyRevealFeePendingAdmission
	KeyRevealFeePendingReveal
	KeyRevealFeeSettled
	KeyRevealFeeRefundable
	KeyRevealFeeRefunded
)

var (
	keyRevealRecordsSlot        = common.Hash{31: 1}
	resolveKeyRevealFeeSelector = abimethod.Selector("resolveKeyRevealFee(uint64,uint8)")
)

func (c *Candidate) resolveKeyRevealFee(evm *vm.EVM, frozen NormalContext, resolution native.KeyRevealFeeResolution, post uint32, call systemCaller) error {
	var data [4 + 2*32]byte
	copy(data[:4], resolveKeyRevealFeeSelector[:])
	binary.BigEndian.PutUint64(data[28:36], resolution.Sequence)
	data[67] = byte(resolution.Action)
	out, _, err := call(evm, frozen.Escrow, data[:], post)
	if err != nil {
		return err
	}
	if len(out) != 32 {
		return errors.New("invalid key reveal fee resolution output")
	}
	tip := new(uint256.Int).SetBytes(out)
	if tip.IsZero() {
		return nil
	}
	if resolution.Action != native.KeyRevealFeeSettle {
		return errors.New("invalid key reveal fee payout for action")
	}
	db, rules := c.postState, evm.GetRules()
	db.SetTxContext(common.Hash{}, 0, post)
	db.Prepare(rules, params.SystemAddress, c.Header.Coinbase, &frozen.Escrow, nil, nil)
	escrow := db.GetBalance(frozen.Escrow)
	if escrow.Lt(tip) {
		return errors.New("insufficient key reveal escrow backing")
	}
	if c.Header.Coinbase != frozen.Escrow {
		balance, overflow := new(uint256.Int).AddOverflow(db.GetBalance(c.Header.Coinbase), tip)
		if overflow {
			return errors.New("key reveal fee recipient balance overflow")
		}
		if err := db.Error(); err != nil {
			return err
		}
		db.SetBalance(frozen.Escrow, new(uint256.Int).Sub(escrow, tip), tracing.BalanceChangeTransfer)
		db.SetBalance(c.Header.Coinbase, balance, tracing.BalanceChangeTransfer)
	} else if err := db.Error(); err != nil {
		return err
	}
	// Gross settled Tips include payouts that extinguish an Escrow liability in place.
	c.KeyRevealTipsWei.Add(&c.KeyRevealTipsWei, tip.ToBig())
	c.Accesses.Merge(db.Finalise(rules))
	return nil
}

type KeyRevealFeeRecord struct {
	Payer, Refund         common.Address
	TipWei, RefundableWei uint256.Int
	Status                uint8
}

// ReadKeyRevealFee opens the Escrow slots at the caller's pinned execution root.
func ReadKeyRevealFee(db *state.StateDB, escrow common.Address, sequence uint64) (KeyRevealFeeRecord, error) {
	var input [64]byte
	binary.BigEndian.PutUint64(input[24:32], sequence)
	copy(input[32:], keyRevealRecordsSlot[:])
	slot := new(uint256.Int).SetBytes(crypto.Keccak256(input[:]))
	var words [5]common.Hash
	for i := range words {
		words[i] = db.GetState(escrow, slot.Bytes32())
		slot.AddUint64(slot, 1)
	}
	return KeyRevealFeeRecord{
		Payer: common.BytesToAddress(words[0][:]), Refund: common.BytesToAddress(words[1][:]),
		TipWei:        *new(uint256.Int).SetBytes(words[2][:]),
		RefundableWei: *new(uint256.Int).SetBytes(words[3][:]), Status: words[4][31],
	}, db.Error()
}
