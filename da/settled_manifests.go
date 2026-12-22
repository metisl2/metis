package da

import (
	"encoding/binary"
	"errors"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/protocol"
)

const MaxSettlementBatches = 64

// Every height consumes at least the empty ReplayRecord SSZ plus its extent
// in the uncompressed Batch budget. This also bounds peer-supplied spans.
var maxBatchHeights = func() uint64 {
	size, err := protocol.SizeSSZ(&protocol.ReplayRecord{ResultBody: protocol.ValidatorBuild{}.Body()})
	if err != nil {
		panic(err)
	}
	return uint64((MaxBatchBytes - emptyCarrierOverhead) / (segmentRecordExtentBytes + size))
}()

// batchesTag is BATCHES_TAG of the settlement contract.
var batchesTag = crypto.Keccak256Hash([]byte("METIS_BATCHES_V2"))

// BatchCommitment is the settlement contract's batchCommitment: the hash of
// BATCHES_TAG, the number of the ordered Batch IDs as a 32-byte word, and the
// IDs. The number makes the encoding injective: two lists commit to the same
// value only if they are the same list, and the commitment to one Batch is
// not its ID. There is no commitment to zero Batches.
func BatchCommitment(ids []common.Hash) (common.Hash, bool) {
	if len(ids) == 0 || len(ids) > MaxSettlementBatches {
		return common.Hash{}, false
	}
	data := make([]byte, 0, (2+len(ids))*common.HashLength)
	data = append(data, batchesTag[:]...)
	var count common.Hash
	binary.BigEndian.PutUint64(count[common.HashLength-8:], uint64(len(ids)))
	data = append(data, count[:]...)
	seen := make(map[common.Hash]struct{}, len(ids))
	for _, id := range ids {
		if _, duplicate := seen[id]; duplicate || id == (common.Hash{}) {
			return common.Hash{}, false
		}
		seen[id] = struct{}{}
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
	if len(s) == 0 || len(s) > MaxSettlementBatches {
		return errors.New("invalid settlement Batch list")
	}
	var prev *BatchManifest
	for i := range s {
		m := &s[i]
		if m.DACodecVersion != DevelopmentCodecVersion || m.StartHeight == 0 || m.StartHeight > m.EndHeight ||
			m.EndHeight-m.StartHeight >= maxBatchHeights || !m.ValidExecutionTimes() {
			return errors.New("invalid finalized manifest range")
		}
		if prev != nil && (m.StartHeight != prev.EndHeight+1 || m.ParentBlockID != prev.LastBlockID || m.StartExecutionTime < prev.EndExecutionTime || m.NetworkInstanceID != prev.NetworkInstanceID) {
			return errors.New("settled manifests are not contiguous")
		}
		prev = m
	}
	return nil
}

// ID is the BatchCommitment of the Accepted record: the settlement contract's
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
		return common.Hash{}, errors.New("invalid settlement Batch list")
	}
	return commitment, nil
}

// First and Last panic on an empty list; Check rejects one.
func (s SettledManifests) First() BatchManifest { return s[0] }
func (s SettledManifests) Last() BatchManifest  { return s[len(s)-1] }

// Span is the range the settlement covers as a whole: the start height and
// parent of the first manifest and the end height and last block of the last
// one, including their execution times. Its other fields are zero, and it is the manifest of no Batch. It
// panics on an empty list.
func (s SettledManifests) Span() BatchManifest {
	first, last := s.First(), s.Last()
	return BatchManifest{NetworkInstanceID: first.NetworkInstanceID, StartExecutionTime: first.StartExecutionTime, EndExecutionTime: last.EndExecutionTime, StartHeight: first.StartHeight, ParentBlockID: first.ParentBlockID, EndHeight: last.EndHeight, LastBlockID: last.LastBlockID}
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
	if len(data) == 0 || len(data) > MaxSettlementBatches*ManifestABIBytes || len(data)%ManifestABIBytes != 0 {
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

// SettlementClaims are derived from the ordered, fully verified manifests.
// Only publishDA receives a Manifest. acceptRange receives its ordered IDs,
// this packed range and the folded replay commitment.
type SettlementClaims struct {
	BatchCommitment, ReplayCommitment, RangePublicationCommitment, Range common.Hash
}

var (
	replaysDomain     = crypto.Keccak256Hash([]byte("METIS_REPLAYS_V1"))
	publicationDomain = crypto.Keccak256Hash([]byte("METIS_RANGE_PUBLICATION_V1"))
)

// A single Batch keeps its original replay commitment.
func replayCommitment(replays []common.Hash) common.Hash {
	fold := replays[0]
	for _, next := range replays[1:] {
		fold = crypto.Keccak256Hash(replaysDomain[:], fold[:], next[:])
	}
	return fold
}

// abi.encode(domain, range, uint256[] bitmaps) has a three-word head.
// The array offset is 96, followed by the count and one BE256 per Batch.
func publicationCommitment(span common.Hash, bitmaps []common.Hash) common.Hash {
	data := make([]byte, (4+len(bitmaps))*common.HashLength)
	copy(data, publicationDomain[:])
	copy(data[32:], span[:])
	data[95] = 96
	binary.BigEndian.PutUint64(data[120:128], uint64(len(bitmaps)))
	for i, bitmap := range bitmaps {
		copy(data[128+i*32:], bitmap[:])
	}
	return crypto.Keccak256Hash(data)
}

// Claims derives the required complete publication bitmap from each authenticated
// Blob count. L1 independently commits its actual published bitmaps in the same order.
func (s SettledManifests) Claims(schedule protocol.Schedule) (SettlementClaims, error) {
	var result SettlementClaims
	if err := s.Check(); err != nil {
		return result, err
	}
	first, last := s.First(), s.Last()
	version, err := schedule.RequireVersion(first.StartExecutionTime)
	if err != nil || version != schedule.VersionAt(last.EndExecutionTime) {
		return result, errors.New("settlement spans unsupported execution rules")
	}
	id, err := s.ID()
	if err != nil {
		return result, err
	}
	replays := make([]common.Hash, len(s))
	bitmaps := make([]common.Hash, len(s))
	for i, m := range s {
		mask, ok := m.PublicationMask()
		if !ok {
			return result, errors.New("invalid settlement Blob extent")
		}
		bitmaps[i] = mask
		replays[i] = m.ReplayCommitment
	}
	span := s.Span().Packed().Range
	return SettlementClaims{id, replayCommitment(replays), publicationCommitment(span, bitmaps), span}, nil
}

// PublicationMask is the exact Solidity bitmap for a complete Batch.
func (m BatchManifest) PublicationMask() (common.Hash, bool) {
	count := m.BlobCount()
	if count == 0 {
		return common.Hash{}, false
	}
	all := new(big.Int).Lsh(big.NewInt(1), uint(count))
	return common.BigToHash(all.Sub(all, big.NewInt(1))), true
}
