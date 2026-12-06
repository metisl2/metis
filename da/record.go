package da

import "encoding/binary"

// A NONE segment with one record has a 22-byte header and a uint32 record length.
const segmentHeaderSize = 22
const singleRecordPrefix = segmentHeaderSize + 4

func appendRecordSegment(stream, raw []byte) []byte {
	length := uint64(len(raw)) + 4
	stream = binary.LittleEndian.AppendUint16(stream, 0)
	stream = binary.LittleEndian.AppendUint32(stream, 1)
	stream = binary.LittleEndian.AppendUint64(stream, length)
	stream = binary.LittleEndian.AppendUint64(stream, length)
	stream = binary.LittleEndian.AppendUint32(stream, uint32(len(raw))) // #nosec G115 -- callers validate with DecodeRecord.
	return append(stream, raw...)
}
