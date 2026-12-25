package bridge

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

const MaxBatchRanges = 32
const ExecuteMessagesSignature = "executeMessages((uint64,bytes,uint64,(address,uint8,bytes)[],bytes32[])[],uint64,bool)"

var rangeFields = []abi.ArgumentMarshaling{field("rootCount", "uint64"), field("rootProof", "bytes"), field("startNonce", "uint64"), {Name: "messages", Type: "tuple[]", Components: []abi.ArgumentMarshaling{field("sourceSender", "address"), field("messageType", "uint8"), field("payload", "bytes")}}, field("auxiliaryHashes", "bytes32[]")}

func ExecuteMessagesMethod() abi.Method {
	args := abi.Arguments{{Type: abiType("tuple[]", rangeFields...)}, nonceArg, {Type: abiType("bool")}}
	return abi.NewMethod("executeMessages", "executeMessages", abi.Function, "nonpayable", false, false, args, nil)
}

type MessageRange struct {
	RootCount       uint64
	RootProof       []byte
	StartNonce      uint64
	Messages        []Envelope
	AuxiliaryHashes [][32]byte
}
type ExecutionBatch struct {
	Ranges     []MessageRange
	GasFloor   uint64
	RequireAll bool
}

func BatchInputs(method abi.Method, data []byte) (ExecutionBatch, error) {
	if method.Sig != ExecuteMessagesSignature || !bytes.HasPrefix(data, method.ID) {
		return ExecutionBatch{}, errors.New("expected executeMessages")
	}
	v, err := unpack(method.Inputs, data[len(method.ID):])
	if err != nil {
		return ExecutionBatch{}, err
	}
	b := ExecutionBatch{*abi.ConvertType(v[0], new([]MessageRange)).(*[]MessageRange), v[1].(uint64), v[2].(bool)}
	return b, b.CheckPositions()
}

func (b ExecutionBatch) CheckPositions() error {
	if len(b.Ranges) == 0 || len(b.Ranges) > MaxBatchRanges {
		return errors.New("invalid batch shape")
	}
	for i, r := range b.Ranges {
		n := uint64(len(r.Messages))
		if n == 0 || r.StartNonce >= r.RootCount || n > r.RootCount-r.StartNonce || len(r.AuxiliaryHashes) > 64 {
			return errors.New("invalid range extent")
		}
		for _, p := range b.Ranges[:i] {
			if r.StartNonce < p.StartNonce+uint64(len(p.Messages)) && p.StartNonce < r.StartNonce+n {
				return errors.New("overlapping source ranges")
			}
		}
	}
	return nil
}

func (b ExecutionBatch) Calldata() ([]byte, error) {
	if err := b.CheckPositions(); err != nil {
		return nil, err
	}
	m := ExecuteMessagesMethod()
	body, err := m.Inputs.Pack(b.Ranges, b.GasFloor, b.RequireAll)
	if err != nil {
		return nil, err
	}
	return append(m.ID, body...), nil
}
func (r MessageRange) Cancellation() ([]byte, error) {
	if len(r.Messages) != 1 || r.Messages[0].MessageType != AssetTransferKind {
		return nil, errors.New("expected one asset")
	}
	if err := (ExecutionBatch{Ranges: []MessageRange{r}}).CheckPositions(); err != nil {
		return nil, err
	}
	return encodeDelivery("cancelAsset", abi.Arguments{{Type: abiType("tuple", rangeFields...)}}, r)
}

// Segment retains the authenticated identity and raw archive until the final
// batch is selected. Only the first segment for a root carries its proof.
type RootInput struct {
	Identity               RootIdentity
	AuthenticationEvidence []byte
}
type RangeInput struct {
	StartNonce      uint64
	Envelopes       [][]byte
	AuxiliaryHashes [][32]byte
}
type Segment struct {
	Root  RootInput
	Range RangeInput
}

func EncodeBatch(segments []Segment) ([]byte, error) {
	batch, err := BuildBatch(segments)
	if err != nil {
		return nil, err
	}
	return batch.Calldata()
}

func BuildBatch(segments []Segment) (ExecutionBatch, error) {
	var b ExecutionBatch
	opened := make(map[RootIdentity]bool)
	for i, s := range segments {
		r := s.Root.Identity
		if err := r.Validate(); err != nil {
			return ExecutionBatch{}, err
		}
		if i > 0 && (r.SourceDomain != segments[0].Root.Identity.SourceDomain || r.EpochCapacity != segments[0].Root.Identity.EpochCapacity) {
			return ExecutionBatch{}, errors.New("mixed source domains or capacity")
		}
		if s.Range.StartNonce < r.EpochStartNonce {
			return ExecutionBatch{}, errors.New("range starts before epoch")
		}
		part := MessageRange{StartNonce: s.Range.StartNonce, RootCount: r.RootGlobalCount, AuxiliaryHashes: s.Range.AuxiliaryHashes}
		if !opened[r] {
			part.RootProof = s.Root.AuthenticationEvidence
			opened[r] = true
		}
		for _, raw := range s.Range.Envelopes {
			e, err := DecodeEnvelope(raw)
			if err != nil {
				return ExecutionBatch{}, err
			}
			part.Messages = append(part.Messages, e)
		}
		b.Ranges = append(b.Ranges, part)
	}
	return b, b.CheckPositions()
}

func RootAuthenticationCall(count uint64, root common.Hash) []byte {
	data, _ := encodeDelivery("authenticatedRoots", abi.Arguments{nonceArg, word}, count, root)
	return data
}

// AuthenticationRanges extracts proof material from canonical direct calls.
// Nested wallets and noncanonical inputs require trace-based recovery.
func AuthenticationRanges(data []byte) []MessageRange {
	if b, err := BatchInputs(ExecuteMessagesMethod(), data); err == nil {
		return b.Ranges
	}
	args := abi.Arguments{{Type: abiType("tuple", rangeFields...)}}
	method := abi.NewMethod("cancelAsset", "cancelAsset", abi.Function, "nonpayable", false, false, args, nil)
	if !bytes.HasPrefix(data, method.ID) {
		return nil
	}
	values, err := unpack(args, data[len(method.ID):])
	if err != nil {
		return nil
	}
	one := *abi.ConvertType(values[0], new(MessageRange)).(*MessageRange)
	if _, err := one.Cancellation(); err != nil {
		return nil
	}
	return []MessageRange{one}
}
