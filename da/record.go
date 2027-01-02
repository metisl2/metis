package da

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
)

// A NONE segment with one record has a 22-byte header and a uint32 record length.
const segmentHeaderSize = 22
const singleRecordPrefix = segmentHeaderSize + segmentRecordExtentBytes

// A Validator NORMAL needs a canonical CandidateInput even with empty lists.
// NO_REVEAL needs no candidate but carries the larger auction prefix. Both
// can inherit Published without adding an Anchor or a dictionary entry.
var minExpandedEntryBytes = func() int {
	size, err := protocol.SizeSSZ(&protocol.CandidateInput{})
	if err != nil {
		panic(err)
	}
	return segmentRecordExtentBytes + min(validatorOffset+size, auctionOffset)
}()

// ReplayEntry keeps the UPDATE preimage outside the canonical SSZ record.
// INHERIT entries have no Anchor bytes.
type ReplayEntry struct {
	protocol.ReplayRecord
	Anchor []byte
}

// CheckUpdates checks each decoded Anchor under the installed network and
// execution schedule. This does not authenticate its Ethereum history.
func CheckUpdates(image *genesis.Image, parent protocol.SourcePublication, entries []ReplayEntry) (uint64, error) {
	for i := range entries {
		r := &entries[i]
		c := r.BuildContext()
		update, next := r.Publication(parent.AnchorRoot)
		if !update {
			continue
		}
		a, err := image.PublishedAnchor(r.Anchor, c.PublicationPlan)
		if err != nil {
			return c.Height, err
		}
		if a.BeaconSlot <= parent.BeaconSlot || a.Number <= parent.ExecutionNumber ||
			a.AuthenticationVersion != common.Hash(image.Schedule.Rules(c.ProtocolVersion).AuthenticationVersion) {
			return c.Height, fmt.Errorf("UPDATE %s does not advance Published under the scheduled authentication rules", c.PublicationPlan)
		}
		if next != parent.AnchorRoot {
			parent.AnchorRoot, parent.BeaconSlot, parent.ExecutionNumber = next, a.BeaconSlot, a.Number
		}
	}
	return 0, nil
}

func canonicalRecords(entries []ReplayEntry) []protocol.ReplayRecord {
	if entries == nil {
		return nil
	}
	out := make([]protocol.ReplayRecord, len(entries))
	for i := range entries {
		out[i] = entries[i].ReplayRecord
	}
	return out
}

// The entry length prefix excludes the conditional suffix. The expanded
// budget reserves both before an UPDATE preimage is requested.
func replayEntrySize(r *protocol.ReplayRecord, published common.Hash) (expanded, anchorBytes int, next common.Hash) {
	update, next := r.Publication(published)
	if update {
		anchorBytes = genesis.AnchorSSZBytes
	}
	return segmentRecordExtentBytes + r.SizeSSZ() + anchorBytes, anchorBytes, next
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
		return nil, errors.New("missing UPDATE preimage")
	}
	if err := checkAnchor(plan, raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func appendRecordSegment(stream []byte, r *protocol.ReplayRecord, anchor []byte) []byte {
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
