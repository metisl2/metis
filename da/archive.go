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

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
)

// Archive owns a single Metis network. Pebble locks out concurrent writers.
type Archive struct {
	db           ethdb.KeyValueStore
	writer       sync.Mutex
	handoff      sync.RWMutex
	handoffErr   error
	replayMu     sync.Mutex
	replayHashes lru.BasicLRU[common.Hash, []protocol.PublicRecordHash]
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
	return openArchive(dir, readonly, !readonly)
}
func openArchive(dir string, readonly, resume bool) (*Archive, error) {
	db, err := pebble.New(dir, 16, 16, "", readonly)
	if err != nil {
		return nil, err
	}
	// Each entry holds at most maxBatchHeights RecordHashes, never witnesses.
	const cachedBatches = 8
	a := &Archive{db: db, replayHashes: lru.NewBasicLRU[common.Hash, []protocol.PublicRecordHash](cachedBatches)}
	if resume {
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
	InvalidCandidateInput
)

// Part names the frozen input in private HTTP paths and repair diagnostics.
func (kind ProverInputKind) Part() string {
	switch kind {
	case ReplayInput:
		return "replay"
	case SignatureInput:
		return "signature"
	case SignerKeysInput:
		return "signer-keys"
	case InvalidCandidateInput:
		return "invalid-candidate"
	default:
		return ""
	}
}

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
	if r.Body().BuildContext().Parent != p.Parent || r.Header().NetworkInstanceID != p.Manifest.NetworkInstanceID {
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
	if kind < ReplayInput || kind > InvalidCandidateInput {
		return nil, ErrPreparedInputNotFound
	}
	r, err := a.checkedReplay(batch, height)
	if err != nil {
		return nil, err
	}
	if kind == ReplayInput {
		return r.raw, nil
	}
	return a.pinnedWitness(batch, kind, r)
}

// PreparedNativeReplay compares the complete DA projection to the
// authenticated frozen record before opening any private object.
func (a *Archive) PreparedNativeReplay(batch common.Hash, expected protocol.PublicReplay) (protocol.NativeReplay, error) {
	a.handoff.RLock()
	defer a.handoff.RUnlock()
	r, err := a.checkedReplay(batch, expected.Header().Height)
	if err != nil {
		return protocol.NativeReplay{}, err
	}
	if !expected.Equal(r.PublicReplay) {
		return protocol.NativeReplay{}, errUnusableArtifact
	}
	if expected.Kind() != protocol.InvalidPayload {
		return expected.OpenNative(nil)
	}
	return a.pinnedCandidate(batch, expected)
}

// The caller holds the handoff lock through any dependent private reads.
func (a *Archive) checkedReplay(batch common.Hash, height uint64) (*preparedReplay, error) {
	if a.handoffErr != nil {
		return nil, a.handoffErr
	}
	p, err := a.prepared(batch)
	if err != nil {
		return nil, err
	}
	if height < p.Manifest.StartHeight || height > p.Manifest.EndHeight {
		return nil, ErrPreparedInputNotFound
	}
	r, err := a.pinnedReplay(batch, height)
	if err != nil {
		return nil, err
	}
	if err := a.checkReplayHash(p, r); err != nil {
		return nil, err
	}

	return r, nil
}

// Authenticate the ordered pins against the Manifest once per cached Batch.
// A read always checks the current object's hash, including after a repair.
func (a *Archive) checkReplayHash(p Prepared, r *preparedReplay) error {
	a.replayMu.Lock()
	defer a.replayMu.Unlock()
	m := p.Manifest
	if hashes, ok := a.replayHashes.Get(p.ID); ok {
		if hashes[r.Header().Height-m.StartHeight] != r.RecordHash() {
			return errUnusableArtifact
		}
		return nil
	}
	hashes := make([]protocol.PublicRecordHash, m.EndHeight-m.StartHeight+1)
	sum := m.InitialReplayCommitment()
	for i := range hashes {
		h := m.StartHeight + uint64(i)
		hash := r.RecordHash()
		if h != r.Header().Height {
			raw, err := a.pinnedInput(p.ID, h, ReplayInput)
			if err != nil {
				return err
			}
			hash, err = protocol.HashPublicRecord(h, raw)
			if err != nil {
				return errUnusableArtifact
			}
		}
		hashes[i] = hash
		sum = appendReplayHash(sum, hash)
	}
	if sum != m.ReplayCommitment {
		return errUnusableArtifact
	}
	a.replayHashes.Add(p.ID, hashes)
	return nil
}

type preparedReplay struct {
	protocol.PublicReplay
	raw []byte
}

// The caller holds the handoff lock across the replay and its detached inputs.
func (a *Archive) pinnedReplay(batch common.Hash, height uint64) (*preparedReplay, error) {
	raw, err := a.pinnedInput(batch, height, ReplayInput)
	if err != nil {
		return nil, err
	}
	p, err := protocol.DecodePublicReplay(raw)
	if err != nil || p.Header().Height != height {
		return nil, errUnusableArtifact
	}
	r := &preparedReplay{PublicReplay: p, raw: raw}
	return r, nil
}

// openArchive uses geth Pebble. Get returns a fresh copy, independent of
// the closer. Transfer that buffer only to the immutable native replay.
func (a *Archive) pinnedCandidate(batch common.Hash, r protocol.PublicReplay) (protocol.NativeReplay, error) {
	if r.Kind() != protocol.InvalidPayload {
		return protocol.NativeReplay{}, ErrPreparedInputNotFound
	}
	data, err := a.pinnedInput(batch, r.Header().Height, InvalidCandidateInput)
	if errors.Is(err, ErrPreparedInputNotFound) {
		return protocol.NativeReplay{}, errUnusableArtifact
	}
	if err != nil {
		return protocol.NativeReplay{}, err
	}
	f, err := r.OpenNativeOwned(data)
	if err != nil {
		return protocol.NativeReplay{}, errors.Join(errUnusableArtifact, err)
	}
	return f, nil
}

func (a *Archive) pinnedWitness(batch common.Hash, kind ProverInputKind, r *preparedReplay) ([]byte, error) {
	if kind == InvalidCandidateInput {
		f, err := a.pinnedCandidate(batch, r.PublicReplay)
		if err != nil {
			return nil, err
		}
		return f.AppendOriginal(nil), nil
	}
	data, err := a.pinnedInput(batch, r.Header().Height, kind)
	if errors.Is(err, ErrPreparedInputNotFound) {
		return nil, errUnusableArtifact
	}
	if err != nil {
		return nil, err
	}
	switch kind {
	case SignatureInput:
		if !matchesSidecar(data, r.RecordHash(), r.Body().SignatureCount()) {
			return nil, errUnusableArtifact
		}
	case SignerKeysInput:
		var keys []protocol.SigningKey
		if protocol.UnmarshalSSZ(&keys, data) != nil || len(keys) != r.Body().SignatureCount() {
			return nil, errUnusableArtifact
		}
		c := r.Body().BuildContext()
		network := protocol.NetworkInstanceID(c.NetworkInstanceID)
		if keys[len(keys)-1].ID(network) != c.ValidatorKeyID {
			return nil, errUnusableArtifact
		}
		if a, ok := r.Body().Auction(); ok && keys[0].ID(network) != a.Winner.Bid.SequencerKeyID {
			return nil, errUnusableArtifact
		}
	default:
		return nil, ErrPreparedInputNotFound
	}
	return data, nil
}

func matchesSidecar(data []byte, hash protocol.PublicRecordHash, count int) bool {
	var s protocol.SignatureSidecar
	return protocol.UnmarshalSSZ(&s, data) == nil && s.RecordHash == hash && len(s.Signatures) == count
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
	if kind == SignatureInput || kind == InvalidCandidateInput {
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
	replay, err := record.PublicReplay()
	if err != nil {
		return err
	}
	raw, err := replay.MarshalSSZ()
	if err != nil {
		return err
	}
	hash := replay.RecordHash()
	sidecar, err := protocol.MarshalSSZ(&protocol.SignatureSidecar{RecordHash: hash, Signatures: record.RawSignatures(), KeyRevealWitnesses: record.KeyRevealWitnesses})
	if err != nil {
		return err
	}
	keys, err := protocol.MarshalSSZ(&record.SignerKeys)
	if err != nil {
		return err
	}
	if replay.Kind() == protocol.InvalidPayload {
		if err := a.pinInput(tx, proverInputRef(batch, height, InvalidCandidateInput), InvalidCandidateInput, record.OriginalInput, previouslyFrozen); err != nil {
			return err
		}
	}
	for _, input := range []struct {
		kind ProverInputKind
		data []byte
	}{{ReplayInput, raw}, {SignatureInput, sidecar}, {SignerKeysInput, keys}} {
		if err := a.pinInput(tx, proverInputRef(batch, height, input.kind), input.kind, input.data, previouslyFrozen); err != nil {
			return err
		}
	}
	return nil
}

// Preserve a prior signature for the same record even if the source signed
// it again. Missing objects still require the exact original preimage.
func (a *Archive) pinInput(tx ethdb.Batch, pin []byte, kind ProverInputKind, data []byte, previouslyFrozen bool) error {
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
			var sidecar protocol.SignatureSidecar
			if kind == SignatureInput && protocol.UnmarshalSSZ(&sidecar, data) == nil && matchesSidecar(original, sidecar.RecordHash, len(sidecar.Signatures)) {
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

func candidatePrefix(start uint64) []byte { return binary.BigEndian.AppendUint64([]byte{'s'}, start) }

// Seek directly to the longest allowed range. Different encodings of the
// same range have distinct IDs and independent custody.
func (p Prepared) candidateKey() []byte {
	key := binary.BigEndian.AppendUint64(candidatePrefix(p.Manifest.StartHeight), ^p.Manifest.EndHeight)
	return append(key, p.ID[:]...)
}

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
// compression setting survives loss of the metadata and its original PreparedAt.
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
	if _, err = RecoverIndexedBatch(m, blobs, hashes, schedule, active.Opening.ParentPublishedAnchorRoot); err != nil {
		return Prepared{}, err
	}
	previouslyFrozen, err := a.checkFreeze(id, parent)
	if err != nil {
		if errors.Is(err, ErrPreparedInputReleased) || errors.Is(err, errUnusableArtifact) {
			return Prepared{}, a.rejectDuplicate(err)
		}
		return Prepared{}, err
	}
	intent := pendingFreeze{Prepared: p, Target: active.Target, KeepSelection: active.keepSelection}
	b, err := json.Marshal(intent)
	if err != nil {
		return Prepared{}, err
	}
	tx := a.db.NewBatch()
	defer tx.Close()
	if !previouslyFrozen {
		mode := byte(codecNone)
		if active.Compress {
			mode = byte(codecZstd)
		}
		if err := tx.Put(objectKey('c', id), []byte{mode}); err != nil {
			return Prepared{}, err
		}
	}
	for h := m.StartHeight; ; h++ {
		witness, err := a.db.Get(recordKey(h))
		if err != nil {
			return Prepared{}, fmt.Errorf("signature witness H%d: %w", h, err)
		}
		if err := a.stageProverInputs(tx, id, h, witness, previouslyFrozen); err != nil {
			if previouslyFrozen && errors.Is(err, errUnusableArtifact) {
				return Prepared{}, a.rejectDuplicate(err)
			}
			return Prepared{}, err
		}
		if h == m.EndHeight {
			break
		}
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
	return a.publishPrepared(intent, blobs)
}

// Verify what actually survived the sync. The live writer already authenticated
// the packed bytes. After restart only the Manifest's ordered KZG hashes remain.
func (a *Archive) checkStoredFreeze(p Prepared, original []kzg4844.Blob) error {
	if err := a.checkStoredCarrier(p, original); err != nil {
		return err
	}
	return a.checkPinnedInputs(p, nil)
}

func (a *Archive) checkStoredCarrier(p Prepared, original []kzg4844.Blob) error {
	if err := p.checkCarrier(); err != nil {
		return err
	}
	if _, err := a.readOpening(p); err != nil {
		return err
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
	return nil
}

// publishPrepared completes a durable freeze, including one interrupted by restart.
// The caller owns the handoff lock or has exclusive access during OpenArchive.
func (a *Archive) publishPrepared(intent pendingFreeze, original []kzg4844.Blob) (Prepared, error) {
	p := intent.Prepared
	if a.handoffErr = a.checkStoredFreeze(p, original); a.handoffErr != nil {
		return Prepared{}, a.handoffErr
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
	if err = tx.Put(p.candidateKey(), nil); err != nil {
		return Prepared{}, err
	}
	if err = retainTask(tx, p, intent.Target, intent.KeepSelection); err != nil {
		return Prepared{}, err
	}
	if err = clearCollection(tx); err != nil {
		return Prepared{}, err
	}
	if err = tx.Write(); err != nil {
		return Prepared{}, err
	}
	a.handoffErr = a.db.SyncKeyValue()
	return p, a.handoffErr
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
func (a *Archive) rejectDuplicate(reason error) error {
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
	return reason
}

// CoveredHead walks only the selected contiguous frozen tasks. The caller supplies
// the authenticated settlement anchor and local jointly installed source heads.
func (a *Archive) CoveredHead(anchor protocol.Head, target SettlementTarget, schedule protocol.Schedule, installed func(uint64) (protocol.Head, error)) (protocol.Head, error) {
	return a.WalkCovered(anchor, target, schedule, installed, nil)
}

// WalkCovered reports complete, verified extensions of an installed cursor.
func (a *Archive) WalkCovered(anchor protocol.Head, target SettlementTarget, schedule protocol.Schedule, installed func(uint64) (protocol.Head, error), visit func(Prepared, protocol.Head)) (protocol.Head, error) {
	local, err := installed(anchor.H)
	if err != nil {
		return anchor, err
	}
	if local != anchor {
		return anchor, fmt.Errorf("settlement anchor differs from installed history at %d", anchor.H)
	}
	for anchor.H != math.MaxUint64 {
		p, ok, err := a.selected(anchor, taskSlot(anchor.H+1, target))
		if err != nil || !ok {
			return anchor, err
		}
		next, err := installed(p.Manifest.EndHeight)
		if err != nil {
			return anchor, err
		}
		if next.H != p.Manifest.EndHeight || next.BlockID != p.Manifest.LastBlockID {
			return anchor, nil
		}
		if err = a.verifyFrozen(p, schedule); err != nil {
			if errors.Is(err, errUnusableArtifact) {
				return anchor, nil
			}
			return anchor, err
		}
		if visit != nil {
			visit(p, next)
		}
		anchor = next
	}
	return anchor, errors.New("height exhausted")
}

func (a *Archive) verifyFrozen(p Prepared, schedule protocol.Schedule) error {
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
	records, err := RecoverBatch(p.Manifest, blobs, schedule, o.ParentPublishedAnchorRoot)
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
func (a *Archive) checkPinnedInputs(p Prepared, records []protocol.PublicReplay) error {
	m := p.Manifest
	sum := m.InitialReplayCommitment()
	for h := m.StartHeight; ; h++ {
		r, err := a.pinnedReplay(p.ID, h)
		if err != nil {
			return fmt.Errorf("prepared replay H%d: %w", h, err)
		}
		if h == m.StartHeight && (r.Body().BuildContext().Parent != p.Parent || r.Header().NetworkInstanceID != m.NetworkInstanceID) {
			return errUnusableArtifact
		}
		if records == nil {
			sum = appendReplayHash(sum, r.RecordHash())
		} else if !records[h-m.StartHeight].Equal(r.PublicReplay) {
			return errUnusableArtifact
		}
		kinds := []ProverInputKind{SignatureInput, SignerKeysInput}
		if r.Kind() == protocol.InvalidPayload {
			kinds = append(kinds, InvalidCandidateInput)
		}
		for _, kind := range kinds {
			_, err := a.pinnedWitness(p.ID, kind, r)
			if errors.Is(err, ErrPreparedInputNotFound) || errors.Is(err, ErrPreparedInputReleased) {
				err = errUnusableArtifact
			}
			if err != nil {
				return fmt.Errorf("prepared batch %s H%d %s: %w", p.ID, h, kind.Part(), err)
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

func (a *Archive) repairCompression(id common.Hash) (bool, error) {
	if err := a.checkWitnessOpen(id); err != nil {
		return false, err
	}
	mode, err := a.readInputKey(objectKey('c', id))
	if err != nil && !errors.Is(err, ErrPreparedInputNotFound) {
		return false, err
	}
	if len(mode) != 1 || mode[0] > byte(codecZstd) {
		return false, errUnusableArtifact
	}
	return mode[0] == byte(codecZstd), nil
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

// Repair in isolation: a different collection deadline, compression preference
// or target must never change a frozen task or displace a durable collection.
func (a *Archive) repair(ctx context.Context, p Prepared, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error)) error {
	compress, err := a.repairCompression(p.ID)
	if err != nil {
		return err
	}
	tx := a.db.NewBatch()
	defer tx.Close()
	var o genesis.PublishedOpening
	opening := func() (common.Hash, error) {
		o, err = a.repairOpening(ctx, p, policy)
		return o.ParentPublishedAnchorRoot, err
	}
	batch := batchStream{previous: replayLink{parent: p.Parent}}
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
		in, err := batch.admit(h, wire, schedule, true, opening, func(plan common.Hash) ([]byte, error) {
			return policy.repairAnchor(ctx, h, plan)
		})
		if err != nil {
			return err
		}
		if in == nil {
			return errUnusableArtifact
		}
		if _, err = batch.commit(in, compress); err != nil {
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
	return a.matchParent(parent, common.BytesToHash(id))
}

func (a *Archive) matchParent(parent protocol.Head, id common.Hash) (Prepared, bool, error) {
	p, err := a.Get(id)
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
