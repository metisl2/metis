package bridge

import (
	"bytes"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// RefundEntitlement is emitted on the destination when delivery fails permanently.
type RefundEntitlement struct {
	SourceDomain, MessageID, AssetId            common.Hash
	MappingVersion                              uint32
	Amount                                      *big.Int
	RefundRecipient                             common.Address
	SourceAssetCommitment, RetirementBoundaryID common.Hash
}

type EntitlementProof struct{ Terminal, Entitlement [][]byte }

var refundMethod = abi.NewMethod("refund", "refund", abi.Function, "nonpayable", false, false, abi.Arguments{
	rawBytes, {Type: abiType("tuple", field("sourceDomain", "bytes32"), field("messageID", "bytes32"), field("assetId", "bytes32"), field("mappingVersion", "uint32"), field("amount", "uint256"), field("refundRecipient", "address"), field("sourceAssetCommitment", "bytes32"), field("retirementBoundaryID", "bytes32"))},
	{Type: abiType("uint64")}, word, {Type: abiType("bytes[]")},
	{Type: abiType("tuple", field("terminal", "bytes[]"), field("entitlement", "bytes[]"))},
}, nil)

// DecodeRefund binds the canonical asset envelope and direction to the
// entitlement event. The paying Dispatcher verifies the historical proof.
func DecodeRefund(direction uint8, id common.Hash, envelope, event []byte) (RefundEntitlement, error) {
	if direction != EthereumToMetis && direction != MetisToEthereum {
		return RefundEntitlement{}, errors.New("invalid refund direction")
	}
	args := refundMethod.Inputs[1:2]
	values, err := args.Unpack(event)
	if err != nil {
		return RefundEntitlement{}, err
	}
	r := *abi.ConvertType(values[0], new(RefundEntitlement)).(*RefundEntitlement)
	raw, err := args.Pack(r)
	if err != nil || !bytes.Equal(raw, event) || r.MessageID != id {
		return RefundEntitlement{}, errors.New("invalid refund entitlement")
	}
	e, err := decodeDomainEnvelope(r.SourceDomain, envelope)
	if err != nil {
		return RefundEntitlement{}, err
	}
	asset, ids, err := e.openAsset(direction, envelope, e.SourceFee.ServiceGasUnits)
	if err != nil {
		return RefundEntitlement{}, err
	}
	if ids.MessageID != id || r.AssetId != asset.AssetId || r.MappingVersion != asset.MappingVersion || r.Amount.Cmp(asset.Amount) != 0 || r.RefundRecipient != asset.RefundRecipient {
		return RefundEntitlement{}, errors.New("refund entitlement differs from source asset transfer")
	}
	return r, nil
}

// Commitment matches the destination's refundCommitment over the static tuple.
func (r RefundEntitlement) Commitment() (common.Hash, error) {
	raw, err := refundMethod.Inputs[1:2].Pack(r)
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_REFUND_ENTITLEMENT_V1")), raw), nil
}

// Slots returns the destination outcome and entitlement storage keys, in order.
func (r RefundEntitlement) Slots() [2]common.Hash {
	return [2]common.Hash{
		MessageStatusSlot(r.MessageID),
		crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_REFUND_ENTITLEMENT_SLOT_V1")), r.MessageID[:]),
	}
}

func (r RefundEntitlement) EthereumCalldata(envelope []byte, height uint64, accepted common.Hash, account [][]byte, proof EntitlementProof) ([]byte, error) {
	body, err := refundMethod.Inputs.Pack(envelope, r, height, accepted, account, proof)
	if err != nil {
		return nil, err
	}
	return append(refundMethod.ID, body...), nil
}

// RefundCandidate is a receipt hint. Recheck the entitlement at an approved block.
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
}

func (candidate RefundCandidate) Decode(dispatcher common.Address, direction uint8, id common.Hash) (RefundEntitlement, error) {
	if candidate.Dispatcher != dispatcher || candidate.MessageID != id {
		return RefundEntitlement{}, errors.New("refund candidate differs from requested message or dispatcher")
	}
	return DecodeRefund(direction, id, candidate.Envelope, candidate.EventData)
}
