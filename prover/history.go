package prover

import (
	"cmp"
	"encoding/binary"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// HistoryFact identifies an Ethereum execution anchor consumed by State.
type HistoryFact struct {
	Slot                      uint64
	BeaconRoot, ExecutionHash common.Hash
}

// CanonicalFacts deduplicates the same anchor used by multiple heights or
// Batches. Conflicting roots at one slot cannot share an authenticated history.
func CanonicalFacts(facts []HistoryFact) ([]HistoryFact, error) {
	if len(facts) == 0 {
		return nil, errors.New("missing starting parent history fact")
	}
	ordered := slices.Clone(facts)
	slices.SortFunc(ordered, func(a, b HistoryFact) int { return cmp.Compare(a.Slot, b.Slot) })
	ordered = slices.Compact(ordered)
	for i, f := range ordered {
		if missing(f.BeaconRoot, f.ExecutionHash) || i > 0 && f.Slot == ordered[i-1].Slot {
			return nil, errors.New("incomplete or conflicting Ethereum history fact")
		}
	}
	return ordered, nil
}

// HistoryFactsDigest binds both networks, fact type 1 (Ethereum anchor), the
// BE64 count and sorted 72-byte tuples (BE64 slot, beacon root, execution hash).
func HistoryFactsDigest(network, genesis common.Hash, facts []HistoryFact) (common.Hash, error) {
	if missing(network, genesis) {
		return common.Hash{}, errors.New("missing history fact network or Ethereum genesis")
	}
	ordered, err := CanonicalFacts(facts)
	if err != nil {
		return common.Hash{}, err
	}
	raw := binary.BigEndian.AppendUint64([]byte{1}, uint64(len(ordered)))
	for _, fact := range ordered {
		raw = binary.BigEndian.AppendUint64(raw, fact.Slot)
		raw = append(raw, fact.BeaconRoot[:]...)
		raw = append(raw, fact.ExecutionHash[:]...)
	}
	return crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_HISTORY_FACTS_V1")), network[:], genesis[:], raw), nil
}
