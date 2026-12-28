package da

import (
	"errors"
	"fmt"
	"maps"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

// The Builder targets six Blobs independently of how the Publisher groups transactions.
const (
	targetBatchBlobs  = 6
	maxTailWasteBytes = BlobCapacity / 8
)

type batchStream struct {
	published                common.Hash
	keys                     PublicKeyDictionary
	keyBytes                 int
	steps                    []replayStep
	stream                   []byte
	segment                  segmentEncoder
	total, segmentExpanded   int
	sealedRaw, sealedEncoded int
	previous                 replayLink
	version                  protocol.ProtocolVersion
	startTime, endTime       uint64
}

// Batch endpoints are unknown at admission. Retain the inputs to the two
// folds without retaining the candidate or reparsing the signed history.
type replayStep struct {
	hash protocol.PublicRecordHash
	auth protocol.ReplayObligations
}

type admission struct {
	published common.Hash
	anchor    []byte
	compact   []byte
	expanded  int
	added     PublicKeyDictionary
	keyBytes  int
	next      replayLink
	step      replayStep
	version   protocol.ProtocolVersion
	time      uint64
}

func (batch *batchStream) finish(parent protocol.Head, end uint64) (BatchManifest, error) {
	if batch.segment.count > 0 {
		if err := batch.seal(); err != nil {
			return BatchManifest{}, err
		}
	}
	if len(batch.steps) == 0 || batch.previous.parent.H != end {
		return BatchManifest{}, errors.New("incomplete replay batch")
	}
	m := beginReplay(batch.previous.network, batch.version, parent.H+1, end, parent.BlockID, batch.startTime)
	m.LastBlockID, m.EndExecutionTime = batch.previous.parent.BlockID, batch.endTime
	for _, step := range batch.steps {
		auth, err := step.auth.Append(m.AuthListCommitment)
		if err != nil {
			return BatchManifest{}, err
		}
		m.AuthListCommitment = auth
		m.ReplayCommitment = appendReplayHash(m.ReplayCommitment, step.hash)
	}
	return m, nil
}

func (b *batchStream) admit(h uint64, raw []byte, schedule protocol.Schedule, recorded bool, opening func() (common.Hash, error), anchor func(common.Hash) ([]byte, error)) (*admission, error) {
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		return nil, err
	}
	c := r.BuildContext()
	first := len(b.steps) == 0
	if r.Header.ParentID != b.previous.parent.BlockID || r.Header.Height != h || c.Parent.Time != b.previous.parent.Time || first && c.Parent != b.previous.parent {
		return nil, errors.New("source record does not extend installed history")
	}
	// A scheduled successor can have different compact encoding rules.
	// Check its declaration before applying the current batch's rules.
	if err := checkReplayTime(c, r.Header); err != nil {
		return nil, err
	}
	if schedule.VersionAt(c.ExecutionTime) != c.ProtocolVersion {
		return nil, errors.New("open outside scheduled protocol version")
	}
	if first {
		if _, err = schedule.RequireVersion(c.ExecutionTime); err != nil {
			return nil, err
		}
	} else if r.Header.NetworkInstanceID != b.previous.network {
		return nil, errors.New("source network changed during collection")
	} else if c.ProtocolVersion != b.version {
		return nil, b.checkVersionBoundary(r, c)
	}
	inputs, err := compactSource(r, b.previous)
	if err != nil {
		return nil, err
	}
	if first && opening != nil {
		b.published, err = opening()
		if err != nil {
			return nil, fmt.Errorf("admitting H%d plan %s parent Published opening: %w", h, c.PublicationPlan, err)
		}
	}
	size, anchorBytes, published := replayEntrySize(&inputs, b.published)
	auth, err := inputs.Obligations()
	if err != nil {
		return nil, err
	}
	added, sizeDelta, err := b.keys.additions(r, auth.Reveals(), schedule.Rules(c.ProtocolVersion).Enrollment)
	if err != nil {
		return nil, err
	}
	reserved := emptyCarrierOverhead + b.keyBytes + sizeDelta
	if reserved+b.total+size > MaxBatchBytes {
		return nil, nil
	}
	if full, err := b.prepareSegment(size, recorded); err != nil || full {
		return nil, err
	}
	previous := b.previous.kind
	if b.segment.count == 0 {
		previous = 0
	}
	compact := appendCompact(make([]byte, 0, inputs.SizeSSZ()), &inputs, previous)
	q := b.segment.raw.Len() + segmentRecordExtentBytes + len(compact) + anchorBytes
	if q > MaxSegmentBytes || reserved+len(b.stream)+segmentHeaderSize+q > MaxBatchBytes {
		return nil, errors.New("compact NONE reservation exceeds capacity")
	}
	link, err := nextLink(&inputs, auth.BlockID())
	if err != nil {
		return nil, err
	}
	in := &admission{published: published, compact: compact, expanded: size, added: added, keyBytes: sizeDelta, next: link, step: replayStep{inputs.RecordHash(), auth}, version: c.ProtocolVersion, time: c.ExecutionTime}
	if anchorBytes != 0 {
		in.anchor, err = readAnchor(c.PublicationPlan, anchor)
		if err != nil {
			return nil, fmt.Errorf("admitting H%d plan %s UPDATE preimage: %w", h, c.PublicationPlan, err)
		}
	}
	return in, nil
}

// A boundary can close a valid prefix only when the new declaration is
// committed by a record that extends that prefix.
func (b *batchStream) checkVersionBoundary(r *protocol.Record, c protocol.BuildContext) error {
	if err := b.previous.check(c); err != nil {
		return err
	}
	root, err := r.BodyRoot()
	if err != nil || c.Height != r.Header.Height || root != r.Header.BodyRoot {
		return errors.Join(err, errors.New("inconsistent source version boundary"))
	}
	return nil
}

// Closing a Segment can reveal that the previous record met the soft
// target. A durable prefix must remain in this Batch across resegmentation.
func (b *batchStream) prepareSegment(size int, recorded bool) (bool, error) {
	if b.segment.count == 0 || b.segmentExpanded+size <= MaxSegmentBytes {
		return false, nil
	}
	if err := b.seal(); err != nil {
		return false, err
	}
	return !recorded && b.atSoftTarget(), nil
}

func (b *batchStream) commit(in *admission, compress bool) (bool, error) {
	if err := b.segment.append(in.compact, in.anchor, compress); err != nil {
		return false, err
	}
	if len(in.added) > 0 {
		if b.keys == nil {
			b.keys = make(PublicKeyDictionary)
		}
		maps.Copy(b.keys, in.added)
		b.keyBytes += in.keyBytes
	}
	if len(b.steps) == 0 {
		b.version, b.startTime = in.version, in.time
	}
	b.previous, b.endTime, b.published = in.next, in.time, in.published
	b.steps = append(b.steps, in.step)
	b.total += in.expanded
	b.segmentExpanded += in.expanded
	return b.checkTarget(compress)
}

func (b *batchStream) seal() error {
	stream, err := b.segment.seal(b.stream)
	if err != nil {
		return err
	}
	b.sealedRaw += b.segment.raw.Len()
	b.sealedEncoded += len(stream) - len(b.stream) - segmentHeaderSize
	b.stream = stream
	b.segment = segmentEncoder{}
	b.segmentExpanded = 0
	return nil
}
func (b *batchStream) checkTarget(compress bool) (bool, error) {
	carrierBytes := len(b.stream) + emptyCarrierOverhead + b.keyBytes
	nextBoundary := max(targetBatchBlobs, carrierBytes/BlobCapacity+1) * BlobCapacity
	estimate := b.segment.raw.Len()
	if compress {
		// The single-threaded streaming encoder emits complete Zstd blocks.
		// The signed NORMAL history cold-start sample compresses to about half.
		const blockBytes = 128 << 10
		const frameOverhead = 7    // last block header and content checksum
		const frameHeaderBytes = 6 // streaming magic, descriptor and window byte
		pending := estimate % blockBytes
		emitted := b.segment.compressed.Len()
		ratioRaw, ratioEncoded := b.sealedRaw, b.sealedEncoded
		if emitted == 0 {
			pending = estimate
		} else {
			ratioRaw += estimate - pending
			ratioEncoded += emitted
		}
		if ratioRaw == 0 {
			ratioRaw, ratioEncoded = 2, 1
		}
		overhead := frameOverhead
		if emitted == 0 {
			overhead += frameHeaderBytes
		}
		estimate = min(estimate, emitted+int(int64(pending)*int64(ratioEncoded)/int64(ratioRaw))+overhead)
	}
	if carrierBytes+segmentHeaderSize+estimate < nextBoundary-maxTailWasteBytes {
		return false, nil
	}
	if err := b.seal(); err != nil {
		return false, err
	}
	return b.atSoftTarget(), nil
}

// atSoftTarget considers only sealed Segments and their dictionary.
func (b *batchStream) atSoftTarget() bool {
	sealedBytes := len(b.stream) + emptyCarrierOverhead + b.keyBytes
	tail := sealedBytes % BlobCapacity
	// An overestimate can seal an earlier, well-filled Blob.
	blobs := (sealedBytes + BlobCapacity - 1) / BlobCapacity
	return blobs >= targetBatchBlobs && (tail == 0 || tail >= BlobCapacity-maxTailWasteBytes)
}
