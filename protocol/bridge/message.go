// Package bridge encodes the bridge message preimage used by both outboxes.
package bridge

import (
	"bytes"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/protocol"
)

const Version1 protocol.BridgeVersion = 1

const (
	EthereumToMetis uint8 = iota
	MetisToEthereum
)
const (
	AssetTransferKind = 1
	GenericCallKind   = 2
)

type SourceDomain struct {
	SourceChainId, TargetChainId                                       *big.Int
	SourceNetworkInstanceId, TargetNetworkInstanceId, OutboxInstanceId common.Hash
	BridgeVersion                                                      protocol.BridgeVersion
	Direction                                                          uint8
}
type Envelope struct {
	SourceSender common.Address
	MessageType  uint8
	Payload      []byte
}

// Appended carries authenticated log context separately from the archived envelope.
type Appended struct {
	Envelope
	SourceDomain            common.Hash
	SourceNonce, FeeVersion uint64
	FeeAmount               *big.Int
}
type GenericCall struct {
	Target    common.Address
	Data      []byte
	TargetGas uint64
}
type AssetTransfer struct {
	MappingCommitment          common.Hash
	Amount                     *big.Int
	Recipient, RefundRecipient common.Address
}

// All types below are compile-time protocol declarations.
func abiType(name string, components ...abi.ArgumentMarshaling) abi.Type {
	t, err := abi.NewType(name, "", components)
	if err != nil {
		panic(err)
	}
	return t
}
func field(name, typ string) abi.ArgumentMarshaling {
	return abi.ArgumentMarshaling{Name: name, Type: typ}
}

var (
	word     = abi.Argument{Type: abiType("bytes32")}
	addr     = abi.Argument{Type: abiType("address")}
	rawBytes = abi.Argument{Type: abiType("bytes")}

	domainArgs  = abi.Arguments{word, {Type: abiType("tuple", field("sourceChainId", "uint256"), field("sourceNetworkInstanceId", "bytes32"), field("targetChainId", "uint256"), field("targetNetworkInstanceId", "bytes32"), field("outboxInstanceId", "bytes32"), field("bridgeVersion", "uint32"), field("direction", "uint8"))}}
	kindArg     = abi.Argument{Type: abiType("uint8")}
	nonceArg    = abi.Argument{Type: abiType("uint64")}
	amountArg   = abi.Argument{Type: abiType("uint256")}
	messageArgs = abi.Arguments{addr, kindArg, rawBytes}
	appendArgs  = abi.Arguments{kindArg, rawBytes, nonceArg, amountArg}
	callArgs    = abi.Arguments{addr, rawBytes, nonceArg}
	assetFields = []abi.ArgumentMarshaling{field("mappingCommitment", "bytes32"), field("amount", "uint256"), field("recipient", "address"), field("refundRecipient", "address")}
	assetArgs   = abi.Arguments{{Type: abiType("tuple", assetFields...)}}
	idArgs      = abi.Arguments{word, word, nonceArg, addr, kindArg, rawBytes}

	keyArgs   = abi.Arguments{word, word, addr}
	domainTag = crypto.Keccak256Hash([]byte("METIS_SOURCE_DOMAIN_V1"))

	idTag = crypto.Keccak256Hash([]byte("METIS_MESSAGE_ID_V1"))

	keyTag = crypto.Keccak256Hash([]byte("METIS_SOURCE_KEY_V1"))
)

func (d SourceDomain) Hash() (common.Hash, error) {
	for _, id := range []*big.Int{d.SourceChainId, d.TargetChainId} {
		if id == nil || id.Sign() < 0 || id.BitLen() > 256 {
			return common.Hash{}, errors.New("invalid chain ID")
		}
	}
	if d.BridgeVersion != Version1 {
		return common.Hash{}, errors.New("unsupported bridge version")
	}
	if d.Direction > MetisToEthereum {
		return common.Hash{}, errors.New("invalid bridge direction")
	}
	raw, err := domainArgs.Pack(domainTag, d)
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(raw), nil
}

type Commitments struct{ MessageID, Leaf, SourceKey common.Hash }

func unpack(args abi.Arguments, raw []byte) ([]any, error) {
	v, err := args.Unpack(raw)
	if err != nil {
		return nil, err
	}
	canonical, err := args.Pack(v...)
	if err != nil || !bytes.Equal(raw, canonical) {
		return nil, errors.New("noncanonical bridge ABI")
	}
	return v, nil
}

func (e Envelope) Archive() ([]byte, error) {
	return messageArgs.Pack(e.SourceSender, e.MessageType, e.Payload)
}

func DecodeEnvelope(raw []byte) (Envelope, error) {
	v, err := unpack(messageArgs, raw)
	if err != nil {
		return Envelope{}, err
	}
	e := Envelope{v[0].(common.Address), v[1].(uint8), v[2].([]byte)}
	if e.SourceSender == (common.Address{}) {
		return Envelope{}, errors.New("zero source sender")
	}
	switch e.MessageType {
	case GenericCallKind:
		_, err = e.Generic()
	case AssetTransferKind:
		_, err = e.Asset()
	default:
		err = errors.New("unknown message type")
	}
	return e, err
}

func (e Envelope) Generic() (GenericCall, error) {
	if e.MessageType != GenericCallKind {
		return GenericCall{}, errors.New("expected generic call")
	}
	v, err := unpack(callArgs, e.Payload)
	if err != nil {
		return GenericCall{}, err
	}
	c := GenericCall{v[0].(common.Address), v[1].([]byte), v[2].(uint64)}
	if c.Target == (common.Address{}) || c.TargetGas == 0 {
		return GenericCall{}, errors.New("invalid generic payload")
	}
	return c, nil
}
func (e Envelope) Asset() (AssetTransfer, error) {
	if e.MessageType != AssetTransferKind {
		return AssetTransfer{}, errors.New("expected asset transfer")
	}
	v, err := unpack(assetArgs, e.Payload)
	if err != nil {
		return AssetTransfer{}, err
	}
	a := *abi.ConvertType(v[0], new(AssetTransfer)).(*AssetTransfer)
	if a.MappingCommitment == (common.Hash{}) || a.Amount.Sign() == 0 || a.Recipient == (common.Address{}) || a.RefundRecipient == (common.Address{}) {
		return AssetTransfer{}, errors.New("invalid asset payload")
	}
	return a, nil
}
func (e Envelope) Commitments(domain common.Hash, nonce uint64) Commitments {
	id, _ := idArgs.Pack(idTag, domain, nonce, e.SourceSender, e.MessageType, e.Payload)
	key, _ := keyArgs.Pack(keyTag, domain, e.SourceSender)
	h := crypto.Keccak256Hash(id)
	return Commitments{h, h, crypto.Keccak256Hash(key)}
}
func DecodeAppended(d SourceDomain, nonce uint64, raw []byte) (Envelope, Commitments, error) {
	domain, err := d.Hash()
	if err != nil {
		return Envelope{}, Commitments{}, err
	}
	e, err := DecodeEnvelope(raw)
	if err != nil {
		return Envelope{}, Commitments{}, err
	}
	return e, e.Commitments(domain, nonce), nil
}
func DecodeRecordedDelivery(domain common.Hash, nonce uint64, id common.Hash, raw []byte) (Envelope, error) {
	e, err := DecodeEnvelope(raw)
	if err != nil {
		return Envelope{}, err
	}
	if e.Commitments(domain, nonce).MessageID != id {
		return Envelope{}, errors.New("delivery differs from recorded message ID")
	}
	return e, nil
}
func DecodeGeneric(d SourceDomain, nonce uint64, raw []byte) (Envelope, GenericCall, Commitments, error) {
	e, ids, err := DecodeAppended(d, nonce, raw)
	if err != nil {
		return e, GenericCall{}, ids, err
	}
	c, err := e.Generic()
	return e, c, ids, err
}
func DecodeAsset(d SourceDomain, nonce uint64, raw []byte) (Envelope, AssetTransfer, Commitments, error) {
	e, ids, err := DecodeAppended(d, nonce, raw)
	if err != nil {
		return e, AssetTransfer{}, ids, err
	}
	a, err := e.Asset()
	return e, a, ids, err
}

type RootIdentity struct {
	SourceDomain, OutboxInstanceId                                     common.Hash
	BridgeVersion                                                      protocol.BridgeVersion
	EpochCapacity, Epoch, EpochStartNonce, EpochCount, RootGlobalCount uint64
	Root                                                               common.Hash
}

// NewRootIdentity derives the local epoch geometry from the four wire fields.
// The approved descriptor already binds the Outbox instance and version.
func NewRootIdentity(d SourceDomain, capacity, count uint64, root common.Hash) (RootIdentity, error) {
	source, err := d.Hash()
	if err != nil {
		return RootIdentity{}, err
	}
	if capacity == 0 || count == 0 {
		return RootIdentity{}, errors.New("invalid root extent")
	}
	epoch := (count - 1) / capacity
	start := epoch * capacity
	r := RootIdentity{SourceDomain: source, OutboxInstanceId: d.OutboxInstanceId, BridgeVersion: d.BridgeVersion, EpochCapacity: capacity, RootGlobalCount: count, Epoch: epoch, EpochStartNonce: start, EpochCount: count - start, Root: root}
	return r, r.Validate()
}

// Validate checks the supported rules and the exact extent of a nonempty root.
func (r RootIdentity) Validate() error {
	if r.BridgeVersion != Version1 {
		return errors.New("unsupported bridge version")
	}
	if r.EpochCapacity == 0 || r.EpochCapacity > 1<<32 || r.EpochCount == 0 || r.EpochCount > r.EpochCapacity ||
		r.Epoch > (^uint64(0)-r.EpochCount)/r.EpochCapacity || r.EpochStartNonce != r.Epoch*r.EpochCapacity ||
		r.RootGlobalCount != r.EpochStartNonce+r.EpochCount {
		return errors.New("invalid root epoch")
	}
	return nil
}

var rootTag = crypto.Keccak256Hash([]byte("METIS_ROOT_IDENTITY_V1"))

func (r RootIdentity) ID() (common.Hash, error) {
	if err := r.Validate(); err != nil {
		return common.Hash{}, err
	}
	raw, err := (abi.Arguments{word, word, nonceArg, nonceArg, word}).Pack(rootTag, r.SourceDomain, r.EpochCapacity, r.RootGlobalCount, r.Root)
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(raw), nil
}

var MessageAppendedID = crypto.Keccak256Hash([]byte("MessageAppended(bytes32,uint64,address,uint8,bytes,uint64,uint256)"))

// DecodeAppendLog checks canonical topics, archive and payload. The caller pins the emitting deployment and receipt.
func DecodeAppendLog(d SourceDomain, topics []common.Hash, data []byte) (Appended, Commitments, []byte, error) {
	if len(topics) != 4 || topics[0] != MessageAppendedID || !topics[2].Big().IsUint64() || topics[3].Big().BitLen() > 160 {
		return Appended{}, Commitments{}, nil, errors.New("invalid append topics")
	}
	v, err := unpack(appendArgs, data)
	if err != nil {
		return Appended{}, Commitments{}, nil, err
	}
	nonce := topics[2].Big().Uint64()
	version := v[2].(uint64)
	if version == 0 || nonce == ^uint64(0) {
		return Appended{}, Commitments{}, nil, errors.New("invalid append version or position")
	}
	raw, err := messageArgs.Pack(common.BytesToAddress(topics[3][:]), v[0], v[1])
	if err != nil {
		return Appended{}, Commitments{}, nil, err
	}
	e, c, err := DecodeAppended(d, nonce, raw)
	if err != nil || c.MessageID != topics[1] {
		return Appended{}, Commitments{}, nil, errors.New("invalid append identity or payload")
	}
	domain, _ := d.Hash()
	return Appended{e, domain, nonce, version, v[3].(*big.Int)}, c, raw, nil
}
