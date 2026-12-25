package da

import (
	"encoding/binary"

	"github.com/metisl2/metis/protocol"
)

// A NONE segment with one record has a 22-byte header and a uint32 record length.
const segmentHeaderSize = 22
const singleRecordPrefix = segmentHeaderSize + segmentRecordExtentBytes

func appendRecordSegment(stream []byte, r *protocol.ReplayRecord) []byte {
	start := len(stream)
	stream = append(stream, make([]byte, singleRecordPrefix)...)
	stream = appendCompact(stream, r, 0)
	segment := stream[start:]
	length := uint64(len(segment[segmentHeaderSize:]))
	binary.LittleEndian.PutUint32(segment[2:], 1)
	binary.LittleEndian.PutUint64(segment[6:], length)
	binary.LittleEndian.PutUint64(segment[14:], length)
	binary.LittleEndian.PutUint32(segment[segmentHeaderSize:], uint32(length-segmentRecordExtentBytes)) // #nosec G115 -- bounded compact record.
	return stream
}
