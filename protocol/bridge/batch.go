package bridge

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"math"
)

const MaxBatchRanges = 32
const MaxBatchMessages = 256
const ExecuteMessagesSignature = "executeMessages((((bytes32,bytes32,uint32,uint64,uint64,uint64,uint64,uint64,bytes32),bytes)[],(uint32,uint64,bytes[],bytes32[])[]))"

type RootInput struct {
	Identity               RootIdentity
	AuthenticationEvidence []byte
}
type MessageRange struct {
	RootIndex       uint32
	StartNonce      uint64
	Envelopes       [][]byte
	AuxiliaryHashes [][32]byte
}
type ExecutionBatch struct {
	Roots  []RootInput
	Ranges []MessageRange
}

func BatchInputs(method abi.Method, data []byte) (ExecutionBatch, error) {
	if method.Sig != ExecuteMessagesSignature || !bytes.HasPrefix(data, method.ID) {
		return ExecutionBatch{}, errors.New("expected executeMessages")
	}
	wire := data[len(method.ID):]
	args, err := method.Inputs.Unpack(wire)
	if err != nil {
		return ExecutionBatch{}, err
	}
	canonical, err := method.Inputs.Pack(args...)
	if err != nil || !bytes.Equal(canonical, wire) {
		return ExecutionBatch{}, errors.New("noncanonical execution batch")
	}
	type batchTuple struct {
		Roots []struct {
			Identity               RootTuple
			AuthenticationEvidence []byte
		}
		Ranges []MessageRange
	}
	decoded := abi.ConvertType(args[0], new(batchTuple)).(*batchTuple)
	batch := ExecutionBatch{Roots: make([]RootInput, len(decoded.Roots)), Ranges: decoded.Ranges}
	for i, root := range decoded.Roots {
		batch.Roots[i] = RootInput{root.Identity.Identity(), root.AuthenticationEvidence}
	}
	return batch, nil
}

// Segment pairs a source interval with its authenticated root. The index
// into the wire root list is determined by first use, never by the caller.
type Segment struct {
	Root  RootInput
	Range MessageRange
}

func EncodeBatch(segments []Segment) ([]byte, error) {
	if len(segments) == 0 || len(segments) > MaxBatchRanges {
		return nil, errors.New("invalid execution batch range count")
	}
	var batch ExecutionBatch
	indices := make(map[RootIdentity]uint32)
	for _, segment := range segments {
		index, ok := indices[segment.Root.Identity]
		if !ok {
			index = uint32(len(batch.Roots)) // #nosec G115 -- bounded by MaxBatchRanges
			indices[segment.Root.Identity] = index
			batch.Roots = append(batch.Roots, segment.Root)
		}
		part := segment.Range
		part.RootIndex = index
		batch.Ranges = append(batch.Ranges, part)
	}
	if err := batch.CheckPositions(); err != nil {
		return nil, err
	}
	method := ExecuteMessagesMethod()
	args, err := method.Inputs.Pack(batch)
	if err != nil {
		return nil, err
	}
	return append(method.ID[:4:4], args...), nil
}

// CheckPositions validates the declared intervals. A decoder must also
// authenticate the envelopes and compare their nonces with each interval.
func (b ExecutionBatch) CheckPositions() error {
	if len(b.Ranges) == 0 || len(b.Ranges) > MaxBatchRanges || len(b.Roots) == 0 || len(b.Roots) > len(b.Ranges) {
		return errors.New("invalid batch shape")
	}
	type position struct {
		domain common.Hash
		nonce  uint64
	}
	seen := make(map[position]bool)
	used := make([]bool, len(b.Roots))
	for _, part := range b.Ranges {
		n := len(part.Envelopes)
		if int64(part.RootIndex) >= int64(len(b.Roots)) || n == 0 || n > MaxBatchMessages-len(seen) || uint64(n-1) > math.MaxUint64-part.StartNonce {
			return errors.New("invalid range index or batch message interval")
		}
		used[part.RootIndex] = true
		domain := b.Roots[part.RootIndex].Identity.SourceDomain
		for i := range n {
			key := position{domain, part.StartNonce + uint64(i)}
			if seen[key] {
				return fmt.Errorf("overlapping source nonce %d", key.nonce)
			}
			seen[key] = true
		}
	}
	if slices.Contains(used, false) {
		return errors.New("unreferenced batch root")
	}
	return nil
}
