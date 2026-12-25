package bridge

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
)

type Message struct {
	Envelope
	SourceNonce                uint64
	SourceDomain, ID, OutboxID common.Hash
	GenericTarget              common.Address
	Asset                      AssetTransfer
}

// DecodeMessage opens a canonical generic call or asset transfer and its leaf.
func DecodeMessage(domain SourceDomain, nonce uint64, raw []byte) (Message, common.Hash, error) {
	e, c, err := DecodeAppended(domain, nonce, raw)
	if err != nil {
		return Message{}, common.Hash{}, fmt.Errorf("invalid execution envelope: %w", err)
	}
	source, _ := domain.Hash()
	msg := Message{Envelope: e, SourceNonce: nonce, SourceDomain: source, ID: c.MessageID, OutboxID: domain.OutboxInstanceId}
	if e.MessageType == AssetTransferKind {
		msg.Asset, err = e.Asset()
	} else {
		var g GenericCall
		g, err = e.Generic()
		msg.GenericTarget = g.Target
	}
	return msg, c.Leaf, err
}
