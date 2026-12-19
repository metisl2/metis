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
type SourceFee struct {
	FeeVersion                             uint64
	AmountWei                              *big.Int
	CanonicalMessageBytes, ServiceGasUnits uint64
}
type Envelope struct {
	SourceDomain common.Hash
	SourceNonce  uint64
	SourceSender common.Address
	MessageType  uint8
	SourceFee    SourceFee
	Payload      []byte
}
type GenericCall struct {
	Target         common.Address
	Data           []byte
	TargetGasLimit uint64
}

type AssetTransfer struct {
	AssetId                    common.Hash
	MappingVersion             uint32
	Direction                  uint8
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
	word        = abi.Argument{Type: abiType("bytes32")}
	addr        = abi.Argument{Type: abiType("address")}
	rawBytes    = abi.Argument{Type: abiType("bytes")}
	feeFields   = []abi.ArgumentMarshaling{field("feeVersion", "uint64"), field("amountWei", "uint256"), field("canonicalMessageBytes", "uint64"), field("serviceGasUnits", "uint64")}
	domainArgs  = abi.Arguments{word, {Type: abiType("tuple", field("sourceChainId", "uint256"), field("sourceNetworkInstanceId", "bytes32"), field("targetChainId", "uint256"), field("targetNetworkInstanceId", "bytes32"), field("outboxInstanceId", "bytes32"), field("bridgeVersion", "uint32"), field("direction", "uint8"))}}
	messageArgs = abi.Arguments{{Type: abiType("tuple", field("sourceDomain", "bytes32"), field("sourceNonce", "uint64"), field("sourceSender", "address"), field("messageType", "uint8"), abi.ArgumentMarshaling{Name: "sourceFee", Type: "tuple", Components: feeFields}, field("payload", "bytes"))}}
	callArgs    = abi.Arguments{{Type: abiType("tuple", field("target", "address"), field("data", "bytes"), field("targetGasLimit", "uint64"))}}
	assetArgs   = abi.Arguments{{Type: abiType("tuple", field("assetId", "bytes32"), field("mappingVersion", "uint32"), field("direction", "uint8"), field("amount", "uint256"), field("recipient", "address"), field("refundRecipient", "address"))}}
	payloadArgs = abi.Arguments{word, addr, {Type: abiType("tuple", feeFields...)}, rawBytes}
	idArgs      = abi.Arguments{word, word, {Type: abiType("uint64")}, {Type: abiType("uint8")}, word}
	leafArgs    = abi.Arguments{word, rawBytes}
	keyArgs     = abi.Arguments{word, word, addr}
	domainTag   = crypto.Keccak256Hash([]byte("METIS_SOURCE_DOMAIN_V1"))
	payloadTag  = crypto.Keccak256Hash([]byte("METIS_MESSAGE_PAYLOAD_V1"))
	idTag       = crypto.Keccak256Hash([]byte("METIS_MESSAGE_ID_V1"))
	leafTag     = crypto.Keccak256Hash([]byte("METIS_IMT_LEAF_V1"))
	keyTag      = crypto.Keccak256Hash([]byte("METIS_SOURCE_KEY_V1"))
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

func decodeEnvelope(d SourceDomain, raw []byte) (Envelope, error) {
	domain, err := d.Hash()
	if err != nil {
		return Envelope{}, err
	}
	return decodeDomainEnvelope(domain, raw)
}

func decodeDomainEnvelope(domain common.Hash, raw []byte) (Envelope, error) {
	values, err := messageArgs.Unpack(raw)
	if err != nil {
		return Envelope{}, err
	}
	e := *abi.ConvertType(values[0], new(Envelope)).(*Envelope)
	canonical, err := messageArgs.Pack(e)
	if err != nil || !bytes.Equal(raw, canonical) || e.SourceDomain != domain || e.SourceSender == (common.Address{}) {
		return Envelope{}, errors.New("invalid bridge envelope")
	}
	return e, nil
}

// DecodeAppended reconstructs the commitments of a canonical envelope emitted
// by an authenticated source Outbox. For assets the source has already priced
// the historical mapping; callers validating an unexecuted transfer use DecodeAsset.
func DecodeAppended(d SourceDomain, raw []byte) (Envelope, Commitments, error) {
	e, err := decodeEnvelope(d, raw)
	if err != nil {
		return Envelope{}, Commitments{}, err
	}
	ids, err := e.appendedCommitments(d.Direction, raw)
	return e, ids, err
}

// DecodeRecordedDelivery checks an Ethereum-to-Metis envelope against a
// recorded domain and MessageID for queue recovery or settlement. Sending
// still requires an authorized source.
func DecodeRecordedDelivery(domain, messageID common.Hash, raw []byte) (Envelope, error) {
	e, err := decodeDomainEnvelope(domain, raw)
	if err != nil {
		return Envelope{}, err
	}
	ids, err := e.appendedCommitments(EthereumToMetis, raw)
	if err != nil {
		return Envelope{}, err
	}
	if ids.MessageID != messageID {
		return Envelope{}, errors.New("delivery differs from recorded message ID")
	}
	return e, nil
}

func (e Envelope) appendedCommitments(direction uint8, raw []byte) (Commitments, error) {
	var ids Commitments
	var err error
	if e.MessageType == AssetTransferKind {
		_, ids, err = e.openAsset(direction, raw, e.SourceFee.ServiceGasUnits)
	} else {
		_, ids, err = e.openGeneric(direction, raw)
	}
	return ids, err
}

// DecodeGeneric authenticates the encoding and domain. Source inclusion is verified by the caller.
func DecodeGeneric(d SourceDomain, raw []byte) (Envelope, GenericCall, Commitments, error) {
	e, err := decodeEnvelope(d, raw)
	if err != nil {
		return e, GenericCall{}, Commitments{}, err
	}
	c, ids, err := e.openGeneric(d.Direction, raw)
	return e, c, ids, err
}

func (e Envelope) openGeneric(direction uint8, raw []byte) (GenericCall, Commitments, error) {
	var c GenericCall
	if e.MessageType != GenericCallKind {
		return c, Commitments{}, errors.New("invalid bridge envelope")
	}
	values, err := callArgs.Unpack(e.Payload)
	if err != nil {
		return c, Commitments{}, err
	}
	c = *abi.ConvertType(values[0], new(GenericCall)).(*GenericCall)
	payload, err := callArgs.Pack(c)
	if err != nil || !bytes.Equal(payload, e.Payload) || c.Target == (common.Address{}) {
		return c, Commitments{}, errors.New("invalid generic payload")
	}
	ids, err := e.commitments(direction, raw, c.TargetGasLimit)
	return c, ids, err
}

// DecodeAsset uses the service gas rule of the authenticated historical mapping.
func DecodeAsset(d SourceDomain, raw []byte, mappingServiceGasUnits uint64) (Envelope, AssetTransfer, Commitments, error) {
	e, err := decodeEnvelope(d, raw)
	if err != nil {
		return e, AssetTransfer{}, Commitments{}, err
	}
	a, ids, err := e.openAsset(d.Direction, raw, mappingServiceGasUnits)
	return e, a, ids, err
}

func (e Envelope) openAsset(direction uint8, raw []byte, units uint64) (AssetTransfer, Commitments, error) {
	var a AssetTransfer
	if e.MessageType != AssetTransferKind {
		return a, Commitments{}, errors.New("invalid bridge envelope")
	}
	values, err := assetArgs.Unpack(e.Payload)
	if err != nil {
		return a, Commitments{}, err
	}
	a = *abi.ConvertType(values[0], new(AssetTransfer)).(*AssetTransfer)
	payload, err := assetArgs.Pack(a)
	if err != nil || !bytes.Equal(payload, e.Payload) || a.Direction != direction || a.AssetId == (common.Hash{}) || a.Amount.Sign() == 0 || a.Recipient == (common.Address{}) || a.RefundRecipient == (common.Address{}) {
		return a, Commitments{}, errors.New("invalid asset payload")
	}
	ids, err := e.commitments(direction, raw, units)
	return a, ids, err
}

func (e Envelope) commitments(direction uint8, raw []byte, units uint64) (Commitments, error) {
	var size uint64
	if direction == EthereumToMetis {
		size = uint64(len(raw))
	} else {
		units = 0
	}
	if e.SourceFee.CanonicalMessageBytes != size || e.SourceFee.ServiceGasUnits != units {
		return Commitments{}, errors.New("invalid bridge fee basis")
	}
	// The canonical round trip has already checked these ABI types.
	preimage, _ := payloadArgs.Pack(payloadTag, e.SourceSender, e.SourceFee, e.Payload)
	id, _ := idArgs.Pack(idTag, e.SourceDomain, e.SourceNonce, e.MessageType, crypto.Keccak256Hash(preimage))
	leaf, _ := leafArgs.Pack(leafTag, raw)
	key, _ := keyArgs.Pack(keyTag, e.SourceDomain, e.SourceSender)
	return Commitments{crypto.Keccak256Hash(id), crypto.Keccak256Hash(leaf), crypto.Keccak256Hash(key)}, nil
}

type RootIdentity struct {
	SourceDomain, OutboxInstanceId                                     common.Hash
	BridgeVersion                                                      protocol.BridgeVersion
	EpochCapacity, Epoch, EpochStartNonce, EpochCount, RootGlobalCount uint64
	Root                                                               common.Hash
}

// RootTuple mirrors the raw Solidity ABI. go-ethereum decodes uint32 into
// its built-in type, including inside nested batches.
type RootTuple struct {
	SourceDomain, OutboxInstanceId                                     common.Hash
	BridgeVersion                                                      uint32
	EpochCapacity, Epoch, EpochStartNonce, EpochCount, RootGlobalCount uint64
	Root                                                               common.Hash
}

func (t RootTuple) Identity() RootIdentity {
	return RootIdentity{t.SourceDomain, t.OutboxInstanceId, protocol.BridgeVersion(t.BridgeVersion),
		t.EpochCapacity, t.Epoch, t.EpochStartNonce, t.EpochCount, t.RootGlobalCount, t.Root}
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
var rootFields = []abi.ArgumentMarshaling{
	field("sourceDomain", "bytes32"), field("outboxInstanceId", "bytes32"), field("bridgeVersion", "uint32"),
	field("epochCapacity", "uint64"), field("epoch", "uint64"), field("epochStartNonce", "uint64"),
	field("epochCount", "uint64"), field("rootGlobalCount", "uint64"), field("root", "bytes32"),
}
var rootArgs = abi.Arguments{word, {Type: abiType("tuple", rootFields...)}}

func (r RootIdentity) ID() (common.Hash, error) {
	if err := r.Validate(); err != nil {
		return common.Hash{}, err
	}
	raw, err := rootArgs.Pack(rootTag, r)
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(raw), nil
}

// EncodeABI returns the Solidity tuple used in an immutable root object.
func (r RootIdentity) EncodeABI() ([]byte, error) {
	return rootArgs[1:].Pack(r)
}

// DecodeRootIdentity opens the exact Solidity tuple used in the immutable root object.
func DecodeRootIdentity(raw []byte) (RootIdentity, error) {
	fields := rootArgs[1:]
	values, err := fields.Unpack(raw)
	if err != nil {
		return RootIdentity{}, err
	}
	r := abi.ConvertType(values[0], new(RootTuple)).(*RootTuple).Identity()
	if err := r.Validate(); err != nil {
		return RootIdentity{}, err
	}
	canonical, err := r.EncodeABI()
	if err != nil || !bytes.Equal(canonical, raw) {
		return RootIdentity{}, errors.New("invalid canonical root identity")
	}
	return r, nil
}

// MessageAppendedID identifies the canonical Outbox append event.
var MessageAppendedID = crypto.Keccak256Hash([]byte("MessageAppended(bytes32,bytes32,uint64,bytes)"))

// DecodeAppendLog binds the indexed identity, domain and nonce to the emitted
// canonical envelope. The caller authenticates the emitter and receipt status.
func DecodeAppendLog(d SourceDomain, topics []common.Hash, data []byte) (Envelope, Commitments, []byte, error) {
	if len(topics) != 4 || topics[0] != MessageAppendedID {
		return Envelope{}, Commitments{}, nil, errors.New("invalid Outbox append topics")
	}
	args := abi.Arguments{rawBytes}
	v, err := args.Unpack(data)
	if err != nil {
		return Envelope{}, Commitments{}, nil, err
	}
	canonical, err := args.Pack(v...)
	if err != nil || !bytes.Equal(canonical, data) {
		return Envelope{}, Commitments{}, nil, errors.New("noncanonical Outbox event")
	}
	raw := v[0].([]byte)
	env, ids, err := DecodeAppended(d, raw)
	if err != nil {
		return Envelope{}, Commitments{}, nil, err
	}
	if ids.MessageID != topics[1] || env.SourceDomain != topics[2] || common.BigToHash(new(big.Int).SetUint64(env.SourceNonce)) != topics[3] {
		return Envelope{}, Commitments{}, nil, errors.New("outbox message identity mismatch")
	}
	return env, ids, raw, nil
}
