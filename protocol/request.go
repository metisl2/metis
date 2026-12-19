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
	MaxSequencers        = 64
	MaxBondBoostBPSLimit = 2000
	MaxRequestPrefix     = 16
	// All request fields are static ABI words.
	HubItemBytes              = 16 * 32
	MaxHubPrefixBytes         = 64 + MaxRequestPrefix*(64+HubItemBytes)
	HubRequestType       byte = 0x70
	KeyRevealRequestType byte = 0x72
)

// RequestHubAddress is fixed by the native protocol versions. A future hard
// fork must preserve this address and the identities of pending requests.
func RequestHubAddress() common.Address { return requestHubAddress }

func ValidRequestKind(k RequestKind) bool {
	return k <= WithdrawPrincipal || k >= Exit && k <= ForceRemoveSequencer
}
func TreasuryAddress() common.Address { return treasuryAddress }

var treasuryAddress = common.HexToAddress("0x4200000000000000000000000000000000001102")
var requestHubAddress = common.HexToAddress("0x4200000000000000000000000000000000001100")

type RequestKind = uint8

const (
	TopUp RequestKind = iota
	FundRewards
	WithdrawPrincipal
	_
	_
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
	TopUpBid
	WithdrawBidBalance
	ForceRemoveSequencer
)

type HubRequest struct {
	EnqueuedExecutionTime    uint64
	Instance                 [32]byte
	Sequence, EnqueuedHeight uint64
	Kind                     RequestKind
	Entity                   uint64
	Applicant, Recipient     common.Address
	GweiAmount               uint64
	Values                   [5]uint64
	Beneficiary              common.Address
	KeyID                    [32]byte
}

func (r HubRequest) ID(hub common.Address) common.Hash {
	var sequence [8]byte
	binary.LittleEndian.PutUint64(sequence[:], r.Sequence)
	domain := objectDomain("METIS_HUB_REQUEST")
	return crypto.Keccak256Hash(domain[:], r.Instance[:], hub[:], sequence[:])
}

var prefixArgs = abi.Arguments{{Type: abiType("bytes[]", nil)}}
var requestArgs = abi.Arguments{{Type: abiType("tuple", []abi.ArgumentMarshaling{
	{Name: "enqueuedExecutionTime", Type: "uint64"}, {Name: "instance", Type: "bytes32"},
	{Name: "sequence", Type: "uint64"}, {Name: "enqueuedHeight", Type: "uint64"}, {Name: "kind", Type: "uint8"}, {Name: "entity", Type: "uint64"},
	{Name: "applicant", Type: "address"}, {Name: "recipient", Type: "address"}, {Name: "gweiAmount", Type: "uint64"},
	{Name: "values", Type: "uint64[5]"}, {Name: "beneficiary", Type: "address"}, {Name: "keyID", Type: "bytes32"},
})}}

func abiType(name string, fields []abi.ArgumentMarshaling) abi.Type {
	t, err := abi.NewType(name, "", fields)
	if err != nil {
		panic(err)
	}
	return t
}

// DecodeRequestPrefix validates the ABI framing, including offsets and padding.
func (s Schedule) DecodeRequestPrefix(data []byte) ([]HubRequest, error) {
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
		out[i], err = s.DecodeHubItem(item)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (r HubRequest) KeyRequest() bool {
	return r.Kind == CreateSequencer || r.Kind == SetSequencerKey || r.Kind == AppointValidator
}

type DepositResolution struct {
	Request  HubRequest
	Accepted bool
}

func (r HubRequest) validFields() bool {
	if r.EnqueuedExecutionTime == 0 || !ValidRequestKind(r.Kind) {
		return false
	}
	switch r.Kind {
	case TopUp, TopUpBid, FundRewards, WithdrawPrincipal, WithdrawBidBalance, Exit, ForceRemoveSequencer:
		if r.Applicant == (common.Address{}) || r.Values != ([5]uint64{}) || r.Beneficiary != (common.Address{}) || r.KeyID != ([32]byte{}) {
			return false
		}
	}
	switch r.Kind {
	case TopUp, TopUpBid:
		return r.Recipient == r.Applicant && r.GweiAmount > 0
	case FundRewards:
		return r.Applicant == treasuryAddress && r.Entity == 0 && r.Recipient == (common.Address{}) && r.GweiAmount > 0
	case WithdrawPrincipal, WithdrawBidBalance:
		return r.Recipient != (common.Address{}) && r.GweiAmount > 0
	case Exit, ForceRemoveSequencer:
		return r.Recipient == (common.Address{}) && r.GweiAmount == 0
	}
	return true
}

func (r HubRequest) Encode() ([HubItemBytes]byte, error) {
	if !r.validFields() {
		return [HubItemBytes]byte{}, errors.New("unsupported or noncanonical Hub request")
	}
	raw, err := requestArgs.Pack(r)
	if err != nil {
		return [HubItemBytes]byte{}, err
	}
	return [HubItemBytes]byte(raw), nil
}

func decodeStoredRequest(item [HubItemBytes]byte) (HubRequest, error) {
	if !bytes.Equal(item[:24], make([]byte, 24)) {
		return HubRequest{}, errors.New("unsupported or noncanonical Hub request")
	}
	fields, err := requestArgs.Unpack(item[:])
	if err != nil {
		return HubRequest{}, err
	}
	r := *abi.ConvertType(fields[0], new(HubRequest)).(*HubRequest)
	canonical, err := r.Encode()
	if err != nil || canonical != item {
		return HubRequest{}, errors.New("unsupported or noncanonical Hub request")
	}
	return r, nil
}

func (s Schedule) DecodeHubItem(item []byte) (HubRequest, error) {
	if len(item) != HubItemBytes {
		return HubRequest{}, errors.New("invalid Hub item length")
	}
	// The first ABI word is the stable dispatch prefix for every Hub
	// encoding. Reject an unavailable historical version before decoding.
	if _, err := s.RequireVersion(binary.BigEndian.Uint64(item[24:32])); err != nil {
		return HubRequest{}, err
	}
	return decodeStoredRequest([HubItemBytes]byte(item))
}
