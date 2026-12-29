package da

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
)

// A NONE segment with one record has a 22-byte header and a uint32 record length.
const segmentHeaderSize = 22
const singleRecordPrefix = segmentHeaderSize + segmentRecordExtentBytes

// ReplayEntry keeps the UPDATE preimage outside the canonical SSZ record.
// INHERIT entries have no Anchor bytes.
type ReplayEntry struct {
	protocol.PublicReplay
	Anchor []byte
}

func canonicalRecords(entries []ReplayEntry) []protocol.PublicReplay {
	if entries == nil {
		return nil
	}
	out := make([]protocol.PublicReplay, len(entries))
	for i := range entries {
		out[i] = entries[i].PublicReplay
	}
	return out
}

// The entry length prefix excludes the conditional suffix. The expanded
// budget reserves both before an UPDATE preimage is requested.
func replayEntrySize(r *protocol.PublicReplay, published common.Hash) (expanded, anchorBytes int, next common.Hash) {
	update, next := r.Publication(published)
	if update {
		anchorBytes = genesis.AnchorSSZBytes
	}
	return segmentRecordExtentBytes + r.ExpandedSize() + anchorBytes, anchorBytes, next
}

func checkAnchor(plan common.Hash, raw []byte) error {
	if len(raw) != genesis.AnchorSSZBytes {
		return errors.New("invalid UPDATE anchor length")
	}
	_, err := genesis.OpenPublishedAnchor(raw, plan)
	return err
}

func readAnchor(plan common.Hash, read func(common.Hash) ([]byte, error)) ([]byte, error) {
	if read == nil {
		return nil, errors.New("missing UPDATE anchor source")
	}
	raw, err := read(plan)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, errors.New("missing committed input, restore it or use an Archive")
	}
	if err := checkAnchor(plan, raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func appendRecordSegment(stream []byte, r *protocol.PublicReplay, anchor []byte) []byte {
	start := len(stream)
	stream = append(stream, make([]byte, singleRecordPrefix)...)
	stream = appendCompact(stream, r, 0)
	compactLength := len(stream) - start - singleRecordPrefix
	stream = append(stream, anchor...)
	segment := stream[start:]
	length := uint64(len(segment[segmentHeaderSize:]))
	binary.LittleEndian.PutUint32(segment[2:], 1)
	binary.LittleEndian.PutUint64(segment[6:], length)
	binary.LittleEndian.PutUint64(segment[14:], length)
	binary.LittleEndian.PutUint32(segment[segmentHeaderSize:], uint32(compactLength)) // #nosec G115 -- bounded compact record.
	return stream
}
