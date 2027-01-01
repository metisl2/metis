package da

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

const segmentStreamExtentBytes = 4

var errMixedReplayVersions = errors.New("mixed dictionary source protocol version")

func frameProvenSegments(segments []byte, keys PublicKeyDictionary) ([]byte, error) {
	if len(segments) == 0 || len(segments) > MaxBatchBytes-emptyCarrierOverhead {
		return nil, errors.New("invalid Proven Replay segment stream extent")
	}
	size := emptyCarrierOverhead + len(segments)
	for _, k := range keys {
		size += dictionaryEntryHeaderBytes + len(k.PublicKey)
		if size > MaxBatchBytes {
			return nil, errors.New("batch exceeds encoded size limit")
		}
	}
	out := binary.LittleEndian.AppendUint32(make([]byte, 0, size), uint32(len(segments))) // #nosec G115 -- length bounded by MaxBatchBytes.
	return keys.appendTo(append(out, segments...)), nil
}

// DecodeProvenReplay checks framing, canonical SSZ and the key dictionary
// under the approved schedule. State installation requires separate proof.
func DecodeProvenReplay(stream []byte, schedule protocol.Schedule, published common.Hash) ([]ReplayEntry, error) {
	records, _, err := decodeProvenReplay(stream, schedule, published)
	return records, err
}

func decodeProvenReplay(stream []byte, schedule protocol.Schedule, published common.Hash) ([]ReplayEntry, PublicKeyDictionary, error) {
	return recoverStream(stream, schedule, published, nil)
}

func recoverStream(stream []byte, schedule protocol.Schedule, published common.Hash, expected *BatchManifest) ([]ReplayEntry, PublicKeyDictionary, error) {
	if len(stream) <= emptyCarrierOverhead || len(stream) > MaxBatchBytes {
		return nil, nil, errors.New("invalid Proven Replay stream extent")
	}
	extent := int64(binary.LittleEndian.Uint32(stream))
	if extent == 0 || extent > int64(len(stream)-emptyCarrierOverhead) {
		return nil, nil, errors.New("invalid Proven Replay segment extent")
	}
	end := segmentStreamExtentBytes + extent
	dictionary := stream[end:]
	keys, err := decodeDictionary(dictionary)
	if err != nil {
		return nil, nil, err
	}
	batch := replayDecoder{published: published, expected: expected, schedule: schedule, keys: keys, seen: make(map[protocol.Hash]bool)}
	if err := visitCompactSegments(stream[segmentStreamExtentBytes:end], MaxBatchBytes-segmentStreamExtentBytes-len(dictionary), published, batch.push); err != nil {
		return nil, nil, err
	}
	if len(batch.seen) != len(keys) {
		return nil, nil, errors.New("unreferenced dictionary entry")
	}
	if expected != nil {
		if uint64(len(batch.records)) != expected.EndHeight-expected.StartHeight+1 {
			return nil, nil, errors.New("incomplete replay range")
		}
		if err := expected.CheckReplayCommitments(batch.derived); err != nil {
			return nil, nil, err
		}
	}
	return batch.records, keys, nil
}

// This state spans all Segments. Only the coding predecessor resets.
type replayDecoder struct {
	published common.Hash
	expected  *BatchManifest
	schedule  protocol.Schedule
	keys      PublicKeyDictionary
	seen      map[protocol.Hash]bool
	records   []ReplayEntry
	previous  replayLink
	version   protocol.ProtocolVersion
	derived   BatchManifest
}

func (b *replayDecoder) push(raw, anchor []byte, prefix int, first bool) error {
	link := b.previous
	if first {
		link = replayLink{}
	}
	row, err := restoreCompact(raw, prefix, link, b.schedule)
	if err != nil {
		return err
	}
	record, auth := row.ReplayRecord, row.auth
	c := record.BuildContext()
	update, published := record.Publication(b.published)
	if update {
		if err := checkAnchor(c.PublicationPlan, anchor); err != nil {
			return err
		}
	} else if len(anchor) != 0 {
		return errors.New("unexpected INHERIT anchor")
	}
	if first {
		if err := b.previous.check(c); err != nil {
			return err
		}
	}
	if len(b.records) == 0 {
		b.version = c.ProtocolVersion
	} else if c.ProtocolVersion != b.version {
		return errMixedReplayVersions
	}
	if err := b.keys.checkRecord(&record, auth.Reveals(), b.seen, b.schedule.Rules(b.version).Enrollment); err != nil {
		return err
	}
	b.previous, err = nextLink(&record, auth.BlockID())
	if err != nil {
		return err
	}
	if m := b.expected; m != nil {
		if len(b.records) == 0 {
			b.derived = beginReplay(m.NetworkInstanceID, b.version, m.StartHeight, m.EndHeight, m.ParentBlockID, c.ExecutionTime)
		}
		if uint64(len(b.records)) > m.EndHeight-m.StartHeight {
			return errors.New("extra replay record")
		}
		if err := b.derived.fold(&record, m.StartHeight+uint64(len(b.records)), auth); err != nil {
			return err
		}
	} else {
		// Raw NONE frames can point into caller memory. Batch recovery owns
		// its unpacked bytes and can keep the original slice.
		record.OriginalInput = bytes.Clone(record.OriginalInput)
		anchor = bytes.Clone(anchor)
	}
	b.records = append(b.records, ReplayEntry{record, anchor})
	b.published = published
	return nil
}
