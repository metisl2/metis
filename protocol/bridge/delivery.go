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
func DecodeMessage(domain SourceDomain, raw []byte, assetServiceGas uint64) (Message, common.Hash, error) {
	envelope, generic, ids, err := DecodeGeneric(domain, raw)
	var target common.Address
	var asset AssetTransfer
	if err == nil {
		target = generic.Target
	} else {
		envelope, asset, ids, err = DecodeAsset(domain, raw, assetServiceGas)
		if err != nil {
			return Message{}, common.Hash{}, fmt.Errorf("invalid execution envelope: %w", err)
		}
	}
	return Message{Envelope: envelope, ID: ids.MessageID, OutboxID: domain.OutboxInstanceId, GenericTarget: target, Asset: asset}, ids.Leaf, nil
}
