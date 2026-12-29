package da

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
)

// Each target owns its Prepared witness until its custodian closes that task.
const preparedPinPrefix byte = 'y'
const inputOwnerPrefix byte = 'u'
const releasedInputPrefix byte = 'x'

var ErrPreparedInputReleased = errors.New("prepared signing witness retired")

func (a *Archive) checkWitnessOpen(id common.Hash) error {
	closed, err := a.db.Has(objectKey(releasedInputPrefix, id))
	if err != nil {
		return err
	}
	if closed {
		return ErrPreparedInputReleased
	}
	return nil
}

func (a *Archive) inputOwners(id common.Hash) (map[string]bool, error) {
	owners := make(map[string]bool)
	prefix := objectKey(inputOwnerPrefix, id)
	it := a.db.NewIterator(prefix, nil)
	defer it.Release()
	for it.Next() {
		if len(it.Value()) != 0 && len(it.Value()) != common.HashLength {
			return nil, errUnusableArtifact
		}
		owners[string(it.Key()[len(prefix):])] = len(it.Value()) == 0
	}
	return owners, it.Error()
}

func (a *Archive) selectPreparedTask(p Prepared, active collection, selected bool) error {
	target := active.Target
	a.handoff.Lock()
	defer a.handoff.Unlock()
	if a.handoffErr != nil {
		return a.handoffErr
	}
	if selected {
		key := append(objectKey(inputOwnerPrefix, p.ID), target.Key()...)
		v, err := a.readInputKey(key)
		if err == nil && len(v) == 0 {
			return nil
		}
		if err != nil && !errors.Is(err, ErrPreparedInputNotFound) {
			return err
		}
	}
	tx := a.db.NewBatch()
	defer tx.Close()
	if err := retainTask(tx, p, target, false); err != nil {
		return err
	}
	if !active.First.IsZero() {
		// The adopted task and its custody must replace the matching prefix atomically.
		if err := clearCollection(tx); err != nil {
			return err
		}
	}
	if a.handoffErr = tx.Write(); a.handoffErr != nil {
		return a.handoffErr
	}
	a.handoffErr = a.db.SyncKeyValue()
	return a.handoffErr
}

func retainTask(tx ethdb.Batch, p Prepared, target SettlementTarget, keepSelection bool) error {
	if err := tx.Put(append(objectKey(inputOwnerPrefix, p.ID), target.Key()...), nil); err != nil || keepSelection {
		return err
	}
	return tx.Put(taskSlot(p.Manifest.StartHeight, target), p.ID[:])
}

// ComparePrepared runs inside each independent recovery workspace. A caller
// cannot close a task with a watermark or the last settlement's manifests alone.
type ReplayReader func(uint64) (protocol.PublicReplay, error)
type InstalledNativeReader func(uint64) (protocol.NativeReplay, error)
type ComparePrepared func(domain string, parent protocol.Head, read ReplayReader) error
type PreparedAudit func(Prepared, ComparePrepared) (RecoveryCoverage, error)
type OpenNativeArchives func(context.Context) (map[string]NativeReader, func() error, error)

// ReleasePreparedInputs serializes ownership changes across the checks.
// Readers remain available until the atomic retirement commit.
func (a *Archive) ReleasePreparedInputs(ctx context.Context, id common.Hash, target SettlementTarget, installed InstalledNativeReader, audit PreparedAudit, open OpenNativeArchives) error {
	a.writer.Lock()
	defer a.writer.Unlock()
	p, err := a.Get(id)
	if err != nil {
		return err
	}
	owners, err := a.inputOwners(p.ID)
	if err != nil {
		return err
	}
	active, found := owners[target.Key()]
	if !found {
		return errors.New("settlement target does not own this batch")
	}
	if !active {
		released, err := a.db.Has(objectKey(releasedInputPrefix, id))
		if err != nil || !released {
			return err
		}
		return a.compactInputObjects()
	}
	pins := a.db.NewIterator(objectKey(preparedPinPrefix, id), nil)
	pinned := pins.Next()
	err = pins.Error()
	pins.Release()
	if err != nil || pinned {
		return errors.Join(err, errors.New("prepared signing witness pinned"))
	}
	if audit == nil || installed == nil {
		return errors.New("missing archive comparison")
	}
	heights, coverage, err := a.compareRecoveryDomains(ctx, p, installed, audit)
	if err != nil {
		return err
	}
	originals, err := a.checkNativeCopies(ctx, p, heights, open)
	if err != nil {
		return err
	}
	return a.retireOwner(ctx, p, target, owners, installed, coverage, originals)
}

// Each domain must independently enumerate the same invalid heights from P.
// Compare every height even when the Prepared and Accepted boundaries differ.
func (a *Archive) compareRecoveryDomains(ctx context.Context, p Prepared, installed InstalledNativeReader, audit PreparedAudit) ([]uint64, RecoveryCoverage, error) {
	id := p.ID
	compared := make(map[string][]uint64)
	coverage, err := audit(p, func(domain string, parent protocol.Head, read ReplayReader) error {
		if _, seen := compared[domain]; seen || domain == "" || parent != p.Parent || read == nil {
			return errors.New("duplicate archive or different Prepared parent")
		}
		var invalid []uint64
		for h := p.Manifest.StartHeight; ; h++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			local, err := installed(h)
			if err != nil {
				return err
			}
			remote, err := read(h)
			if err != nil {
				return err
			}
			frozen, err := a.pinnedReplay(id, h)
			if err != nil || !local.Public().Equal(remote) || !remote.Equal(frozen.PublicReplay) {
				return errors.Join(err, fmt.Errorf("%w: %s differs from Prepared at H%d", errUnusableArtifact, domain, h))
			}
			if frozen.Kind() == protocol.InvalidPayload {
				invalid = append(invalid, h)
			}
			if h == p.Manifest.EndHeight {
				break
			}
		}
		compared[domain] = invalid
		return nil
	})
	if err != nil {
		return nil, RecoveryCoverage{}, err
	}
	manifests, accepted, domains := coverage.Settlement()
	first, one := compared[domains[0]]
	second, two := compared[domains[1]]
	if accepted == (common.Hash{}) || len(manifests) == 0 || manifests.Last().NetworkInstanceID != p.Manifest.NetworkInstanceID || p.Manifest.EndHeight > manifests.Last().EndHeight ||
		!one || !two || domains[0] == domains[1] || len(compared) != 2 || !slices.Equal(first, second) {
		return nil, RecoveryCoverage{}, errors.New("incomplete independent coverage of Prepared range")
	}
	return first, coverage, nil
}

// The caller still owns writer. Drain private readers before rechecking the
// exact objects which will lose an owner in this batch.
func (a *Archive) retireOwner(ctx context.Context, p Prepared, target SettlementTarget, owners map[string]bool, installed InstalledNativeReader, coverage RecoveryCoverage, originals map[uint64]common.Hash) error {
	id := p.ID
	a.handoff.Lock()
	defer a.handoff.Unlock()
	if a.handoffErr != nil {
		return a.handoffErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := a.prepared(id)
	if err != nil || current.Parent != p.Parent || current.Manifest != p.Manifest {
		return errors.Join(err, errUnusableArtifact)
	}
	candidates, err := a.matchedWitnessObjects(ctx, p, installed, originals)
	if err != nil {
		return err
	}
	tx := a.db.NewBatch()
	defer tx.Close()
	if err := tx.Put(append(objectKey(inputOwnerPrefix, id), target.Key()...), coverage.accepted[:]); err != nil {
		return err
	}
	other := false
	for owner, open := range owners {
		if open && owner != target.Key() {
			other = true
			break
		}
	}
	if !other {
		if err := a.releaseUnsharedInputs(ctx, tx, id, candidates); err != nil {
			return err
		}
		if err := tx.Put(objectKey(releasedInputPrefix, id), coverage.accepted[:]); err != nil {
			return err
		}
		if err := tx.Delete(p.candidateKey()); err != nil {
			return err
		}
	}
	// The last history read or shared-object scan can outlast the audit.
	if err := coverage.CheckPolicy(); err != nil {
		return err
	}
	// Once Write starts, always finish the durability step.
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.handoffErr = tx.Write(); a.handoffErr != nil {
		return a.handoffErr
	}
	a.handoffErr = a.db.SyncKeyValue()
	if a.handoffErr != nil {
		return a.handoffErr
	}
	if !other && len(candidates) > 0 {
		return a.compactInputObjects()
	}
	return nil
}

func (a *Archive) compactInputObjects() error { return a.db.Compact([]byte{'o'}, []byte{'o' + 1}) }

func (a *Archive) matchedWitnessObjects(ctx context.Context, p Prepared, installed InstalledNativeReader, originals map[uint64]common.Hash) (map[common.Hash]bool, error) {
	candidates := make(map[common.Hash]bool)
	sum := p.Manifest.InitialReplayCommitment()
	for h := p.Manifest.StartHeight; ; h++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, err := installed(h)
		if err != nil {
			return nil, err
		}
		raw, err := r.Public().MarshalSSZ()
		if err != nil {
			return nil, err
		}
		frozen, err := a.pinnedInput(p.ID, h, ReplayInput)
		if err != nil || !bytes.Equal(frozen, raw) {
			return nil, errors.Join(err, errors.New("prepared input differs from recovered finalized history"))
		}
		if r.Public().Kind() == protocol.InvalidPayload {
			ref, err := a.readInputKey(proverInputRef(p.ID, h, InvalidCandidateInput))
			if err != nil || len(ref) != common.HashLength || common.Hash(ref) != originals[h] {
				return nil, errors.Join(err, errors.New("unverified invalid candidate reference"))
			}
			if _, err := a.readInputObject(InvalidCandidateInput, common.Hash(ref)); err != nil {
				return nil, err
			}
			candidates[common.Hash(ref)] = true
		}
		ref, err := a.readInputKey(proverInputRef(p.ID, h, SignatureInput))
		if err != nil || len(ref) != common.HashLength {
			return nil, errors.Join(err, errUnusableArtifact)
		}
		// Only reclaim a signing object bound to this exact finalized replay.
		id := common.Hash(ref)
		sidecar, err := a.readInputObject(SignatureInput, id)
		if err != nil {
			return nil, err
		}
		hash := r.Public().RecordHash()
		if !matchesSidecar(sidecar, hash, r.Public().Body().SignatureCount()) {
			return nil, errUnusableArtifact
		}
		sum = appendReplayHash(sum, hash)
		candidates[id] = true
		if h == p.Manifest.EndHeight {
			break
		}
	}
	if sum != p.Manifest.ReplayCommitment {
		return nil, errUnusableArtifact
	}
	return candidates, nil
}

// PendingCandidates reports logical bytes for the entire open archive. Use
// the small public descriptors so a failed release does not reread all
// originals. A private object shared by several Batches counts only once.
func (a *Archive) PendingCandidates(ctx context.Context) (first, size uint64, err error) {
	a.writer.Lock()
	defer a.writer.Unlock()
	seen := make(map[common.Hash]bool)
	err = a.visitLiveWitnesses(ctx, func(batch common.Hash, h uint64, kind ProverInputKind, ref common.Hash) error {
		if kind != InvalidCandidateInput {
			return nil
		}
		if first == 0 || first > h {
			first = h
		}
		if seen[ref] {
			return nil
		}
		r, err := a.pinnedReplay(batch, h)
		if err != nil {
			return err
		}
		auction, ok := r.Body().Auction()
		if !ok || r.Kind() != protocol.InvalidPayload {
			return errUnusableArtifact
		}
		size += auction.Winner.Descriptor.OriginalByteLength
		seen[ref] = true
		return nil
	})
	return first, size, err
}

func (a *Archive) visitLiveWitnesses(ctx context.Context, visit func(common.Hash, uint64, ProverInputKind, common.Hash) error) error {
	it := a.db.NewIterator([]byte{'w'}, nil)
	defer it.Release()
	var previous common.Hash
	var released bool
	for it.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		k := it.Key()
		if len(k) != 1+common.HashLength+8+1 || len(it.Value()) != common.HashLength {
			return errUnusableArtifact
		}
		kind := ProverInputKind(k[len(k)-1])
		if kind != SignatureInput && kind != InvalidCandidateInput {
			continue
		}
		batch := common.Hash(k[1 : 1+common.HashLength])

		if previous != batch {
			var err error
			released, err = a.db.Has(objectKey(releasedInputPrefix, batch))
			if err != nil {
				return err
			}
			previous = batch
		}
		if !released {
			h := binary.BigEndian.Uint64(k[1+common.HashLength:])
			if err := visit(batch, h, kind, common.Hash(it.Value())); err != nil {
				return err
			}
		}
	}
	return it.Error()
}

func (a *Archive) releaseUnsharedInputs(ctx context.Context, tx ethdb.Batch, id common.Hash, candidates map[common.Hash]bool) error {
	if err := a.visitLiveWitnesses(ctx, func(batch common.Hash, _ uint64, _ ProverInputKind, ref common.Hash) error {
		if batch != id {
			delete(candidates, ref)
		}
		return nil
	}); err != nil {
		return err
	}
	for ref := range candidates {
		if err := tx.Delete(objectKey('o', ref)); err != nil {
			return err
		}
	}
	return nil
}

// SetPreparedWitnessPin registers or releases one independent consumer's duty.
// A successful pin covers all signatures and invalid candidates in the Batch.
func (a *Archive) SetPreparedWitnessPin(id, owner common.Hash, hold bool) error {
	a.writer.Lock()
	defer a.writer.Unlock()
	a.handoff.Lock()
	defer a.handoff.Unlock()
	if a.handoffErr != nil {
		return a.handoffErr
	}
	if owner == (common.Hash{}) {
		return errors.New("empty prepared witness pin owner")
	}
	key := append(objectKey(preparedPinPrefix, id), owner[:]...)
	p, err := a.prepared(id)
	if err != nil {
		return err
	}
	if hold {
		sum := p.Manifest.InitialReplayCommitment()
		for h := p.Manifest.StartHeight; ; h++ {
			r, err := a.pinnedReplay(id, h)
			if err != nil {
				return err
			}
			if r.Kind() == protocol.InvalidPayload {
				if _, err := a.pinnedWitness(id, InvalidCandidateInput, r); err != nil {
					return err
				}
			}
			if _, err := a.pinnedWitness(id, SignatureInput, r); err != nil {
				return err
			}
			sum = appendReplayHash(sum, r.RecordHash())
			if h == p.Manifest.EndHeight {
				break
			}
		}
		if sum != p.Manifest.ReplayCommitment {
			return errUnusableArtifact
		}
		if err := a.db.Put(key, nil); err != nil {
			return err
		}
	} else if err := a.db.Delete(key); err != nil {
		return err
	}
	a.handoffErr = a.db.SyncKeyValue()
	return a.handoffErr
}

// Both pinned peers must return every full native record. Keep only the
// checked references for the final write, never a reusable authorization.
func (a *Archive) checkNativeCopies(ctx context.Context, p Prepared, heights []uint64, open OpenNativeArchives) (_ map[uint64]common.Hash, err error) {
	if len(heights) == 0 {
		return nil, nil
	}
	if open == nil {
		return nil, fmt.Errorf("two native Archives required from H%d", heights[0])
	}
	readers, closePeers, err := open(ctx)
	if err != nil {
		return nil, fmt.Errorf("native Archives from H%d: %w", heights[0], err)
	}
	defer func() { err = errors.Join(err, closePeers()) }()
	if len(readers) != 2 {
		return nil, errors.New("two independent native Archives required")
	}
	refs := make(map[uint64]common.Hash, len(heights))
	for peer, fetch := range readers {
		if peer == "" || fetch == nil {
			return nil, errors.New("missing Archive identity")
		}
		for _, h := range heights {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			ref, err := a.verifyNativeCopy(ctx, p.ID, h, peer, fetch)
			if err != nil {
				return nil, err
			}
			if prior, ok := refs[h]; ok && prior != ref {
				return nil, errUnusableArtifact
			}
			refs[h] = ref
		}
	}
	return refs, nil
}

func (a *Archive) verifyNativeCopy(ctx context.Context, id common.Hash, h uint64, peer string, fetch NativeReader) (common.Hash, error) {
	r, err := a.pinnedReplay(id, h)
	if err != nil {
		return common.Hash{}, err
	}
	pin, err := a.readInputKey(proverInputRef(id, h, InvalidCandidateInput))
	if err != nil || len(pin) != common.HashLength {
		return common.Hash{}, errors.Join(err, errUnusableArtifact)
	}
	original, err := a.pinnedWitness(id, InvalidCandidateInput, r)
	if err != nil {
		return common.Hash{}, err
	}
	full, err := fetch(ctx, r.PublicReplay)
	if err != nil || full == nil || !full.Public().Equal(r.PublicReplay) || !full.EqualOriginal(original) {
		return common.Hash{}, errors.Join(err, fmt.Errorf("Archive %s missing or mismatched invalid candidate at H%d", peer, h))
	}
	return common.Hash(pin), nil
}
