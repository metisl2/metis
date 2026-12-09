package da

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/metisl2/metis/protocol"
)

const segmentStreamExtentBytes = 4

func frameProvenSegments(segments []byte) ([]byte, error) {
	if len(segments) == 0 || len(segments) > MaxBatchBytes-segmentStreamExtentBytes {
		return nil, errors.New("invalid Proven Replay segment stream extent")
	}
	return append(binary.LittleEndian.AppendUint32(nil, uint32(len(segments))), segments...), nil // #nosec G115 -- bounded by MaxBatchBytes.
}

// DecodeProvenReplay checks strict framing and canonical SSZ. Decoding does
// not confer authorization to install any state.
func DecodeProvenReplay(stream []byte) ([]protocol.ReplayRecord, error) {
	if len(stream) <= segmentStreamExtentBytes || len(stream) > MaxBatchBytes ||
		binary.LittleEndian.Uint32(stream) != uint32(len(stream)-segmentStreamExtentBytes) { // #nosec G115 -- the earlier guards bound the extent.
		return nil, errors.New("invalid Proven Replay stream extent")
	}
	var records []protocol.ReplayRecord
	if err := visitSegments(stream[segmentStreamExtentBytes:], MaxBatchBytes-segmentStreamExtentBytes, func(raw []byte) error {
		var record protocol.ReplayRecord
		if err := decodeReplayInputs(&record, raw); err != nil {
			return err
		}
		records = append(records, record)
		return nil
	}); err != nil {
		return nil, err
	}
	return records, nil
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
