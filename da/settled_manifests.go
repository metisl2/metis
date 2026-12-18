package da

import (
	"encoding/binary"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// batchesTag is BATCHES_TAG of the settlement contract.
var batchesTag = crypto.Keccak256Hash([]byte("METIS_BATCHES_V2"))

// BatchCommitment is the settlement contract's batchCommitment: the hash of
// BATCHES_TAG, the number of the ordered Batch IDs as a 32-byte word, and the
// IDs. The number makes the encoding injective: two lists commit to the same
// value only if they are the same list, and the commitment to one Batch is
// not its ID. There is no commitment to zero Batches.
func BatchCommitment(ids []common.Hash) (common.Hash, bool) {
	if len(ids) == 0 {
		return common.Hash{}, false
	}
	data := make([]byte, 0, (2+len(ids))*common.HashLength)
	data = append(data, batchesTag[:]...)
	var count common.Hash
	binary.BigEndian.PutUint64(count[common.HashLength-8:], uint64(len(ids)))
	data = append(data, count[:]...)
	for _, id := range ids {
		data = append(data, id[:]...)
	}
	return crypto.Keccak256Hash(data), true
}

// SettledManifests are the manifests of the Batches one settlement accepted,
// in height order. L1 authenticates them together: the Accepted record carries
// their commitment and the endpoint of the last one, and nothing about the
// endpoints between them.
type SettledManifests []BatchManifest

// Check requires at least one manifest and that each continues the one before.
func (s SettledManifests) Check() error {
	if len(s) == 0 {
		return errors.New("settlement without a Batch manifest")
	}
	var prev *BatchManifest
	for i := range s {
		m := &s[i]
		if m.StartHeight == 0 || m.StartHeight > m.EndHeight || m.DACodecVersion != DevelopmentCodecVersion {
			return errors.New("invalid finalized manifest range")
		}
		if prev != nil && (m.StartHeight != prev.EndHeight+1 || m.ParentBlockID != prev.LastBlockID || m.NetworkInstanceID != prev.NetworkInstanceID) {
			return errors.New("settled manifests are not contiguous")
		}
		prev = m
	}
	return nil
}

// ID is the BatchID of the Accepted record: the settlement contract's
// commitment to the ordered IDs of the manifests. It is the ID of none of
// them, also when there is one.
func (s SettledManifests) ID() (common.Hash, error) {
	ids := make([]common.Hash, len(s))
	for i, m := range s {
		id, err := m.ID()
		if err != nil {
			return common.Hash{}, err
		}
		ids[i] = id
	}
	commitment, ok := BatchCommitment(ids)
	if !ok {
		return common.Hash{}, errors.New("settlement without a Batch manifest")
	}
	return commitment, nil
}

// First and Last panic on an empty list; Check rejects one.
func (s SettledManifests) First() BatchManifest { return s[0] }
func (s SettledManifests) Last() BatchManifest  { return s[len(s)-1] }

// Span is the range the settlement covers as a whole: the start height and
// parent of the first manifest and the end height and last block of the last
// one. Its other fields are zero, and it is the manifest of no Batch. It
// panics on an empty list.
func (s SettledManifests) Span() BatchManifest {
	first, last := s.First(), s.Last()
	return BatchManifest{StartHeight: first.StartHeight, ParentBlockID: first.ParentBlockID, EndHeight: last.EndHeight, LastBlockID: last.LastBlockID}
}

func (s SettledManifests) Equal(other SettledManifests) bool { return slices.Equal(s, other) }

// ABIEncode concatenates the ABI manifests in order.
func (s SettledManifests) ABIEncode() ([]byte, error) {
	out := make([]byte, 0, len(s)*ManifestABIBytes)
	for _, m := range s {
		raw, err := m.ABIEncode()
		if err != nil {
			return nil, err
		}
		out = append(out, raw...)
	}
	return out, nil
}

// DecodeSettledManifests opens ABIEncode's output and checks the list.
func DecodeSettledManifests(data []byte) (SettledManifests, error) {
	if len(data) == 0 || len(data)%ManifestABIBytes != 0 {
		return nil, errors.New("invalid ABI batch manifest length")
	}
	s := make(SettledManifests, 0, len(data)/ManifestABIBytes)
	for ; len(data) > 0; data = data[ManifestABIBytes:] {
		m, err := DecodeManifest(data[:ManifestABIBytes])
		if err != nil {
			return nil, err
		}
		s = append(s, m)
	}
	return s, s.Check()
}
