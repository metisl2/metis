package execution

import (
	"encoding/binary"
	"errors"
	"fmt"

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

const KeyRevealDAGas = 2176

const (
	KeyRevealFeeMissing uint8 = iota
	KeyRevealFeePending
	KeyRevealFeeSettled
	KeyRevealFeeRefundable
	KeyRevealFeeRefunded
)

var (
	KeyRevealDAFeeSlot          = common.Hash{31: 1}
	keyRevealRecordsSlot        = common.Hash{31: 2}
	setKeyRevealFeeSelector     = abimethod.Selector("setKeyRevealDAFee(uint256)")
	resolveKeyRevealFeeSelector = abimethod.Selector("resolveKeyRevealFee(uint64,uint8)")
)

// KeyRevealFee calculates the fixed Profile charge at the frozen DA gas price.
func KeyRevealFee(price *uint256.Int) (uint256.Int, error) {
	var wei uint256.Int
	if _, overflow := wei.MulOverflow(price, uint256.NewInt(KeyRevealDAGas)); overflow {
		return uint256.Int{}, errors.New("key reveal DA fee overflow")
	}
	return wei, nil
}

func (c *Candidate) syncKeyRevealFee(evm *vm.EVM, frozen NormalContext) error {
	db, rules := c.State, evm.GetRules()
	db.SetTxContext(common.Hash{}, 0, 0)
	db.Prepare(rules, params.SystemAddress, c.Header.Coinbase, &frozen.Escrow, nil, nil)
	if db.GetCodeHash(frozen.Escrow) != frozen.EscrowCodeHash {
		return errors.New("unapproved deposit escrow runtime")
	}
	fee, err := KeyRevealFee(frozen.Price)
	if err != nil {
		return err
	}
	encoded := fee.Bytes32()
	current := db.GetState(frozen.Escrow, KeyRevealDAFeeSlot)
	c.Accesses.Merge(db.Finalise(rules))
	if current == encoded {
		return db.Error()
	}
	out, _, err := c.systemCall(evm, frozen.Escrow, append(setKeyRevealFeeSelector[:], encoded[:]...), 0)
	if err != nil {
		return fmt.Errorf("sync key reveal DA fee: %w", err)
	}
	if len(out) != 0 {
		return errors.New("unexpected key reveal fee setter output")
	}
	return db.Error()
}

func (c *Candidate) resolveKeyRevealFee(evm *vm.EVM, frozen NormalContext, resolution native.KeyRevealFeeResolution, post uint32, call systemCaller) error {
	var data [4 + 2*32]byte
	copy(data[:4], resolveKeyRevealFeeSelector[:])
	binary.BigEndian.PutUint64(data[28:36], resolution.Sequence)
	data[67] = byte(resolution.Action)
	out, _, err := call(evm, frozen.Escrow, data[:], post)
	if err != nil {
		return err
	}
	if len(out) != 64 {
		return errors.New("invalid key reveal fee resolution output")
	}
	if resolution.Action == native.KeyRevealFeeRefund {
		return nil
	}
	daFee := new(uint256.Int).SetBytes(out[:32])
	tip := new(uint256.Int).SetBytes(out[32:])
	gross, overflow := new(uint256.Int).AddOverflow(daFee, tip)
	db, rules := c.State, evm.GetRules()
	db.SetTxContext(common.Hash{}, 0, post)
	db.Prepare(rules, params.SystemAddress, c.Header.Coinbase, &frozen.Escrow, nil, nil)
	escrow := db.GetBalance(frozen.Escrow)
	if overflow || escrow.Lt(gross) {
		return errors.New("insufficient key reveal escrow backing")
	}
	balances := map[common.Address]*uint256.Int{frozen.Escrow: new(uint256.Int).Sub(escrow, gross)}
	for _, credit := range [...]struct {
		address common.Address
		amount  *uint256.Int
	}{{frozen.DAVault, daFee}, {c.Header.Coinbase, tip}} {
		if credit.amount.IsZero() {
			continue
		}
		balance := balances[credit.address]
		if balance == nil {
			balance = new(uint256.Int).Set(db.GetBalance(credit.address))
			balances[credit.address] = balance
		}
		if _, overflow = balance.AddOverflow(balance, credit.amount); overflow {
			return errors.New("key reveal fee recipient balance overflow")
		}
	}
	if err := db.Error(); err != nil {
		return err
	}
	// Write in protocol order and only once per address, including when a
	// recipient also holds the escrow or both credits have the same recipient.
	for _, address := range [...]common.Address{frozen.Escrow, frozen.DAVault, c.Header.Coinbase} {
		if balance, ok := balances[address]; ok {
			delete(balances, address)
			if !db.GetBalance(address).Eq(balance) {
				db.SetBalance(address, balance, tracing.BalanceChangeTransfer)
			}
		}
	}
	c.Accesses.Merge(db.Finalise(rules))
	return nil
}

type KeyRevealFeeRecord struct {
	Payer, Refund    common.Address
	DAFeeWei, TipWei uint256.Int
	Status           uint8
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
		DAFeeWei: *new(uint256.Int).SetBytes(words[2][:]), TipWei: *new(uint256.Int).SetBytes(words[3][:]),
		Status: words[4][31],
	}, db.Error()
}
