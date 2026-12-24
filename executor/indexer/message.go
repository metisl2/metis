package indexer

import (
	"encoding/binary"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/protocol/bridge"
)

// AppendReceipt records the service charge at the exact source log position.
// Neither the charge nor the containing transaction changes the message ID.
type AppendReceipt struct {
	BlockHash, TransactionHash common.Hash
	TransactionIndex, LogIndex uint64
	FeeVersion                 uint64
	FeeAmount                  *big.Int
}

type IndexedMessage struct {
	MessageID, SourceDomain common.Hash
	SourceNonce             uint64
	Envelope                hexutil.Bytes
	Receipt                 AppendReceipt
}

func (x *Index) sourceMessage(id common.Hash) (IndexedMessage, error) {
	var message IndexedMessage
	loc, err := x.get(append([]byte("tree/message-id/"), id[:]...))
	if err != nil {
		return message, err
	}
	if len(loc) != common.HashLength+8 {
		return message, errors.New("invalid indexed message position")
	}
	message.MessageID = id
	message.SourceDomain = common.Hash(loc[:common.HashLength])
	message.SourceNonce = binary.BigEndian.Uint64(loc[common.HashLength:])
	message.Envelope, err = x.Envelope(message.SourceDomain, message.SourceNonce)
	if err == nil {
		_, err = bridge.DecodeRecordedDelivery(message.SourceDomain, message.SourceNonce, id, message.Envelope)
	}
	return message, err
}

// Message reads the canonical source bytes and their separate receipt record.
func (x *Index) Message(id common.Hash) (IndexedMessage, error) {
	message, err := x.sourceMessage(id)
	if err != nil {
		return IndexedMessage{}, err
	}
	raw, err := x.get(append([]byte("tree/receipt/"), id[:]...))
	if err != nil {
		return IndexedMessage{}, err
	}
	r := &message.Receipt
	if err = rlp.DecodeBytes(raw, r); err != nil {
		return IndexedMessage{}, err
	}
	if r.FeeVersion == 0 || r.FeeAmount == nil || r.FeeAmount.BitLen() > 256 || r.BlockHash == (common.Hash{}) || r.TransactionHash == (common.Hash{}) {
		return IndexedMessage{}, errors.New("invalid indexed append receipt")
	}
	return message, nil
}
