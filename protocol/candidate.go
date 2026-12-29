package protocol

import (
	"encoding/binary"
	"errors"
)

var errCandidateEncoding = errors.New("noncanonical candidate encoding")

// The V1 container holds two variable fields. Keep the original offset
// table in the transaction field as the only index.
const candidateHeaderSize = 8

type candidateLayout struct {
	count, end int
	reveals    []KeyRevealCommitment
}

// scanCandidate validates the entire layout before any state-dependent rule.
// Offsets are relative to their own field. Empty byte lists are canonical.
func scanCandidate(raw []byte) (candidateLayout, error) {
	var zero candidateLayout
	if len(raw) > MaxCandidateBytes {
		return zero, errProduction
	}
	if len(raw) < candidateHeaderSize || binary.LittleEndian.Uint32(raw) != candidateHeaderSize {
		return zero, errCandidateEncoding
	}
	k := binary.LittleEndian.Uint32(raw[4:])
	if k < candidateHeaderSize || uint64(k) > uint64(len(raw)) {
		return zero, errCandidateEncoding
	}
	layout := candidateLayout{end: int(k)}
	txs := raw[candidateHeaderSize:k]
	if len(txs) != 0 {
		if len(txs) < 4 {
			return zero, errCandidateEncoding
		}
		first := binary.LittleEndian.Uint32(txs)
		if first == 0 || first%4 != 0 || first/4 > MaxCandidateTransactions || uint64(first) > uint64(len(txs)) {
			return zero, errCandidateEncoding
		}
		layout.count = int(first / 4)
		prev := first
		for offset := 4; offset < int(first); offset += 4 {
			next := binary.LittleEndian.Uint32(txs[offset:])
			if next < prev || uint64(next) > uint64(len(txs)) || next-prev > MaxEncodedTxBytes {
				return zero, errCandidateEncoding
			}
			prev = next
		}
		if len(txs)-int(prev) > MaxEncodedTxBytes {
			return zero, errCandidateEncoding
		}
	}
	tail := raw[k:]
	if len(tail)%KeyRevealCommitmentBytes != 0 || len(tail)/KeyRevealCommitmentBytes > MaxKeyRevealsPerCandidate {
		return zero, errCandidateEncoding
	}
	if len(tail) > 0 {
		if err := UnmarshalSSZ(&layout.reveals, tail); err != nil {
			return zero, err
		}
	}
	return layout, nil
}

// The caller checks i against the count of this exact immutable input.
func (l candidateLayout) transaction(raw []byte, i int) []byte {
	txs := raw[candidateHeaderSize:l.end]
	start := binary.LittleEndian.Uint32(txs[4*i:])
	end := len(txs)
	if i+1 < l.count {
		end = int(binary.LittleEndian.Uint32(txs[4*(i+1):]))
	}
	return txs[start:end:end]
}
