// Package scheduler validates requested deliveries and records local attempts.
package scheduler

import (
	"errors"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/protocol/bridge"
)

type Prepared struct {
	To    common.Address
	Data  hexutil.Bytes
	Value hexutil.Big
}

// DecodeBatch uses only the source and capacity bound to the approved Dispatcher.
// Reconstruct every proposed root. Authentication against the remote state or
// cache is performed by the Dispatcher during the mandatory pinned simulation.
func DecodeBatch(method abi.Method, source bridge.SourceDomain, capacity uint64, dispatcher common.Address, call Prepared) ([]bridge.Message, error) {
	return decodeBatch(method, source, capacity, dispatcher, call, false)
}

// DecodeRecordedBatch recovers positions for reconciliation only. Previously
// signed strict requests still bind their original messages in the journal.
func DecodeRecordedBatch(method abi.Method, cfg *Configuration, call Prepared) ([]bridge.Message, error) {
	return decodeBatch(method, cfg.Source, cfg.EpochCapacity, cfg.Dispatcher, call, true)
}

func decodeBatch(method abi.Method, source bridge.SourceDomain, capacity uint64, dispatcher common.Address, call Prepared, recorded bool) ([]bridge.Message, error) {
	if call.To != dispatcher || call.Value.ToInt().Sign() != 0 || source.Direction != bridge.EthereumToMetis || capacity == 0 || capacity > 1<<imt.Depth {
		return nil, errors.New("invalid batch destination, source, capacity or value")
	}
	b, err := bridge.BatchInputs(method, call.Data)
	if err != nil {
		return nil, err
	}
	if b.GasFloor != 0 {
		return nil, errors.New("executor requires original target gas")
	}
	if b.RequireAll && !recorded {
		return nil, errors.New("executor requires ordinary delivery (requireAll=false)")
	}
	roots := map[uint64]common.Hash{}
	var messages []bridge.Message
	for _, part := range b.Ranges {
		base := (part.RootCount - 1) / capacity * capacity
		if part.StartNonce < base {
			return nil, errors.New("range crosses epoch")
		}
		leaves := make([]common.Hash, len(part.Messages))
		for i, e := range part.Messages {
			raw, err := e.Archive()
			if err != nil {
				return nil, err
			}
			msg, leaf, err := bridge.DecodeMessage(source, part.StartNonce+uint64(i), raw)
			if err != nil {
				return nil, err
			}
			leaves[i] = leaf
			messages = append(messages, msg)
		}
		aux := make([]common.Hash, len(part.AuxiliaryHashes))
		for i, h := range part.AuxiliaryHashes {
			aux[i] = h
		}
		root, ok := imt.RangeRoot(part.RootCount-base, part.StartNonce-base, leaves, aux)
		if !ok {
			return nil, errors.New("invalid range proof")
		}
		if prior, ok := roots[part.RootCount]; ok && (prior != root || len(part.RootProof) > 0) {
			return nil, errors.New("conflicting batch root or repeated proof")
		}
		roots[part.RootCount] = root
	}
	return messages, nil
}
