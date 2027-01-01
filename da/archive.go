package da

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"golang.org/x/sync/singleflight"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
)

// Archive owns a single Metis network. Pebble locks out concurrent writers.
type Archive struct {
	db           ethdb.KeyValueStore
	writer       sync.Mutex
	handoff      sync.RWMutex
	handoffErr   error
	replayChecks singleflight.Group
	replayHashes *lru.SizeConstrainedCache[common.Hash, []byte]
}

// SettlementTarget identifies a publication destination. Approved changes to
// proof programs and activation times leave frozen Batch and task keys intact.
type SettlementTarget struct {
	ChainID     string
	GenesisHash common.Hash
	Address     common.Address
	Instance    common.Hash
}

func (t SettlementTarget) Key() string {
	return fmt.Sprintf("%s/%s/%s/%s", t.ChainID, t.GenesisHash, t.Address, t.Instance)
}

type pendingFreeze struct {
	Prepared
	batchEncoding
	Target        SettlementTarget
	KeepSelection bool
}

type Prepared struct {
	ID                    common.Hash
	Parent                protocol.Head
	Manifest              BatchManifest
	BlobVersionedHashes   []common.Hash
	CollectionStartedAt   time.Time
	FinalizationStartedAt time.Time
	PreparedAt            time.Time
	FinalizationDuration  time.Duration
}

func OpenArchive(dir string, readonly bool) (*Archive, error) {
	db, err := pebble.New(dir, 16, 16, "", readonly)
	if err != nil {
		return nil, err
	}
	// Budget for eight full batches, including their IDs. Shorter batches
	// share that space. Only authenticated RecordHashes are cached.
	budget := 8 * (maxBatchHeights + 1) * common.HashLength
	a := &Archive{
		db: db,
		replayHashes: lru.NewSizeConstrainedCacheWithKeySize[common.Hash, []byte](budget, func(common.Hash) uint64 {
			return common.HashLength
		}),
	}
	if !readonly {
		found, err := db.Has([]byte(sealingKey))
		if err == nil && found {
			err = a.resumeFreeze()
		}
		if err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return a, nil
}
func (a *Archive) resumeFreeze() error {
	data, err := a.db.Get([]byte(sealingKey))
	if err != nil {
		return err
	}
	var p pendingFreeze
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	_, err = a.publishPrepared(p, nil)
	return err
}

func (a *Archive) Close() error { return a.db.Close() }

func objectKey(kind byte, id common.Hash) []byte { return append([]byte{kind}, id[:]...) }

type ProverInputKind byte

const (
	ReplayInput ProverInputKind = iota + 1
	SignatureInput
	SignerKeysInput
)

func proverInputRef(batch common.Hash, height uint64, kind ProverInputKind) []byte {
	return append(binary.BigEndian.AppendUint64(objectKey('w', batch), height), byte(kind))
}

// PreparedOpening returns the private Batch witness bound to the first
// canonical replay. Public Prepared metadata carries neither the proof nor P.
func (a *Archive) PreparedOpening(id common.Hash) (genesis.PublishedOpening, error) {
	a.handoff.RLock()
	defer a.handoff.RUnlock()
	if a.handoffErr != nil {
		return genesis.PublishedOpening{}, a.handoffErr
	}
	p, err := a.prepared(id)
	if err != nil {
		return genesis.PublishedOpening{}, err
	}
	return a.checkedOpening(p)
}

func (a *Archive) checkedOpening(p Prepared) (genesis.PublishedOpening, error) {
	var zero genesis.PublishedOpening
	r, err := a.pinnedReplay(p.ID, p.Manifest.StartHeight)
	if err != nil {
		return zero, err
	}
	if r.BuildContext().Parent != p.Parent || r.Header.NetworkInstanceID != p.Manifest.NetworkInstanceID {
		return zero, errUnusableArtifact
	}
	if err = a.checkReplayHash(p, r); err != nil {
		return zero, err
	}
	return a.readOpening(p)
}

func (a *Archive) readOpening(p Prepared) (genesis.PublishedOpening, error) {
	var o genesis.PublishedOpening
	raw, err := a.readInputKey(objectKey('P', p.ID))
	if err != nil && !errors.Is(err, ErrPreparedInputNotFound) {
		return o, err
	}
	if json.Unmarshal(raw, &o) != nil || o.Verify(p.Manifest.NetworkInstanceID, p.Parent.ConsensusRoot) != nil {
		return genesis.PublishedOpening{}, errUnusableArtifact
	}
	return o, nil
}

// PreparedInput returns an immutable canonical object pinned by the frozen Batch.
func (a *Archive) PreparedInput(batch common.Hash, height uint64, kind ProverInputKind) ([]byte, error) {
	a.handoff.RLock()
	defer a.handoff.RUnlock()
	if a.handoffErr != nil {
		return nil, a.handoffErr
	}
	p, err := a.prepared(batch)
	if err != nil {
		return nil, err
	}
	if height < p.Manifest.StartHeight || height > p.Manifest.EndHeight || kind < ReplayInput || kind > SignerKeysInput {
		return nil, ErrPreparedInputNotFound
	}
	r, err := a.pinnedReplay(batch, height)
	if err != nil {
		return nil, err
	}
	if err := a.checkReplayHash(p, r); err != nil {
		return nil, err
	}
	if kind == ReplayInput {
		return r.raw, nil
	}
	return a.pinnedWitness(batch, kind, r)
}

// Authenticate the ordered pins against the Manifest once per cached Batch.
// A read always checks the current object's hash, including after a repair.
func (a *Archive) checkReplayHash(p Prepared, r *preparedReplay) error {
	hashes, ok := a.replayHashes.Get(p.ID)
	if !ok {
		// Collapse only identical cold reads. Never hold the cache lock over I/O.
		value, err, _ := a.replayChecks.Do(string(p.ID[:]), func() (any, error) {
			if cached, ok := a.replayHashes.Get(p.ID); ok {
				return cached, nil
			}
			return a.loadReplayHashes(p, r)
		})
		if err != nil {
			return err
		}
		hashes = value.([]byte)
	}
	// Even a caller joining a successful scan must match its own pin.
	offset := (r.Header.Height - p.Manifest.StartHeight) * common.HashLength
	if !bytes.Equal(hashes[offset:offset+common.HashLength], r.hash[:]) {
		return errUnusableArtifact
	}
	return nil
}

func (a *Archive) loadReplayHashes(p Prepared, r *preparedReplay) ([]byte, error) {
	m := p.Manifest
	count := m.EndHeight - m.StartHeight + 1
	hashes := make([]byte, 0, count*common.HashLength)
	sum := m.InitialReplayCommitment()
	for i := range count {
		h := m.StartHeight + i
		hash := r.hash
		if h != r.Header.Height {
			raw, err := a.pinnedInput(p.ID, h, ReplayInput)
			if err != nil {
				return nil, err
			}
			hash, err = protocol.ReplayRecordHash(h, raw)
			if err != nil {
				return nil, errUnusableArtifact
			}
		}
		hashes = append(hashes, hash[:]...)
		sum = appendReplayHash(sum, hash)
	}
	if sum != m.ReplayCommitment {
		return nil, errUnusableArtifact
	}
	a.replayHashes.Add(p.ID, hashes)
	return hashes, nil
}

type preparedReplay struct {
	protocol.ReplayRecord
	raw  []byte
	hash common.Hash
}

// The caller holds the handoff lock across the replay and its detached inputs.
func (a *Archive) pinnedReplay(batch common.Hash, height uint64) (*preparedReplay, error) {
	raw, err := a.pinnedInput(batch, height, ReplayInput)
	if err != nil {
		return nil, err
	}
	hash, err := protocol.ReplayRecordHash(height, raw)
	r := &preparedReplay{raw: raw, hash: hash}
	if err != nil || r.UnmarshalSSZ(raw) != nil || r.Header.Height != height {
		return nil, errUnusableArtifact
	}
	return r, nil
}

func (a *Archive) pinnedWitness(batch common.Hash, kind ProverInputKind, r *preparedReplay) ([]byte, error) {
	data, err := a.pinnedInput(batch, r.Header.Height, kind)
	if err != nil {
		return nil, err
	}
	switch kind {
	case SignatureInput:
		if !matchesSidecar(data, r.hash, &r.ReplayRecord) {
			return nil, errUnusableArtifact
		}
	case SignerKeysInput:
		var keys []protocol.SigningKey
		if protocol.UnmarshalSSZ(&keys, data) != nil || !matchesSignerKeys(&r.ReplayRecord, keys) {
			return nil, errUnusableArtifact
		}
	default:
		return nil, ErrPreparedInputNotFound
	}
	return data, nil
}

// Check role openings both before accepting a source record and on archive
// readback. Historical authorization and signatures are verified separately.
func matchesSignerKeys(r *protocol.ReplayRecord, keys []protocol.SigningKey) bool {
	if len(keys) != r.SignatureCount() {
		return false
	}
	c := r.BuildContext()
	network := protocol.NetworkInstanceID(c.NetworkInstanceID)
	if keys[len(keys)-1].ID(network) != c.ValidatorKeyID {
		return false
	}
	auction, ok := r.Auction()
	return !ok || keys[0].ID(network) == auction.Winner.Bid.SequencerKeyID
}

func matchesSidecar(data []byte, hash common.Hash, r *protocol.ReplayRecord) bool {
	var s protocol.SignatureSidecar
	if protocol.UnmarshalSSZ(&s, data) != nil || s.RecordHash != hash || len(s.Signatures) != r.SignatureCount() {
		return false
	}
	// Authentication is the verifier's job. Custody requires every witness.
	_, err := r.CheckKeyRevealWitnessCount(len(s.KeyRevealWitnesses))
	return err == nil
}

func (a *Archive) pinnedInput(batch common.Hash, height uint64, kind ProverInputKind) ([]byte, error) {
	ref, err := a.readInputKey(proverInputRef(batch, height, kind))
	if errors.Is(err, ErrPreparedInputNotFound) {
		return nil, errUnusableArtifact
	}
	if err != nil {
		return nil, err
	}
	if len(ref) != common.HashLength {
		return nil, errUnusableArtifact
	}
	if kind == SignatureInput {
		if err := a.checkWitnessOpen(batch); err != nil {
			return nil, err
		}
	}
	return a.readInputObject(kind, common.Hash(ref))
}

var ErrPreparedInputNotFound = errors.New("prepared input not found")

func (a *Archive) readInputKey(key []byte) ([]byte, error) {
	data, err := a.db.Get(key)
	if err != nil {
		if found, hasErr := a.db.Has(key); hasErr == nil && !found {
			return nil, ErrPreparedInputNotFound
		}
	}
	return data, err
}

func (a *Archive) readInputObject(kind ProverInputKind, id common.Hash) ([]byte, error) {
	data, err := a.readInputKey(objectKey('o', id))
	if errors.Is(err, ErrPreparedInputNotFound) {
		return nil, errUnusableArtifact
	}
	if err == nil && crypto.Keccak256Hash([]byte{byte(kind)}, data) != id {
		return nil, errUnusableArtifact
	}
	return data, err
}

func (a *Archive) stageProverInputs(tx ethdb.Batch, batch common.Hash, height uint64, witness []byte, previouslyFrozen bool) error {
	record, err := protocol.DecodeRecord(witness)
	if err != nil {
		return err
	}
	replay, err := record.ReplayInputs()
	if err != nil {
		return err
	}
	raw, err := protocol.MarshalSSZ(&replay)
	if err != nil {
		return err
	}
	hash, err := protocol.ReplayRecordHash(height, raw)
	if err != nil {
		return err
	}
	sidecar, err := protocol.MarshalSSZ(&protocol.SignatureSidecar{RecordHash: hash, Signatures: record.RawSignatures(), KeyRevealWitnesses: record.KeyRevealWitnesses})
	if err != nil {
		return err
	}
	keys, err := protocol.MarshalSSZ(&record.SignerKeys)
	if err != nil {
		return err
	}
	source := preparedReplay{ReplayRecord: replay, raw: raw, hash: hash}
	for _, input := range []struct {
		kind ProverInputKind
		data []byte
	}{{ReplayInput, raw}, {SignatureInput, sidecar}, {SignerKeysInput, keys}} {
		if err := a.pinInput(tx, proverInputRef(batch, height, input.kind), &source, input.kind, input.data, previouslyFrozen); err != nil {
			return err
		}
	}
	return nil
}

// Preserve a prior signature for the same record even if the source signed
// it again. Missing objects still require the exact original preimage.
func (a *Archive) pinInput(tx ethdb.Batch, pin []byte, source *preparedReplay, kind ProverInputKind, data []byte, previouslyFrozen bool) error {
	id := crypto.Keccak256Hash([]byte{byte(kind)}, data)
	ref, err := a.readInputKey(pin)
	switch {
	case err == nil:
		if len(ref) != common.HashLength {
			return errUnusableArtifact
		}
		pinned := common.Hash(ref)
		original, err := a.readInputObject(kind, pinned)
		if err == nil {
			if pinned == id {
				return nil
			}
			if kind == SignatureInput && matchesSidecar(original, source.hash, &source.ReplayRecord) {
				return nil
			}
			return errUnusableArtifact
		}
		if !errors.Is(err, errUnusableArtifact) {
			return err
		}
		if pinned != id {
			return fmt.Errorf("%w: original prover input %s required", errUnusableArtifact, pinned)
		}
	case errors.Is(err, ErrPreparedInputNotFound):
		if previouslyFrozen {
			return fmt.Errorf("%w: original frozen input reference required", errUnusableArtifact)
		}
		if err = tx.Put(pin, id[:]); err != nil {
			return err
		}
		if _, err = a.readInputObject(kind, id); err == nil {
			return nil
		}
		if !errors.Is(err, errUnusableArtifact) {
			return err
		}
	default:
		return err
	}
	return tx.Put(objectKey('o', id), data)
}

func slotKey(height uint64) []byte { return binary.BigEndian.AppendUint64([]byte{'s'}, height) }

// PreparedPage is ordered by durable publication to the local read API. A
// consumer can resume at Next even if lower-valued BatchIDs appear later.
type PreparedPage struct {
	IDs  []common.Hash
	Next uint64
}

const MaxPreparedPage = 64
const (
	sealingKey = "sealing"
	activeKey  = "active"
)

func (a *Archive) List(after uint64) (PreparedPage, error) {
	a.handoff.RLock()
	defer a.handoff.RUnlock()
	if a.handoffErr != nil {
		return PreparedPage{}, a.handoffErr
	}
	page := PreparedPage{Next: after, IDs: []common.Hash{}}
	if after == math.MaxUint64 {
		return page, nil
	}
	it := a.db.NewIterator([]byte{'l'}, binary.BigEndian.AppendUint64(nil, after+1))
	defer it.Release()
	for len(page.IDs) < MaxPreparedPage && it.Next() {
		page.Next = binary.BigEndian.Uint64(it.Key()[1:])
		page.IDs = append(page.IDs, common.BytesToHash(it.Value()))
	}
	return page, it.Error()
}

func (a *Archive) index(tx ethdb.Batch, id common.Hash) error {
	var seq uint64
	key := []byte("sequence")
	found, err := a.db.Has(key)
	if err != nil {
		return err
	}
	if found {
		data, err := a.db.Get(key)
		if err != nil {
			return err
		}
		seq = binary.BigEndian.Uint64(data)
	}
	if seq == math.MaxUint64 {
		return errors.New("prepared archive sequence exhausted")
	}
	next := binary.BigEndian.AppendUint64(nil, seq+1)
	if err = tx.Put(key, next); err != nil {
		return err
	}
	return tx.Put(append([]byte{'l'}, next...), id[:])
}
func (a *Archive) Get(id common.Hash) (Prepared, error) {
	a.handoff.RLock()
	defer a.handoff.RUnlock()
	if a.handoffErr != nil {
		return Prepared{}, a.handoffErr
	}
	return a.prepared(id)
}

func (a *Archive) prepared(id common.Hash) (Prepared, error) {
	var p Prepared
	b, err := a.readInputKey(objectKey('m', id))
	if err != nil {
		return p, err
	}
	if err = json.Unmarshal(b, &p); err != nil {
		return p, errors.Join(errUnusableArtifact, err)
	}
	if p.ID != id || p.PreparedAt.IsZero() {
		return p, fmt.Errorf("%w: invalid prepared metadata", errUnusableArtifact)
	}
	return p, p.checkCarrier()
}

func (p Prepared) checkCarrier() error {
	got, err := p.Manifest.ID()
	if err != nil || got != p.ID || (SettledManifests{p.Manifest}).Check() != nil ||
		p.Manifest.VerifyBlobHashes(p.BlobVersionedHashes) != nil || p.Parent.H == math.MaxUint64 || p.Parent.H+1 != p.Manifest.StartHeight || p.Parent.BlockID != p.Manifest.ParentBlockID {
		return fmt.Errorf("%w: invalid prepared metadata", errUnusableArtifact)
	}
	return nil
}

var errUnusableArtifact = errors.New("prepared artifact unavailable or invalid")

func (a *Archive) Blob(id common.Hash, index uint32) (kzg4844.Blob, error) {
	var blob kzg4844.Blob
	a.handoff.RLock()
	defer a.handoff.RUnlock()
	if a.handoffErr != nil {
		return blob, a.handoffErr
	}
	found, err := a.db.Has(objectKey('m', id))
	if err != nil {
		return blob, err
	}
	if !found {
		return blob, errUnusableArtifact
	}
	return a.readBlob(id, index)
}

// readBlob also serves the pre-publication check under the handoff lock.
func (a *Archive) readBlob(id common.Hash, index uint32) (kzg4844.Blob, error) {
	var blob kzg4844.Blob
	key := binary.BigEndian.AppendUint32(objectKey('b', id), index)
	b, err := a.db.Get(key)
	if err != nil {
		if found, hasErr := a.db.Has(key); hasErr == nil && !found {
			return blob, errUnusableArtifact
		}
		return blob, err
	}
	if len(b) != len(blob) {
		return blob, fmt.Errorf("%w: invalid archived blob size", errUnusableArtifact)
	}
	copy(blob[:], b)
	return blob, nil
}

func stageCarrier(tx ethdb.Batch, id common.Hash, blobs []kzg4844.Blob, o genesis.PublishedOpening) error {
	raw, err := json.Marshal(o)
	if err != nil {
		return err
	}
	if err = tx.Put(objectKey('P', id), raw); err != nil {
		return err
	}
	for i := range blobs {
		key := binary.BigEndian.AppendUint32(objectKey('b', id), uint32(i))
		if err := tx.Put(key, blobs[i][:]); err != nil {
			return err
		}
	}
	return nil
}

// Validate an existing freeze before persisting a new sealing intent. The
// encoding settings survive loss of the metadata and its original PreparedAt.
func (a *Archive) checkFreeze(id common.Hash, parent protocol.Head) (previouslyFrozen bool, err error) {
	if err := a.checkWitnessOpen(id); err != nil {
		return false, err
	}
	if prior, err := a.Get(id); !errors.Is(err, ErrPreparedInputNotFound) {
		if err == nil && prior.Parent != parent {
			return false, errUnusableArtifact
		}
		return err == nil, err
	}
	found, err := a.db.Has(objectKey('c', id))
	if err != nil {
		return false, err
	}
	if found {
		return false, fmt.Errorf("%w: missing prepared metadata", errUnusableArtifact)
	}
	return false, nil
}

func (a *Archive) stageCollectionInputs(tx ethdb.Batch, p Prepared, previouslyFrozen bool) error {
	for h := p.Manifest.StartHeight; ; h++ {
		witness, err := a.db.Get(recordKey(h))
		if err != nil {
			return fmt.Errorf("signature witness H%d: %w", h, err)
		}
		if err := a.stageProverInputs(tx, p.ID, h, witness, previouslyFrozen); err != nil {
			if previouslyFrozen && errors.Is(err, errUnusableArtifact) {
				return a.rejectDuplicate(p, err)
			}
			return err
		}
		if h == p.Manifest.EndHeight {
			return nil
		}
	}
}

func (a *Archive) freeze(ctx context.Context, active collection, finalizing time.Time, m BatchManifest, blobs []kzg4844.Blob, hashes []common.Hash, schedule protocol.Schedule) (Prepared, error) {
	id, err := m.ID()
	if err != nil {
		return Prepared{}, err
	}
	parent := active.Parent
	p := Prepared{ID: id, Parent: parent, Manifest: m, BlobVersionedHashes: hashes, CollectionStartedAt: active.First.UTC(), FinalizationStartedAt: finalizing.UTC()}
	if parent.H == math.MaxUint64 || m.StartHeight != parent.H+1 || m.ParentBlockID != parent.BlockID {
		return Prepared{}, errors.New("batch does not extend selected parent")
	}
	records, err := RecoverIndexedBatch(m, blobs, hashes, schedule, active.Opening.ParentPublishedAnchorRoot)
	if err != nil {
		return Prepared{}, err
	}
	if records[0].BuildContext().Parent != parent {
		return Prepared{}, errUnusableArtifact
	}
	intent := pendingFreeze{Prepared: p, Target: active.Target, KeepSelection: active.keepSelection, batchEncoding: active.batchEncoding}
	previouslyFrozen, err := a.checkFreeze(id, parent)
	if err == nil && previouslyFrozen {
		// Different targets and compression preferences can yield identical bytes.
		intent.batchEncoding, err = a.repairEncoding(id)
	}
	if err != nil {
		if errors.Is(err, ErrPreparedInputReleased) || errors.Is(err, errUnusableArtifact) {
			return Prepared{}, a.rejectDuplicate(p, err)
		}
		return Prepared{}, err
	}
	b, err := json.Marshal(intent)
	if err != nil {
		return Prepared{}, err
	}
	tx := a.db.NewBatch()
	defer tx.Close()
	if !previouslyFrozen {
		if err := tx.Put(objectKey('c', id), intent.encodingBytes()); err != nil {
			return Prepared{}, err
		}
	}
	if err := a.stageCollectionInputs(tx, p, previouslyFrozen); err != nil {
		return Prepared{}, err
	}
	// Freeze bytes and the recovery intent before making the task discoverable.
	if err = stageCarrier(tx, id, blobs, active.Opening); err != nil {
		return Prepared{}, err
	}
	if err = tx.Put([]byte(sealingKey), b); err != nil {
		return Prepared{}, err
	}
	a.handoff.Lock()
	defer a.handoff.Unlock()
	if err := context.Cause(ctx); err != nil {
		return Prepared{}, err
	}
	if err = tx.Write(); err != nil {
		return Prepared{}, err
	}
	if a.handoffErr = a.db.SyncKeyValue(); a.handoffErr != nil {
		return Prepared{}, a.handoffErr
	}
	stored, err := a.db.Get([]byte(sealingKey))
	if err != nil {
		a.handoffErr = fmt.Errorf("read back sealing intent: %w", err)
	} else if !bytes.Equal(stored, b) {
		a.handoffErr = fmt.Errorf("%w: sealing intent differs from staged bytes", errUnusableArtifact)
	}
	if a.handoffErr != nil {
		return Prepared{}, a.handoffErr
	}
	return a.publishPrepared(intent, blobs)
}

// Verify what actually survived the sync. The live writer already authenticated
// the packed bytes. After restart only the Manifest's ordered KZG hashes remain.
func (a *Archive) checkStoredFreeze(p Prepared, original []kzg4844.Blob, encoding batchEncoding) error {
	if err := p.checkCarrier(); err != nil {
		return err
	}
	if _, err := a.readOpening(p); err != nil {
		return err
	}
	stored, err := a.repairEncoding(p.ID)
	if err != nil {
		return fmt.Errorf("prepared encoding settings: %w", err)
	}
	if stored != encoding {
		return fmt.Errorf("%w: changed encoding settings", errUnusableArtifact)
	}
	for i, expected := range p.BlobVersionedHashes {
		blob, err := a.readBlob(p.ID, uint32(i))
		if err != nil {
			return fmt.Errorf("prepared Blob %d: %w", i, err)
		}
		if original != nil {
			if blob != original[i] {
				return fmt.Errorf("%w: stored Blob %d differs from frozen bytes", errUnusableArtifact, i)
			}
		} else if hash, err := versionedHash(&blob); err != nil || hash != expected {
			return fmt.Errorf("%w: stored Blob %d differs from Manifest", errUnusableArtifact, i)
		}
	}
	return a.checkPinnedInputs(p, nil)
}

// publishPrepared completes a durable freeze, including one interrupted by restart.
// The caller owns the handoff lock or has exclusive access during OpenArchive.
func (a *Archive) publishPrepared(intent pendingFreeze, original []kzg4844.Blob) (prepared Prepared, err error) {
	// Once the sealing intent is durable only a successful publication or
	// a writable reopen may let another collection consume its prefix.
	defer func() { a.handoffErr = err }()
	p := intent.Prepared
	if err := a.checkStoredFreeze(p, original, intent.batchEncoding); err != nil {
		return Prepared{}, err
	}
	key := objectKey('m', p.ID)
	found, err := a.db.Has(key)
	if err != nil {
		return Prepared{}, err
	}
	tx := a.db.NewBatch()
	defer tx.Close()
	if found {
		prior, err := a.prepared(p.ID)
		if err != nil {
			return Prepared{}, err
		}
		if prior.Parent != p.Parent {
			return Prepared{}, errUnusableArtifact
		}
		p = prior
	} else {
		p.PreparedAt = time.Now().UTC()
		p.FinalizationDuration = p.PreparedAt.Sub(p.FinalizationStartedAt)
		b, err := json.Marshal(p)
		if err != nil {
			return Prepared{}, err
		}
		if err = tx.Put(key, b); err != nil {
			return Prepared{}, err
		}
		if err = a.index(tx, p.ID); err != nil {
			return Prepared{}, err
		}
	}
	if err = tx.Delete([]byte(sealingKey)); err != nil {
		return Prepared{}, err
	}
	if err = tx.Put(slotKey(p.Manifest.StartHeight), p.ID[:]); err != nil {
		return Prepared{}, err
	}
	if err = a.retainInputs(tx, p, intent.Target, found); err != nil {
		return Prepared{}, err
	}
	if !intent.KeepSelection {
		if err = tx.Put(taskSlot(p.Manifest.StartHeight, intent.Target), p.ID[:]); err != nil {
			return Prepared{}, err
		}
	}
	if err = clearCollection(tx); err != nil {
		return Prepared{}, err
	}
	if err = tx.Write(); err != nil {
		return Prepared{}, err
	}
	return p, a.db.SyncKeyValue()
}

func clearCollection(tx ethdb.Batch) error {
	if err := tx.DeleteRange([]byte{'r'}, []byte{'s'}); err != nil {
		return err
	}
	return tx.Delete([]byte(activeKey))
}

// This collection reproduced a frozen ID whose originals cannot be reused.
// Drop just the duplicate so its deadline cannot force the same failed freeze
// on every restart. Never commit any staged changes to the frozen batch.
func (a *Archive) rejectDuplicate(p Prepared, reason error) error {
	tx := a.db.NewBatch()
	defer tx.Close()
	if err := clearCollection(tx); err != nil {
		return err
	}
	if err := tx.Write(); err != nil {
		return err
	}
	if err := a.db.SyncKeyValue(); err != nil {
		return err
	}
	return fmt.Errorf("collection reproduced batch %s H%d-H%d: %w. Replan offline with builder build using a different --through boundary or compression mode (--none) to obtain a new BatchID",
		p.ID, p.Manifest.StartHeight, p.Manifest.EndHeight, reason)
}

type coveredWalk struct {
	through uint64
	visit   func(Prepared, protocol.Head)
	first   *Prepared // If set, reclaim and return just the first selected task.
}

// CoveredHead walks only the selected contiguous frozen tasks. The caller supplies
// the authenticated settlement anchor and local jointly installed source heads.
func (a *Archive) CoveredHead(anchor protocol.Head, target SettlementTarget, schedule protocol.Schedule, installed func(uint64) (protocol.Head, error)) (protocol.Head, error) {
	return a.walkCovered(context.Background(), anchor, target, schedule, installed, collection{}, coveredWalk{through: math.MaxUint64})
}

// ResumeCovered advances a builder cursor, sealing displaced durable input
// locally before any blocking tail probe. CoveredHead remains read-only.
func (a *Archive) ResumeCovered(ctx context.Context, anchor protocol.Head, target SettlementTarget, schedule protocol.Schedule, installed func(uint64) (protocol.Head, error), visit func(Prepared, protocol.Head)) (protocol.Head, error) {
	return a.resumeCovered(ctx, anchor, target, schedule, installed, coveredWalk{through: math.MaxUint64, visit: visit})
}

// ResumeRange restores an offline build cursor. In next mode return the
// first verified task for publication instead of walking past it. If no
// task covers the cursor, the caller collects from the returned parent.
func (a *Archive) ResumeRange(ctx context.Context, anchor protocol.Head, target SettlementTarget, schedule protocol.Schedule, installed func(uint64) (protocol.Head, error), policy CollectionPolicy, next bool) (protocol.Head, *Prepared, error) {
	walk := coveredWalk{through: policy.Through}
	if next && anchor.H < policy.Through {
		if err := policy.validate(anchor); err != nil {
			return anchor, nil, err
		}
		walk.first = new(Prepared)
	}
	parent, err := a.resumeCovered(ctx, anchor, target, schedule, installed, walk)
	if err != nil || parent == anchor {
		return parent, nil, err
	}
	return parent, walk.first, nil
}

func (a *Archive) resumeCovered(ctx context.Context, anchor protocol.Head, target SettlementTarget, schedule protocol.Schedule, installed func(uint64) (protocol.Head, error), walk coveredWalk) (protocol.Head, error) {
	a.writer.Lock()
	defer a.writer.Unlock()
	if a.handoffErr != nil {
		return anchor, a.handoffErr
	}
	pending, err := a.pendingCollection()
	if err != nil {
		return anchor, err
	}
	return a.walkCovered(ctx, anchor, target, schedule, installed, pending, walk)
}

func (a *Archive) walkCovered(ctx context.Context, anchor protocol.Head, target SettlementTarget, schedule protocol.Schedule, installed func(uint64) (protocol.Head, error), pending collection, walk coveredWalk) (protocol.Head, error) {
	local, err := installed(anchor.H)
	if err != nil {
		return anchor, err
	}
	if local != anchor {
		return anchor, fmt.Errorf("settlement anchor differs from installed history at %d", anchor.H)
	}
	seal := func() error {
		err := a.sealPending(ctx, pending, schedule)
		pending = collection{}
		return err
	}
	for anchor.H != math.MaxUint64 {
		// Once the authenticated cursor displaces the parent, even missing
		// metadata for the next task must not prevent local sealing.
		if !pending.First.IsZero() && anchor.H >= pending.Parent.H && anchor != pending.Parent {
			if err := seal(); err != nil {
				return anchor, err
			}
		}
		// A fully covered request still reconciles the authenticated anchor.
		if anchor.H >= walk.through {
			return anchor, nil
		}
		p, ok, err := a.selected(anchor, taskSlot(anchor.H+1, target))
		if err != nil || !ok {
			return anchor, err
		}
		// After an Accepted rollback the walk may lead back to the pending
		// parent. Seal only if the next task spans the collection itself.
		if !pending.First.IsZero() && p.Manifest.EndHeight > pending.Parent.H {
			if err := seal(); err != nil {
				return anchor, err
			}
		}
		next, ok, err := a.coveredTail(p, schedule, installed)
		if err != nil || !ok {
			return anchor, err
		}
		if walk.first != nil {
			*walk.first, err = a.reuseSelected(p, target, walk.through)
			if err != nil {
				return anchor, err
			}
			// Reconcile the verified tail with the pending parent, but
			// never look up a second task for a single-batch request.
			walk.through = next.H
		}
		if walk.visit != nil {
			walk.visit(p, next)
		}
		anchor = next
	}
	return anchor, errors.New("height exhausted")
}

// A changed tail or a repairable artifact ends coverage at the current
// cursor. Propagate source errors and permanent witness retirement.
func (a *Archive) coveredTail(p Prepared, schedule protocol.Schedule, installed func(uint64) (protocol.Head, error)) (protocol.Head, bool, error) {
	next, err := installed(p.Manifest.EndHeight)
	if err != nil || next.H != p.Manifest.EndHeight || next.BlockID != p.Manifest.LastBlockID {
		return protocol.Head{}, false, err
	}
	if err := a.verifyFrozen(p, schedule); err != nil {
		if errors.Is(err, errUnusableArtifact) {
			return protocol.Head{}, false, nil
		}
		return protocol.Head{}, false, err
	}
	return next, true, nil
}

// Permanent retirement cannot be repaired by fetching the source again.
func (a *Archive) verifyFrozen(p Prepared, schedule protocol.Schedule) error {
	if err := a.checkWitnessOpen(p.ID); err != nil {
		if errors.Is(err, ErrPreparedInputReleased) {
			return fmt.Errorf("selected batch %s H%d-H%d: %w. Check the settlement target and Accepted anchor before retrying",
				p.ID, p.Manifest.StartHeight, p.Manifest.EndHeight, err)
		}
		return err
	}
	if p.Manifest.VerifyBlobHashes(p.BlobVersionedHashes) != nil {
		return fmt.Errorf("%w: invalid archived blob count", errUnusableArtifact)
	}
	var err error
	blobs := make([]kzg4844.Blob, len(p.BlobVersionedHashes))
	for i := range blobs {
		blobs[i], err = a.Blob(p.ID, uint32(i))
		if err != nil {
			return err
		}
	}
	o, err := a.readOpening(p)
	if err != nil {
		return err
	}
	records, err := RecoverIndexedBatch(p.Manifest, blobs, p.BlobVersionedHashes, schedule, o.ParentPublishedAnchorRoot)
	if err != nil {
		return errors.Join(errUnusableArtifact, err)
	}
	a.handoff.RLock()
	defer a.handoff.RUnlock()
	if a.handoffErr != nil {
		return a.handoffErr
	}
	return a.checkPinnedInputs(p, records)
}

// The caller holds the handoff lock or is completing restart. Without decoded
// carrier records, bind every persisted replay directly to the Manifest fold.
func (a *Archive) checkPinnedInputs(p Prepared, records []protocol.ReplayRecord) error {
	m := p.Manifest
	sum := m.InitialReplayCommitment()
	for h := m.StartHeight; ; h++ {
		r, err := a.pinnedReplay(p.ID, h)
		if err != nil {
			return fmt.Errorf("prepared replay H%d: %w", h, err)
		}
		if h == m.StartHeight && (r.BuildContext().Parent != p.Parent || r.Header.NetworkInstanceID != m.NetworkInstanceID) {
			return errUnusableArtifact
		}
		if records == nil {
			sum = appendReplayHash(sum, r.hash)
		} else if !records[h-m.StartHeight].EqualInputs(&r.ReplayRecord) {
			return errUnusableArtifact
		}
		for _, kind := range [...]ProverInputKind{SignatureInput, SignerKeysInput} {
			_, err := a.pinnedWitness(p.ID, kind, r)
			if errors.Is(err, ErrPreparedInputNotFound) || errors.Is(err, ErrPreparedInputReleased) {
				return errUnusableArtifact
			}
			if err != nil {
				return fmt.Errorf("prepared witness H%d kind %d: %w", h, kind, err)
			}
		}
		if h == m.EndHeight {
			break
		}
	}
	if records == nil && sum != m.ReplayCommitment {
		return errUnusableArtifact
	}
	return nil
}

// An explicit target adds BE16(Blobs) and BE32(MinLastBlobBytes) to the
// compression byte. The byte alone selects the original Builder defaults.
func (e batchEncoding) encodingBytes() []byte {
	mode := byte(codecNone)
	if e.Compress {
		mode = codecZstd
	}
	b := []byte{mode}
	if e.BatchTarget != (BatchTarget{}) {
		b = binary.BigEndian.AppendUint16(b, uint16(e.BatchTarget.Blobs))            // #nosec G115 -- bounded by MaxBatchBlobs.
		b = binary.BigEndian.AppendUint32(b, uint32(e.BatchTarget.MinLastBlobBytes)) // #nosec G115 -- bounded by BlobCapacity.
	}
	return b
}

func (a *Archive) repairEncoding(id common.Hash) (batchEncoding, error) {
	if err := a.checkWitnessOpen(id); err != nil {
		return batchEncoding{}, err
	}
	b, err := a.readInputKey(objectKey('c', id))
	if err != nil && !errors.Is(err, ErrPreparedInputNotFound) {
		return batchEncoding{}, err
	}
	const withTarget = 1 + 2 + 4
	if (len(b) != 1 && len(b) != withTarget) || b[0] > codecZstd {
		return batchEncoding{}, errUnusableArtifact
	}
	e := batchEncoding{Compress: b[0] == codecZstd}
	if len(b) == withTarget {
		e.BatchTarget = BatchTarget{int(binary.BigEndian.Uint16(b[1:3])), int(binary.BigEndian.Uint32(b[3:]))}
		if e.BatchTarget == (BatchTarget{}) || !e.BatchTarget.valid() {
			return batchEncoding{}, errUnusableArtifact
		}
	}
	return e, nil
}

func (a *Archive) repairOpening(ctx context.Context, p Prepared, policy CollectionPolicy) (genesis.PublishedOpening, error) {
	o, err := a.readOpening(p)
	if errors.Is(err, errUnusableArtifact) && policy.Opening != nil {
		o, err = policy.Opening(ctx, p.Parent)
		if err == nil {
			err = o.Verify(p.Manifest.NetworkInstanceID, p.Parent.ConsensusRoot)
		}
	}
	return o, err
}

// A missing UPDATE prevents this repair. A source failure must propagate
// even when probing a Batch selected by a different target.
func (p CollectionPolicy) repairAnchor(ctx context.Context, h uint64, plan common.Hash) ([]byte, error) {
	if p.Anchor == nil {
		return nil, errUnusableArtifact
	}
	raw, err := p.Anchor(ctx, h, plan)
	if err == nil && raw == nil {
		return nil, errUnusableArtifact
	}
	return raw, err
}

// Repair in isolation: a different collection deadline, encoding preference
// or target must never change a frozen task or displace a durable collection.
func (a *Archive) repair(ctx context.Context, p Prepared, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) error {
	encoding, err := a.repairEncoding(p.ID)
	if err != nil {
		return err
	}
	tx := a.db.NewBatch()
	defer tx.Close()
	var o genesis.PublishedOpening
	opening := func(common.Hash) (common.Hash, error) {
		o, err = a.repairOpening(ctx, p, policy)
		return o.ParentPublishedAnchorRoot, err
	}
	batch := batchStream{previous: replayLink{parent: p.Parent}, target: encoding.BatchTarget}
	for h := p.Manifest.StartHeight; ; h++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		wire, err := load(ctx, h)
		if err != nil {
			return err
		}
		if wire == nil {
			return errUnusableArtifact
		}
		in, err := batch.admit(h, wire, schedule, true, opening, func(plan common.Hash) ([]byte, error) { return policy.repairAnchor(ctx, h, plan) })
		if err != nil {
			return err
		}
		if in == nil {
			return errUnusableArtifact
		}
		if _, err = batch.commit(in, encoding.Compress); err != nil {
			return err
		}
		if err = a.stageProverInputs(tx, p.ID, h, wire, true); err != nil {
			return err
		}
		if h == p.Manifest.EndHeight {
			break
		}
	}
	m, err := batch.finish(p.Parent, p.Manifest.EndHeight)
	if err != nil {
		return err
	}
	m, blobs, hashes, err := packManifest(m, batch.stream, batch.keys)
	if err != nil {
		return err
	}
	if m != p.Manifest || m.VerifyBlobHashes(hashes) != nil {
		return errUnusableArtifact
	}
	if _, err = RecoverIndexedBatch(m, blobs, p.BlobVersionedHashes, schedule, o.ParentPublishedAnchorRoot); err != nil {
		return err
	}
	if err := stageCarrier(tx, p.ID, blobs, o); err != nil {
		return err
	}
	a.handoff.Lock()
	defer a.handoff.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.handoffErr = tx.Write(); a.handoffErr == nil {
		a.handoffErr = a.db.SyncKeyValue()
	}
	if a.handoffErr == nil {
		a.handoffErr = a.checkStoredFreeze(p, blobs, encoding)
	}
	return a.handoffErr
}

const deploymentKey = "deployment"

// BoundTo checks the archive's authenticated deployment before serving it offline.
func (a *Archive) BoundTo(network common.Hash) (bool, error) {
	found, err := a.db.Has([]byte(deploymentKey))
	if err != nil || !found {
		return false, err
	}
	stored, err := a.db.Get([]byte(deploymentKey))
	if err != nil {
		return false, err
	}
	if !bytes.Equal(stored, network[:]) {
		return false, errors.New("archive belongs to another Metis network")
	}
	return true, nil
}

// Bind pins the network shared by every frozen artifact and settlement target.
func (a *Archive) Bind(network common.Hash) error {
	if found, err := a.BoundTo(network); err != nil || found {
		return err
	}
	if err := a.db.Put([]byte(deploymentKey), network[:]); err != nil {
		return err
	}
	return a.db.SyncKeyValue()
}

func taskSlot(height uint64, target SettlementTarget) []byte {
	return append(binary.BigEndian.AppendUint64([]byte{'t'}, height), target.Key()...)
}

func (a *Archive) selected(parent protocol.Head, key []byte) (Prepared, bool, error) {
	found, err := a.db.Has(key)
	if err != nil || !found {
		return Prepared{}, false, err
	}
	id, err := a.db.Get(key)
	if err != nil {
		return Prepared{}, false, err
	}
	p, err := a.Get(common.BytesToHash(id))
	if errors.Is(err, ErrPreparedInputNotFound) {
		return Prepared{}, false, errUnusableArtifact
	}
	// A genuinely different chain may replace the selection. The same
	// parent BlockID must still describe the entire installed Head.
	if err == nil && p.Parent.BlockID == parent.BlockID && p.Parent != parent {
		return Prepared{}, false, errUnusableArtifact
	}
	return p, err == nil && p.Parent == parent, err
}
