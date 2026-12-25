package bridge

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type MessageStatus uint8

const (
	StatusNone MessageStatus = iota
	StatusSucceeded
	StatusCancelledByRecipient
	StatusCancelledByRetirement
	StatusDisabled
)

type MessageResult struct {
	Code   MessageStatus
	Cutoff uint64
}

func (s MessageStatus) IsTerminal() bool { return s == StatusSucceeded || s.IsCancelled() }
func (s MessageStatus) IsCancelled() bool {
	return s == StatusCancelledByRecipient || s == StatusCancelledByRetirement
}

func DecodeResult(word *big.Int) (MessageResult, error) {
	if word == nil || word.Sign() < 0 || word.BitLen() > 72 {
		return MessageResult{}, errors.New("invalid result extent")
	}
	r := MessageResult{MessageStatus(word.Uint64() & 255), new(big.Int).Rsh(word, 8).Uint64()}
	if r.Code > StatusDisabled || (r.Cutoff != 0) != (r.Code == StatusCancelledByRetirement) {
		return MessageResult{}, errors.New("invalid result word")
	}
	return r, nil
}
func DecodeMessageStatus(word *big.Int) (MessageStatus, error) {
	r, err := DecodeResult(word)
	return r.Code, err
}

type DebitStatus uint8

const (
	DebitNone DebitStatus = iota
	DebitRecorded
	DebitRefunded
)

var ExecutedEvent = crypto.Keccak256Hash([]byte("MessageExecuted(bytes32)"))
var CancelledEvent = crypto.Keccak256Hash([]byte("AssetCancelled(bytes32,uint8,uint64)"))

func DecodeOutcome(topic common.Hash, data []byte) (MessageResult, error) {
	if topic == ExecutedEvent && len(data) == 0 {
		return MessageResult{Code: StatusSucceeded}, nil
	}
	if topic != CancelledEvent {
		return MessageResult{}, errors.New("invalid execution log")
	}
	v, err := unpack(abi.Arguments{kindArg, nonceArg}, data)
	if err != nil {
		return MessageResult{}, err
	}
	result := MessageResult{MessageStatus(v[0].(uint8)), v[1].(uint64)}
	if !result.Code.IsCancelled() || result.Code == StatusCancelledByRecipient && result.Cutoff != 0 || result.Code == StatusCancelledByRetirement && result.Cutoff == 0 {
		return MessageResult{}, errors.New("invalid cancellation outcome")
	}
	return result, nil
}
