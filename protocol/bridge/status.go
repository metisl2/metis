package bridge

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// MessageStatus mirrors MessageState.Status on both destination Dispatchers.
type MessageStatus uint8

const (
	StatusNone MessageStatus = iota
	StatusSucceeded
	StatusFailed
	StatusDisabled
)

func (s MessageStatus) IsTerminal() bool { return s == StatusSucceeded || s == StatusFailed }

// DecodeMessageStatus validates the entire ABI or storage word before narrowing.
func DecodeMessageStatus(word *big.Int) (MessageStatus, error) {
	if word == nil || !word.IsUint64() {
		return StatusNone, errors.New("unsupported bridge message status")
	}
	value := word.Uint64()
	if value > uint64(StatusDisabled) {
		return StatusNone, errors.New("unsupported bridge message status")
	}
	return MessageStatus(value), nil
}

// MessageStatusSlot opens the first mapping in MessageState.
func MessageStatusSlot(id common.Hash) common.Hash {
	var base common.Hash
	return crypto.Keccak256Hash(id[:], base[:])
}
