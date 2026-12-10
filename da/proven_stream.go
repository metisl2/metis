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

// DecodeProvenReplay checks strict framing and canonical SSZ. Decoding does
// not confer authorization to install any state.
func DecodeProvenReplay(stream []byte) ([]protocol.ReplayRecord, error) {
	records, _, err := decodeProvenReplay(stream)
	return records, err
}

func decodeProvenReplay(stream []byte) ([]protocol.ReplayRecord, PublicKeyDictionary, error) {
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
		if len(records) > 0 && (record.Open.Instance != records[0].Open.Instance || record.Open.ProtocolProfile != records[0].Open.ProtocolProfile || record.Open.ExecutionProfile != records[0].Open.ExecutionProfile) {
			return errors.New("mixed dictionary source profile")
		}
		if err := keys.checkRecord(&record, seen); err != nil {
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
