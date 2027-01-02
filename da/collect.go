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

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
)

// Builder defaults are independent of the Publisher's transaction groups.
const (
	DefaultTargetBatchBlobs       = 6
	DefaultMinLastBlobFillPercent = 87.5
)

// BatchTarget is a local packing preference. The zero value preserves the
// original packing of archives that store only the compression byte.
// Keep the byte threshold integral for estimation, exact cuts and repair.
type BatchTarget struct {
	Blobs            int
	MinLastBlobBytes int
}

func NewBatchTarget(blobs int, minLastBlobFillPercent float64) (BatchTarget, error) {
	if blobs < 1 || blobs > MaxBatchBlobs {
		return BatchTarget{}, fmt.Errorf("TargetBatchBlobs must be between 1 and %d", MaxBatchBlobs)
	}
	if math.IsNaN(minLastBlobFillPercent) || minLastBlobFillPercent < 0 || minLastBlobFillPercent > 100 {
		return BatchTarget{}, errors.New("MinLastBlobFillPercent must be between 0 and 100")
	}
	return targetForFill(blobs, minLastBlobFillPercent), nil
}

func targetForFill(blobs int, percent float64) BatchTarget {
	// Even a zero fill requirement must occupy the requested Blob.
	minBytes := max(1, int(math.Ceil(BlobCapacity*percent/100)))
	return BatchTarget{Blobs: blobs, MinLastBlobBytes: minBytes}
}

func (t BatchTarget) valid() bool {
	return t == (BatchTarget{}) || t.Blobs >= 1 && t.Blobs <= MaxBatchBlobs &&
		t.MinLastBlobBytes >= 1 && t.MinLastBlobBytes <= BlobCapacity
}

func (t BatchTarget) effective() BatchTarget {
	if t == (BatchTarget{}) {
		// Changing the CLI defaults must never change repair of a frozen Batch.
		return targetForFill(6, 87.5)
	}
	return t
}

// Both settings affect Segment boundaries and therefore the frozen bytes.
type batchEncoding struct {
	Compress    bool
	BatchTarget BatchTarget
}

type CollectionPolicy struct {
	// Opening authenticates the Published root at the selected Batch boundary.
	Opening func(context.Context, protocol.Head) (genesis.PublishedOpening, error)
	// Anchor supplies the installed UPDATE preimage. nil, nil means unavailable.
	Anchor  func(context.Context, uint64, common.Hash) ([]byte, error)
	Through uint64
	// ClosedRange uses ReadInstalled exclusively. Set it only after
	// verifying Through is installed on a closed node.
	ClosedRange bool
	// MaxWait is measured from first admission. Zero disables time-based sealing.
	MaxWait     time.Duration
	Compress    bool
	BatchTarget BatchTarget
	// Recheck capacity after the opening and UPDATE reads, immediately
	// before admission. Replaying the durable prefix needs no new space.
	CheckCapacity func(ctx context.Context, first bool) error
	// ReadInstalled probes a reusable batch tail without waiting for future records.
	// A nil record with no error means the height is unavailable.
	ReadInstalled func(context.Context, uint64) ([]byte, error)
}

type batchStream struct {
	target                   BatchTarget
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
	hash common.Hash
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
type collection struct {
	batchEncoding
	Opening  genesis.PublishedOpening
	Parent   protocol.Head
	Target   SettlementTarget
	First    time.Time
	Deadline time.Time
	End      uint64
	// The last durable admission identifies the source even without a deadline.
	Online bool
	// Set only when sealing locally without a fresh source probe.
	keepSelection bool
}

func recordKey(h uint64) []byte { return binary.BigEndian.AppendUint64([]byte{'r'}, h) }

func (policy CollectionPolicy) validate(parent protocol.Head) error {
	if policy.Through <= parent.H || policy.MaxWait < 0 {
		return errors.New("invalid collection range or duration")
	}
	if policy.ClosedRange && (policy.ReadInstalled == nil || policy.Through == math.MaxUint64) {
		return errors.New("closed collection requires a finite installed range")
	}
	if !policy.BatchTarget.valid() {
		return errors.New("invalid batch target")
	}
	return nil
}

// Collect receives only jointly installed records. load must honor context cancellation;
// when caught up it may wait for the next commit until cancellation or an optional deadline.
// through provides an explicit operational sealing boundary.
func (a *Archive) Collect(ctx context.Context, parent protocol.Head, target SettlementTarget, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) (Prepared, error) {
	if err := policy.validate(parent); err != nil {
		return Prepared{}, err
	}
	if policy.ClosedRange {
		load = policy.ReadInstalled
	}
	a.writer.Lock()
	defer a.writer.Unlock()
	if a.handoffErr != nil {
		return Prepared{}, a.handoffErr
	}
	active, err := a.resumeCollection(ctx, parent, target, schedule, policy)
	if err != nil {
		return Prepared{}, err
	}
	if !active.First.IsZero() {
		if active.untimedOffline() && !policy.ClosedRange {
			// A closed-range build was interrupted. Finish its durable
			// prefix before allowing a read that can wait for new input.
			policy.Through = active.End
		}
		return a.collectActive(ctx, active, schedule, policy, load)
	}
	if p, ok, err := a.reusable(ctx, parent, taskSlot(parent.H+1, target), math.MaxUint64, schedule, policy, load); err != nil || ok {
		if err != nil {
			return p, err
		}
		return a.reuseSelected(p, target, policy.Through)
	}
	if policy.ReadInstalled != nil {
		p, ok, err := a.reusable(ctx, parent, slotKey(parent.H+1), policy.Through, schedule, policy, policy.ReadInstalled)
		switch {
		case a.handoffErr != nil:
			// Repair wrote to the archive. Only writable reopen can resume work.
			return Prepared{}, a.handoffErr
		case errors.Is(err, errUnusableArtifact), errors.Is(err, ErrPreparedInputReleased):
			// Another target's unusable batch cannot block a new collection.
		case err != nil:
			return Prepared{}, err
		case ok:
			return p, a.selectPreparedTask(p, target, false)
		}
	}
	return a.collectActive(ctx, active, schedule, policy, load)
}

// Returning an existing task for publication renews this target's custody.
func (a *Archive) reuseSelected(p Prepared, target SettlementTarget, through uint64) (Prepared, error) {
	if p.Manifest.EndHeight > through {
		return Prepared{}, fmt.Errorf("frozen batch ends at %d, exceeds requested end height %d", p.Manifest.EndHeight, through)
	}
	return p, a.selectPreparedTask(p, target, true)
}

func (a *Archive) resumeCollection(ctx context.Context, parent protocol.Head, target SettlementTarget, schedule protocol.Schedule, policy CollectionPolicy) (collection, error) {
	active := collection{
		Parent: parent, Target: target, End: parent.H,
		Compress: policy.Compress, BatchTarget: policy.BatchTarget,
	}
	previous, err := a.pendingCollection()
	if err != nil || previous.First.IsZero() {
		return active, err
	}
	if previous.Parent == parent && previous.End <= policy.Through {
		// Resume with the original deadline unless a frozen task at this
		// boundary needs a source check before it can be replaced.
		if _, selected, err := a.selected(parent, taskSlot(parent.H+1, target)); err != nil {
			return collection{}, err
		} else if !selected {
			previous.Target = target
			return previous, nil
		}
	} else if previous.Parent == parent && previous.Target == target {
		return collection{}, fmt.Errorf("durable collection ends at %d, exceeds requested end height %d", previous.End, policy.Through)
	}
	// Even a frozen tail probe can block past the displaced prefix's deadline.
	return active, a.sealPending(ctx, previous, schedule)
}

// Seal from durable records alone. An interrupted replacement retains its
// witness but cannot displace an existing selection without a live tail check.
func (a *Archive) sealPending(ctx context.Context, pending collection, schedule protocol.Schedule) error {
	selected, err := a.db.Has(taskSlot(pending.Parent.H+1, pending.Target))
	if err != nil {
		return err
	}
	pending.keepSelection = selected
	_, err = a.collectActive(ctx, pending, schedule, CollectionPolicy{Through: pending.End}, nil)
	return err
}

func (a *Archive) collectActive(ctx context.Context, active collection, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) (Prepared, error) {
	batch := batchStream{previous: replayLink{parent: active.Parent}, target: active.BatchTarget}
	if err := batch.collect(ctx, a, &active, schedule, policy, load); err != nil {
		return Prepared{}, err
	}
	finalizing := time.Now()
	m, err := batch.finish(active.Parent, active.End)
	if err != nil {
		return Prepared{}, err
	}
	m, blobs, hashes, err := packManifest(m, batch.stream, batch.keys)
	if err != nil {
		return Prepared{}, err
	}
	return a.freeze(ctx, active, finalizing, m, blobs, hashes, schedule)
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

// Check even a selection reached after a gap against the source's current tail.
func (a *Archive) reusable(ctx context.Context, parent protocol.Head, slot []byte, through uint64, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) (Prepared, bool, error) {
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
		err = a.repair(ctx, p, schedule, policy, load)
		if errors.Is(err, errUnusableArtifact) {
			err = fmt.Errorf("cannot repair selected batch %s H%d-H%d: %w. Restore the original pinned inputs",
				p.ID, p.Manifest.StartHeight, p.Manifest.EndHeight, err)
		}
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
	if err == nil && !pending.BatchTarget.valid() {
		return collection{}, errors.New("invalid pending batch target")
	}
	return pending, err
}

// CollectionStatus exposes only local timing and heights, never the pending
// Record, its opening or a publication candidate.
type CollectionStatus struct {
	StartHeight, EndHeight uint64
	CollectionStartedAt    time.Time
	Deadline               time.Time `json:",omitzero"`
}

// ActiveCollection can be read while the writer waits for another Record.
func (a *Archive) ActiveCollection() (*CollectionStatus, error) {
	a.handoff.RLock()
	defer a.handoff.RUnlock()
	if a.handoffErr != nil {
		return nil, a.handoffErr
	}
	p, err := a.pendingCollection()
	if err != nil || p.First.IsZero() {
		return nil, err
	}
	return &CollectionStatus{
		StartHeight: p.Parent.H + 1, EndHeight: p.End,
		CollectionStartedAt: p.First.UTC(), Deadline: p.Deadline.UTC(),
	}, nil
}

func (active collection) untimedOffline() bool {
	return !active.Online && active.Deadline.IsZero()
}

// SealExpiredCollection runs before online probes. A nonzero parent
// identifies an open collection even when its deadline is zero.
func (a *Archive) SealExpiredCollection(ctx context.Context, schedule protocol.Schedule) (time.Time, protocol.Head, error) {
	a.writer.Lock()
	defer a.writer.Unlock()
	if a.handoffErr != nil {
		return time.Time{}, protocol.Head{}, a.handoffErr
	}
	pending, err := a.pendingCollection()
	if err != nil || pending.First.IsZero() {
		return time.Time{}, protocol.Head{}, err
	}
	if !pending.untimedOffline() && !pending.expired() {
		return pending.Deadline, pending.Parent, nil
	}
	return time.Time{}, protocol.Head{}, a.sealPending(ctx, pending, schedule)
}

func (active collection) expired() bool {
	now := time.Now()
	return !active.Deadline.IsZero() && (now.Before(active.First) || !now.Before(active.Deadline))
}

// Resolve the batch boundary and conditional preimage from the durable
// collection first. A nil admission without an error seals the existing prefix.
func (active *collection) prepare(ctx context.Context, a *Archive, batch *batchStream, h uint64, raw []byte, schedule protocol.Schedule, policy CollectionPolicy) (*admission, error) {
	recorded := h <= active.End
	first := len(batch.steps) == 0
	open := func(network common.Hash) (common.Hash, error) {
		if !recorded {
			if policy.Opening == nil {
				return common.Hash{}, errors.New("missing Published opening source")
			}
			opening, err := policy.Opening(ctx, active.Parent)
			if err != nil {
				return common.Hash{}, err
			}
			active.Opening = opening
		}
		return active.Opening.ParentPublishedAnchorRoot, active.Opening.Verify(network, active.Parent.ConsensusRoot)
	}
	encoded, err := batch.admit(h, raw, schedule, recorded, open, func(plan common.Hash) ([]byte, error) {
		if recorded {
			return a.db.Get(append(recordKey(h), 'a'))
		}
		if policy.Anchor == nil {
			return nil, errors.New("missing UPDATE anchor source")
		}
		return policy.Anchor(ctx, h, plan)
	})
	if err != nil {
		return nil, err
	}
	if encoded == nil {
		if recorded {
			return nil, errors.New("durable collection conflicts with current schedule or capacity")
		}
		if first {
			return nil, errors.New("first replay record exceeds batch capacity")
		}
		return nil, nil
	}
	return encoded, nil
}

// A single deadline bounds the signed read and required UPDATE.
// Only the collection timer can turn a timeout into a local seal.
func (active *collection) next(ctx context.Context, a *Archive, batch *batchStream, h uint64, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) ([]byte, *admission, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	request := ctx
	var raw []byte
	var err error
	if h <= active.End {
		raw, err = a.db.Get(recordKey(h))
	} else {
		if !active.Deadline.IsZero() {
			if active.expired() {
				return nil, nil, nil
			}
			var cancel context.CancelFunc
			request, cancel = context.WithDeadline(ctx, active.Deadline)
			defer cancel()
		}
		raw, err = load(request, h)
		if err == nil && ctx.Err() == nil && active.expired() {
			return nil, nil, nil
		}
	}
	var encoded *admission
	if raw != nil && err == nil {
		encoded, err = active.prepare(request, a, batch, h, raw, schedule, policy)
	}
	if err == nil && encoded != nil && h > active.End && policy.CheckCapacity != nil {
		err = policy.CheckCapacity(request, active.First.IsZero())
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, nil, cause
	}
	if errors.Is(request.Err(), context.DeadlineExceeded) && ctx.Err() == nil && (err == nil || errors.Is(err, context.DeadlineExceeded)) {
		return nil, nil, nil
	}
	return raw, encoded, err
}

func (active *collection) accept(a *Archive, h uint64, raw, anchor []byte, wait time.Duration) error {
	if active.First.IsZero() {
		active.First = time.Now()
		if wait > 0 {
			active.Deadline = active.First.Add(wait)
		}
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
	if len(anchor) != 0 {
		if err = tx.Put(append(recordKey(h), 'a'), anchor); err != nil {
			return err
		}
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

// A scheduled change closes a non-empty batch. Check the new parent link
// now and require encoding support when that record starts the next batch.
func (b *batchStream) acceptsVersion(c protocol.BuildContext, schedule protocol.Schedule) (bool, error) {
	if schedule.VersionAt(c.ExecutionTime) != c.ProtocolVersion {
		return false, errors.New("open outside scheduled protocol version")
	}
	if len(b.steps) == 0 {
		_, err := schedule.RequireVersion(c.ExecutionTime)
		return err == nil, err
	}
	if c.NetworkInstanceID != b.previous.network {
		return false, errors.New("source network changed during collection")
	}
	if c.ProtocolVersion != b.version {
		return false, b.previous.check(c)
	}
	return true, nil
}

func (b *batchStream) remainingExpandedBytes() int {
	return MaxBatchBytes - emptyCarrierOverhead - b.keyBytes - b.total
}

func (b *batchStream) reserveSegment(size, addedKeyBytes int, recorded bool) (bool, error) {
	if size+addedKeyBytes > b.remainingExpandedBytes() {
		return false, nil
	}
	if b.segment.count > 0 && b.segmentExpanded+size > MaxSegmentBytes {
		if err := b.seal(); err != nil {
			return false, err
		}
		// Closing a Segment can reveal that the previous Record met the
		// target. Leave the new Record for the next Batch unless it is durable.
		if !recorded && b.atSoftTarget() {
			return false, nil
		}
	}
	return true, nil
}

func (b *batchStream) admit(h uint64, raw []byte, schedule protocol.Schedule, recorded bool, opening func(common.Hash) (common.Hash, error), anchor func(common.Hash) ([]byte, error)) (*admission, error) {
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		return nil, err
	}
	c := r.BuildContext()
	if r.Header.ParentID != b.previous.parent.BlockID || r.Header.Height != h || c.Parent.Time != b.previous.parent.Time || len(b.steps) == 0 && c.Parent != b.previous.parent {
		return nil, errors.New("source record does not extend installed history")
	}
	inputs, err := r.ReplayInputs()
	if err != nil {
		return nil, err
	}
	if err := validateReplayContext(&inputs); err != nil {
		return nil, err
	}
	if ok, err := b.acceptsVersion(c, schedule); err != nil || !ok {
		return nil, err
	}
	if !matchesSignerKeys(&inputs, r.SignerKeys) {
		return nil, fmt.Errorf("source H%d signer keys differ from the declared roles", h)
	}
	if len(b.steps) == 0 && opening != nil {
		b.published, err = opening(c.NetworkInstanceID)
		if err != nil {
			return nil, fmt.Errorf("admitting H%d plan %s parent Published opening: %w", h, c.PublicationPlan, err)
		}
	}
	size, anchorBytes, published := replayEntrySize(&inputs, b.published)
	auth, err := compactObligations(&inputs, b.previous)
	if err != nil {
		return nil, err
	}
	// NORMAL openings are checked by the dictionary. Other results can
	// still require PoPs and must be complete before durable admission.
	if protocol.CommitResult(r.Header.Kind) != protocol.Normal && len(r.KeyRevealWitnesses) != len(auth.Reveals()) {
		return nil, errors.New("incorrect key reveal witness count")
	}
	added, sizeDelta, err := b.keys.additions(r, auth.Reveals(), schedule.Rules(c.ProtocolVersion).Enrollment)
	if err != nil {
		return nil, err
	}
	if ok, err := b.reserveSegment(size, sizeDelta, recorded); err != nil || !ok {
		return nil, err
	}
	previous := b.previous.kind
	if b.segment.count == 0 {
		previous = 0
	}
	compact := appendCompact(make([]byte, 0, size), &inputs, previous)
	q := b.segment.raw.Len() + segmentRecordExtentBytes + len(compact) + anchorBytes
	reserved := emptyCarrierOverhead + b.keyBytes + sizeDelta
	if q > MaxSegmentBytes || reserved+len(b.stream)+segmentHeaderSize+q > MaxBatchBytes {
		return nil, errors.New("compact NONE reservation exceeds capacity")
	}
	link, err := nextLink(&inputs, auth.BlockID())
	if err != nil {
		return nil, err
	}
	canonical, err := protocol.MarshalSSZ(&inputs)
	if err != nil {
		return nil, err
	}
	hash, err := protocol.ReplayRecordHash(h, canonical)
	if err != nil {
		return nil, err
	}
	in := &admission{published: published, compact: compact, expanded: size, added: added, keyBytes: sizeDelta, next: link, step: replayStep{hash, auth}, version: c.ProtocolVersion, time: c.ExecutionTime}
	if anchorBytes != 0 {
		in.anchor, err = readAnchor(c.PublicationPlan, anchor)
		if err != nil {
			return nil, fmt.Errorf("admitting H%d plan %s UPDATE preimage: %w", h, c.PublicationPlan, err)
		}
	}
	return in, nil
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
	// After an overshoot, fill the current last Blob before checking again.
	target := b.target.effective()
	threshold := max(target.Blobs-1, carrierBytes/BlobCapacity)*BlobCapacity + target.MinLastBlobBytes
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
	if carrierBytes+segmentHeaderSize+estimate < threshold {
		return false, nil
	}
	if err := b.seal(); err != nil {
		return false, err
	}
	return b.atSoftTarget(), nil
}

// atSoftTarget considers only sealed Segments and their dictionary.
func (b *batchStream) atSoftTarget() bool {
	target := b.target.effective()
	sealedBytes := len(b.stream) + emptyCarrierOverhead + b.keyBytes
	tail := sealedBytes % BlobCapacity
	// An overestimate can seal an earlier, well-filled Blob.
	blobs := (sealedBytes + BlobCapacity - 1) / BlobCapacity
	return blobs >= target.Blobs && (tail == 0 || tail >= target.MinLastBlobBytes)
}

func (batch *batchStream) collect(ctx context.Context, a *Archive, active *collection, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) error {
	for h := active.Parent.H + 1; ; h++ {
		recorded := h <= active.End
		raw, encoded, err := active.next(ctx, a, batch, h, schedule, policy, load)
		if err != nil || encoded == nil {
			return err
		}
		// Preflight and UPDATE retrieval share the signed read deadline.
		// Always finish replaying the durable prefix.
		if !recorded && active.expired() {
			break
		}
		full, err := batch.commit(encoded, active.Compress)
		if err != nil {
			return err
		}
		if !recorded {
			active.Online = !policy.ClosedRange
			err = active.accept(a, h, raw, encoded.anchor, policy.MaxWait)
		}
		if err != nil {
			return err
		}
		// A different segment layout on restart can hit the soft target
		// earlier. Always include the complete durable prefix before freezing.
		// Once even the smallest entry cannot fit, never wait for a
		// successor just to reject it, including after a restart.
		if h >= active.End && (full || h >= policy.Through || batch.remainingExpandedBytes() < minExpandedEntryBytes) {
			break
		}
	}
	return nil
}
