package scheduler

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol/bridge"
)

const MaxBatchRanges = 32
const MaxBatchMessages = 256
const ExecuteMessagesSignature = "executeMessages((((bytes32,bytes32,uint32,uint64,uint64,uint64,uint64,uint64,bytes32),bytes)[],(uint32,uint64,bytes[],bytes32[])[]))"

type RootInput struct {
	Identity               bridge.RootIdentity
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
			Identity               bridge.RootTuple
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

// DecodeBatch binds each segment to an independently approved source and root,
// then rejects reused source positions across ranges, including historical roots.
func DecodeBatch(method abi.Method, sources []bridge.SourceDomain, dispatcher common.Address, call Prepared) ([]Message, error) {
	if call.To != dispatcher || call.Value.ToInt().Sign() != 0 {
		return nil, errors.New("invalid batch destination or value")
	}
	batch, err := BatchInputs(method, call.Data)
	if err != nil {
		return nil, err
	}
	if len(batch.Ranges) == 0 || len(batch.Ranges) > MaxBatchRanges || len(batch.Roots) == 0 || len(batch.Roots) > len(batch.Ranges) {
		return nil, errors.New("invalid batch shape")
	}
	domains, err := sourceDomains(sources)
	if err != nil {
		return nil, err
	}
	return batch.decode(domains)
}
func sourceDomains(sources []bridge.SourceDomain) (map[common.Hash]bridge.SourceDomain, error) {
	domains := make(map[common.Hash]bridge.SourceDomain)
	for _, d := range sources {
		id, err := d.Hash()
		if err != nil {
			return nil, err
		}
		domains[id] = d
	}
	return domains, nil
}
func (batch ExecutionBatch) decode(domains map[common.Hash]bridge.SourceDomain) ([]Message, error) {
	used := make([]bool, len(batch.Roots))
	seen := make(map[struct {
		Domain common.Hash
		Nonce  uint64
	}]bool)
	var messages []Message
	for _, part := range batch.Ranges {
		if int64(part.RootIndex) >= int64(len(batch.Roots)) || len(part.Envelopes)+len(messages) > MaxBatchMessages {
			return nil, errors.New("range index or batch message limit")
		}
		used[part.RootIndex] = true
		root := batch.Roots[part.RootIndex].Identity
		domain, ok := domains[root.SourceDomain]
		if !ok {
			return nil, errors.New("batch uses an unapproved source")
		}
		segment, err := decodeRange(root, domain, part.Envelopes, part.AuxiliaryHashes)
		if err != nil {
			return nil, err
		}
		if segment[0].SourceNonce != part.StartNonce {
			return nil, errors.New("range start differs from first envelope")
		}
		for _, m := range segment {
			k := struct {
				Domain common.Hash
				Nonce  uint64
			}{root.SourceDomain, m.SourceNonce}
			if seen[k] {
				return nil, fmt.Errorf("overlapping source nonce %d", m.SourceNonce)
			}
			seen[k] = true
		}
		messages = append(messages, segment...)
	}
	if slices.Contains(used, false) {
		return nil, errors.New("unreferenced batch root")
	}
	return messages, nil
}
