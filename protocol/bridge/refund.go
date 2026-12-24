package bridge

import (
	"errors"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

type StateOpening struct{ Account, Value [][]byte }

// RefundCalldata binds the original sender, position and principal. The source Outbox
// verifies the destination result and consumes the debit in the same transaction.
func RefundCalldata(direction uint8, nonce uint64, e Envelope, height uint64, anchor common.Hash, p StateOpening) ([]byte, error) {
	a, err := e.Asset()
	if err != nil {
		return nil, err
	}
	if direction > MetisToEthereum || e.SourceSender == (common.Address{}) || anchor == (common.Hash{}) || len(p.Account) == 0 || len(p.Value) == 0 || (direction == EthereumToMetis) != (height != 0) {
		return nil, errors.New("invalid refund proof or anchor")
	}
	args := abi.Arguments{nonceArg, addr, assetArgs[0]}
	values := []any{nonce, e.SourceSender, a}
	if direction == EthereumToMetis {
		args = append(args, nonceArg)
		values = append(values, height)
	}
	args = append(args, word, abi.Argument{Type: abiType("tuple", field("account", "bytes[]"), field("value", "bytes[]"))})
	return encodeDelivery("refundAsset", args, append(values, anchor, p)...)
}

// RefundCandidate is an untrusted pointer to an AssetCancelled log.
type RefundCandidate struct {
	MessageID        common.Hash    `json:"messageID"`
	Dispatcher       common.Address `json:"dispatcher"`
	TargetNumber     uint64         `json:"targetNumber"`
	TargetBlockHash  common.Hash    `json:"targetBlockHash"`
	TransactionHash  common.Hash    `json:"transactionHash"`
	TransactionIndex uint64         `json:"transactionIndex"`
	LogIndex         uint64         `json:"logIndex"`
	EventData        hexutil.Bytes  `json:"eventData"`
	Envelope         hexutil.Bytes  `json:"envelope,omitempty"`
	SourceNonce      uint64         `json:"sourceNonce"`
}

func (c RefundCandidate) Decode(dispatcher common.Address, source SourceDomain, id common.Hash) (MessageResult, error) {
	if c.Dispatcher != dispatcher || c.MessageID != id {
		return MessageResult{}, errors.New("unexpected cancellation")
	}
	_, _, ids, err := DecodeAsset(source, c.SourceNonce, c.Envelope)
	if err != nil || ids.MessageID != id {
		return MessageResult{}, errors.New("wrong asset preimage")
	}
	r, err := DecodeOutcome(CancelledEvent, c.EventData)
	if err != nil || r.Code == StatusCancelledByRetirement && c.SourceNonce >= r.Cutoff {
		return MessageResult{}, errors.New("invalid cancellation")
	}

	return r, nil
}
