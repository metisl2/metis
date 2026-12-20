package da

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

// The Builder targets six Blobs independently of how the Publisher groups transactions.
const (
	targetBatchBlobs  = 6
	maxTailWasteBytes = BlobCapacity / 8
)

type CollectionPolicy struct {
	Through  uint64
	MaxWait  time.Duration
	Compress bool
	// ReadInstalled probes a reusable batch tail without waiting for future records.
	// A nil record with no error means the height is unavailable.
	ReadInstalled func(context.Context, uint64) ([]byte, error)
}

type batchStream struct {
	keys                     PublicKeyDictionary
	keyBytes                 int
	records                  [][]byte
	stream                   []byte
	segment                  segmentEncoder
	total                    int
	sealedRaw, sealedEncoded int
	previous, instance       common.Hash
	version                  protocol.ProtocolVersion
	previousTime             uint64
}
type collection struct {
	Parent   protocol.Head
	Target   SettlementTarget
	First    time.Time
	Deadline time.Time
	End      uint64
	Compress bool
}

func recordKey(h uint64) []byte { return binary.BigEndian.AppendUint64([]byte{'r'}, h) }

// Collect receives only jointly installed records. load must honor context cancellation;
// when caught up it may wait for the next commit until the collection deadline.
// through provides an explicit operational sealing boundary.
func (a *Archive) Collect(ctx context.Context, parent protocol.Head, target SettlementTarget, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) (Prepared, error) {
	if policy.Through <= parent.H || policy.MaxWait <= 0 {
		return Prepared{}, errors.New("invalid collection range or duration")
	}
	a.writer.Lock()
	defer a.writer.Unlock()
	if p, ok, err := a.reusable(ctx, parent, taskSlot(parent.H+1, target), math.MaxUint64, schedule, load); err != nil || ok {
		if err == nil && p.Manifest.EndHeight > policy.Through {
			return Prepared{}, fmt.Errorf("frozen batch ends at %d, exceeds requested end height %d", p.Manifest.EndHeight, policy.Through)
		}
		if err == nil {
			err = a.selectPreparedTask(p, target, true)
		}
		return p, err
	}
	active, err := a.resumeCollection(ctx, parent, target, schedule, policy)
	if err != nil {
		return Prepared{}, err
	}
	if active.First.IsZero() && policy.ReadInstalled != nil {
		p, ok, err := a.reusable(ctx, parent, slotKey(parent.H+1), policy.Through, schedule, policy.ReadInstalled)
		if err != nil {
			return Prepared{}, err
		}
		if ok {
			return p, a.selectPreparedTask(p, target, false)
		}
	}
	return a.collectActive(ctx, active, schedule, policy, load)
}

func (a *Archive) resumeCollection(ctx context.Context, parent protocol.Head, target SettlementTarget, schedule protocol.Schedule, policy CollectionPolicy) (collection, error) {
	active := collection{Parent: parent, Target: target, End: parent.H, Compress: policy.Compress}
	previous, err := a.pendingCollection()
	switch {
	case err != nil || previous.First.IsZero():
		return active, err
	case previous.Parent == parent && previous.End <= policy.Through:
		// Durable records and their deadline belong to the same source history.
		previous.Target = target
		return previous, nil
	case previous.Target != target:
		// Freeze the original target's durable prefix before replacing its collection.
		_, err := a.collectActive(ctx, previous, schedule, CollectionPolicy{Through: previous.End}, nil)
		return active, err
	case previous.Parent == parent:
		return collection{}, fmt.Errorf("durable collection ends at %d, exceeds requested end height %d", previous.End, policy.Through)
	default:
		return active, nil
	}
}

func (a *Archive) collectActive(ctx context.Context, active collection, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) (Prepared, error) {
	batch := batchStream{previous: active.Parent.BlockID, previousTime: active.Parent.Time}
	if err := batch.collect(ctx, a, &active, schedule, policy, load); err != nil {
		return Prepared{}, err
	}
	finalizing := time.Now()
	if batch.segment.count > 0 {
		var err error
		batch.stream, err = batch.segment.seal(batch.stream)
		if err != nil {
			return Prepared{}, err
		}
	}
	m, err := replayManifest(batch.records, schedule)
	if err != nil {
		return Prepared{}, err
	}
	m, blobs, hashes, err := packManifest(m, batch.stream, batch.keys)
	if err != nil {
		return Prepared{}, err
	}
	return a.freeze(ctx, active, finalizing, m, blobs, hashes, schedule)
}

// Check even a selection reached after a gap against the source's current tail.
func (a *Archive) reusable(ctx context.Context, parent protocol.Head, slot []byte, through uint64, schedule protocol.Schedule, load func(context.Context, uint64) ([]byte, error)) (Prepared, bool, error) {
	p, ok, err := a.selected(parent, slot)
	if err != nil || !ok || p.Manifest.EndHeight > through {
		return p, false, err
	}
	raw, err := load(ctx, p.Manifest.EndHeight)
	if err != nil || raw == nil {
		return p, false, err
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		return p, false, err
	}
	root, err := protocol.HashTreeRoot(&r.Header)
	if err != nil {
		return p, false, err
	}
	if common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root))) != p.Manifest.LastBlockID {
		return p, false, nil
	}
	err = a.verifyFrozen(p, schedule)
	if errors.Is(err, errUnusableArtifact) {
		return p, false, nil
	}
	return p, true, err
}

func (a *Archive) pendingCollection() (collection, error) {
	var pending collection
	ok, err := a.db.Has([]byte(activeKey))
	if err != nil || !ok {
		return pending, err
	}
	raw, err := a.db.Get([]byte(activeKey))
	if err == nil {
		err = json.Unmarshal(raw, &pending)
	}
	return pending, err
}

// SealExpiredCollection seals expired durable input locally. An outstanding deadline
// bounds source and settlement checks before the collector can accept new input.
func (a *Archive) SealExpiredCollection(ctx context.Context, schedule protocol.Schedule) (time.Time, protocol.Head, error) {
	a.writer.Lock()
	defer a.writer.Unlock()
	pending, err := a.pendingCollection()
	if err != nil || pending.First.IsZero() {
		return time.Time{}, protocol.Head{}, err
	}
	now := time.Now()
	if !now.Before(pending.First) && now.Before(pending.Deadline) {
		return pending.Deadline, pending.Parent, nil
	}
	// Through is the last durably accepted record; collection never calls a loader.
	_, err = a.collectActive(ctx, pending, schedule, CollectionPolicy{Through: pending.End}, nil)
	return time.Time{}, protocol.Head{}, err
}

func (active collection) read(ctx context.Context, a *Archive, h uint64, load func(context.Context, uint64) ([]byte, error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var raw []byte
	var err error
	if h <= active.End {
		raw, err = a.db.Get(recordKey(h))
	} else {
		request := ctx
		cancel := func() {}
		if !active.First.IsZero() {
			now := time.Now()
			if !now.Before(active.Deadline) || now.Before(active.First) {
				return nil, nil
			}
			request, cancel = context.WithDeadline(ctx, active.Deadline)
		}
		raw, err = load(request, h)
		expired := errors.Is(request.Err(), context.DeadlineExceeded)
		cancel()
		if expired && ctx.Err() == nil && (err == nil || errors.Is(err, context.DeadlineExceeded)) {
			return nil, nil
		}
	}
	return raw, err
}
func (active *collection) accept(a *Archive, h uint64, raw []byte, wait time.Duration) error {
	if active.First.IsZero() {
		active.First = time.Now()
		active.Deadline = active.First.Add(wait)
	}
	active.End = h
	b, err := json.Marshal(active)
	if err != nil {
		return err
	}
	tx := a.db.NewBatch()
	defer tx.Close()
	if err = tx.Put(recordKey(h), raw); err != nil {
		return err
	}
	if err = tx.Put([]byte(activeKey), b); err != nil {
		return err
	}
	if err = tx.Write(); err != nil {
		return err
	}
	if err = a.db.SyncKeyValue(); err != nil {
		return err
	}
	return nil
}

func (b *batchStream) admit(h uint64, raw []byte, schedule protocol.Schedule, recorded bool) ([]byte, error) {
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		return nil, err
	}
	if r.Header.ParentID != b.previous || r.Header.Height != h || r.BuildContext().Parent.Time != b.previousTime {
		return nil, errors.New("source record does not extend installed history")
	}
	inputs, err := r.ReplayInputs()
	if err != nil {
		return nil, err
	}
	if err := validateReplayContext(&inputs); err != nil {
		return nil, err
	}
	if schedule.VersionAt(r.BuildContext().ExecutionTime) != r.BuildContext().ProtocolVersion {
		return nil, errors.New("open outside scheduled protocol version")
	}
	if len(b.records) == 0 {
		b.instance = r.Header.NetworkInstanceID
		b.version, err = schedule.RequireVersion(r.BuildContext().ExecutionTime)
		if err != nil {
			return nil, err
		}
	}
	if r.Header.NetworkInstanceID != b.instance {
		return nil, errors.New("source network changed during collection")
	}
	if r.BuildContext().ProtocolVersion != b.version {
		return nil, nil
	}
	encoded, err := protocol.MarshalSSZ(&inputs)
	if err != nil {
		return nil, err
	}
	size := len(encoded) + segmentRecordExtentBytes
	added, sizeDelta, err := b.keys.additions(r, &inputs, schedule.Rules(b.version).Enrollment)
	if err != nil {
		return nil, err
	}
	reserved := emptyCarrierOverhead + b.keyBytes + sizeDelta
	if reserved+b.total+size > MaxBatchBytes {
		return nil, nil
	}
	if b.segment.count > 0 && (b.segment.raw.Len()+size > MaxSegmentBytes || reserved+len(b.stream)+segmentHeaderSize+b.segment.raw.Len()+size > MaxBatchBytes) {
		if err := b.seal(); err != nil {
			return nil, err
		}
		// Closing a Segment can reveal that the previous Record met the
		// target. Leave the new Record for the next Batch unless it is durable.
		if !recorded && b.atSoftTarget() {
			return nil, nil
		}
	}
	if reserved+len(b.stream)+segmentHeaderSize+b.segment.raw.Len()+size > MaxBatchBytes {
		return nil, nil
	}
	root, err := protocol.HashTreeRoot(&r.Header)
	if err != nil {
		return nil, err
	}
	if len(added) > 0 {
		if b.keys == nil {
			b.keys = make(PublicKeyDictionary)
		}
		maps.Copy(b.keys, added)
		b.keyBytes += sizeDelta
	}
	b.previousTime = r.Header.Time
	b.previous = common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root)))
	return encoded, nil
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
	return nil
}
func (b *batchStream) append(raw []byte, compress bool) (bool, error) {
	size := len(raw) + segmentRecordExtentBytes
	if err := b.segment.append(raw, compress); err != nil {
		return false, err
	}
	b.total += size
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

func (batch *batchStream) collect(ctx context.Context, a *Archive, active *collection, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) error {
	for h := active.Parent.H + 1; ; h++ {
		recorded := h <= active.End
		raw, err := active.read(ctx, a, h, load)
		if raw == nil && err == nil {
			break
		}
		if err != nil {
			return err
		}
		encoded, err := batch.admit(h, raw, schedule, recorded)
		if err != nil {
			return err
		}
		if encoded == nil {
			if recorded {
				return errors.New("durable collection conflicts with current schedule or capacity")
			}
			if len(batch.records) == 0 {
				return errors.New("first replay record exceeds batch capacity")
			}
			break
		}
		full, err := batch.append(encoded, active.Compress)
		batch.records = append(batch.records, raw)
		if err != nil {
			return err
		}
		if !recorded {
			err = active.accept(a, h, raw, policy.MaxWait)
		}
		if err != nil {
			return err
		}
		// A different segment layout on restart can hit the soft target
		// earlier. Always include the complete durable prefix before freezing.
		if h >= active.End && (full || h >= policy.Through) {
			break
		}
	}
	return nil
}
