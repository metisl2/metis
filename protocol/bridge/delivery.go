package bridge

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
)

type Message struct {
	Envelope
	ID, OutboxID  common.Hash
	GenericTarget common.Address
	Asset         AssetTransfer
}

// DecodeMessage opens a canonical generic call or asset transfer and its leaf.
func DecodeMessage(domain SourceDomain, raw []byte) (Message, common.Hash, error) {
	e, err := decodeEnvelope(domain, raw)
	if err != nil {
		return Message{}, common.Hash{}, fmt.Errorf("invalid execution envelope: %w", err)
	}
	var ids Commitments
	msg := Message{Envelope: e, OutboxID: domain.OutboxInstanceId}
	if e.MessageType == AssetTransferKind {
		msg.Asset, ids, err = e.openAsset(domain.Direction, raw)
	} else {
		var call GenericCall
		call, ids, err = e.openGeneric(domain.Direction, raw)
		msg.GenericTarget = call.Target
	}
	if err != nil {
		return Message{}, common.Hash{}, fmt.Errorf("invalid execution envelope: %w", err)
	}
	msg.ID = ids.MessageID
	return msg, ids.Leaf, nil
}
