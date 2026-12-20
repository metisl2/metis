package da

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/metisl2/metis/protocol"
)

const segmentStreamExtentBytes = 4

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
func DecodeProvenReplay(stream []byte, schedule protocol.Schedule) ([]protocol.ReplayRecord, error) {
	records, _, err := decodeProvenReplay(stream, schedule)
	return records, err
}

func decodeProvenReplay(stream []byte, schedule protocol.Schedule) ([]protocol.ReplayRecord, PublicKeyDictionary, error) {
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
	seen := make(map[protocol.Hash]bool)
	var records []protocol.ReplayRecord
	if err := visitSegments(stream[segmentStreamExtentBytes:end], MaxBatchBytes-segmentStreamExtentBytes-len(dictionary), func(raw []byte) error {
		var record protocol.ReplayRecord
		if err := decodeReplayInputs(&record, raw); err != nil {
			return err
		}
		if len(records) > 0 && (record.BuildContext().NetworkInstanceID != records[0].BuildContext().NetworkInstanceID || record.BuildContext().ProtocolVersion != records[0].BuildContext().ProtocolVersion) {
			return errors.New("mixed dictionary source protocol version")
		}
		version, err := schedule.RequireVersion(record.BuildContext().ExecutionTime)
		if err != nil {
			return err
		}
		if version != record.BuildContext().ProtocolVersion {
			return errors.New("record differs from scheduled batch protocol version")
		}
		if err := keys.checkRecord(&record, seen, schedule.Rules(version).Enrollment); err != nil {
			return err
		}
		records = append(records, record)
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if len(seen) != len(keys) {
		return nil, nil, errors.New("unreferenced dictionary entry")
	}
	return records, keys, nil
}

func decodeReplayInputs(r *protocol.ReplayRecord, raw []byte) error {
	if err := protocol.UnmarshalSSZ(r, raw); err != nil {
		return err
	}
	check, err := protocol.MarshalSSZ(r)
	if err != nil || !bytes.Equal(check, raw) {
		return errors.New("noncanonical replay inputs")
	}
	return nil
}
