package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	MaxSequencers    = 16
	MaxRequestPrefix = 16
	// All request fields are static ABI words.
	HubItemBytes              = 16 * 32
	MaxHubPrefixBytes         = 64 + MaxRequestPrefix*(64+HubItemBytes)
	HubRequestType       byte = 0x70
	KeyRevealRequestType byte = 0x72
)

// RequestHubAddress is fixed by the native protocol profiles. Hub upgrades
// replace the implementation at this address while request identities hold.
func RequestHubAddress() common.Address { return requestHubAddress }

var requestHubAddress = common.HexToAddress("0x4200000000000000000000000000000000001100")

type RequestKind = uint8

const (
	TopUp RequestKind = iota
	FundRewards
	WithdrawPrincipal
	ClaimBid
	ClaimReward
	Exit
	SetParameters
	AppointValidator
	CreateSequencer
	ApproveSequencer
	RevokeSequencer
	ConfigurePayout
	SetSequencerKey
	NominateOwner
	AcceptOwner
	RestoreSequencer
	CancelKeyRequest
)

type HubRequest struct {
	Schema, Instance           [32]byte
	Sequence                   uint64
	Kind                       RequestKind
	Entity                     uint64
	Applicant, Recipient       common.Address
	GweiAmount, EnqueuedHeight uint64
	Values                     [5]uint64
	Beneficiary                common.Address
	KeyID                      [32]byte
}

func (r HubRequest) ID(hub common.Address) common.Hash {
	var sequence [8]byte
	binary.LittleEndian.PutUint64(sequence[:], r.Sequence)
	domain := objectDomain("METIS_HUB_REQUEST")
	return crypto.Keccak256Hash(domain[:], r.Instance[:], hub[:], sequence[:])
}

var RequestSchema = func() (schema [32]byte) { copy(schema[:], "METIS_REQUEST_KEY_REVEAL"); return }()

var InitialRequestSchema = func() (schema [32]byte) { copy(schema[:], "METIS_REQUEST_INITIAL"); return }()
var prefixArgs = abi.Arguments{{Type: abiType("bytes[]", nil)}}
var requestArgs = abi.Arguments{{Type: abiType("tuple", []abi.ArgumentMarshaling{
	{Name: "schema", Type: "bytes32"}, {Name: "instance", Type: "bytes32"},
	{Name: "sequence", Type: "uint64"}, {Name: "kind", Type: "uint8"}, {Name: "entity", Type: "uint64"},
	{Name: "applicant", Type: "address"}, {Name: "recipient", Type: "address"}, {Name: "gweiAmount", Type: "uint64"},
	{Name: "enqueuedHeight", Type: "uint64"}, {Name: "values", Type: "uint64[5]"}, {Name: "beneficiary", Type: "address"}, {Name: "keyID", Type: "bytes32"},
})}}

func abiType(name string, fields []abi.ArgumentMarshaling) abi.Type {
	t, err := abi.NewType(name, "", fields)
	if err != nil {
		panic(err)
	}
	return t
}

// DecodeRequestPrefix validates the ABI framing, including offsets and padding,
// and checks the item schema at its enqueue height. A zero activation uses the
// current schema from Genesis.
func DecodeRequestPrefix(data []byte, currentSchemaFrom uint64) ([]HubRequest, error) {
	if len(data) > MaxHubPrefixBytes {
		return nil, errors.New("hub output exceeds byte budget")
	}
	values, err := prefixArgs.Unpack(data)
	if err != nil {
		return nil, err
	}
	raw := values[0].([][]byte)
	if len(raw) > MaxRequestPrefix {
		return nil, errors.New("oversized Hub prefix")
	}
	canonical, err := prefixArgs.Pack(raw)
	if err != nil || !bytes.Equal(data, canonical) {
		return nil, errors.New("noncanonical Hub prefix")
	}
	out := make([]HubRequest, len(raw))
	for i, item := range raw {
		out[i], err = decodeHubItem(item, currentSchemaFrom)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (r HubRequest) KeyRequest() bool {
	return r.Kind == CreateSequencer || r.Kind == SetSequencerKey || r.Kind == AppointValidator
}

// ValidateCancel authenticates which fields the current Hub schema may export
// for cancellation. Values[1] is set by the Hub from its owner at enqueue.
func (r HubRequest) ValidateCancel() error {
	if r.Schema != RequestSchema || r.Applicant == (common.Address{}) || r.Entity != 0 ||
		r.Recipient != (common.Address{}) || r.GweiAmount != 0 || r.Beneficiary != (common.Address{}) || r.KeyID != ([32]byte{}) ||
		r.Values[0] == 0 || r.Values[0] >= r.Sequence || r.Values[1] > 1 || r.Values[2] != 0 || r.Values[3] != 0 || r.Values[4] != 0 {
		return errors.New("noncanonical key request cancellation")
	}
	return nil
}

type DepositResolution struct {
	Request  HubRequest
	Accepted bool
}

func (r HubRequest) Encode() ([HubItemBytes]byte, error) {
	raw, err := requestArgs.Pack(r)
	if err != nil {
		return [HubItemBytes]byte{}, err
	}
	return [HubItemBytes]byte(raw), nil
}
func DecodeStoredRequest(item [HubItemBytes]byte) (HubRequest, error) {
	fields, err := requestArgs.Unpack(item[:])
	if err != nil {
		return HubRequest{}, err
	}
	return *abi.ConvertType(fields[0], new(HubRequest)).(*HubRequest), nil
}

func decodeHubItem(item []byte, currentSchemaFrom uint64) (HubRequest, error) {
	if len(item) != HubItemBytes {
		return HubRequest{}, errors.New("invalid Hub item length")
	}
	initial := bytes.Equal(item[:32], InitialRequestSchema[:])
	fields, err := requestArgs.Unpack(item)
	if err != nil {
		return HubRequest{}, err
	}
	r := abi.ConvertType(fields[0], new(HubRequest)).(*HubRequest)
	canonical, err := requestArgs.Pack(*r)
	if err != nil || !bytes.Equal(canonical, item) || (initial && r.Schema != InitialRequestSchema || !initial && r.Schema != RequestSchema) || r.Kind > CancelKeyRequest {
		return HubRequest{}, errors.New("unsupported or noncanonical Hub request")
	}
	if initial != (r.EnqueuedHeight < currentSchemaFrom) {
		return HubRequest{}, errors.New("request Schema differs from enqueue profile")
	}
	if r.Kind == CancelKeyRequest {
		return *r, r.ValidateCancel()
	}
	return *r, nil
}
