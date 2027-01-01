package da

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"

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

func (a *Archive) inputOwners(p Prepared) (map[string]bool, error) {
	owners := make(map[string]bool)
	prefix := objectKey(inputOwnerPrefix, p.ID)
	it := a.db.NewIterator(prefix, nil)
	for it.Next() {
		if len(it.Value()) != 0 && len(it.Value()) != common.HashLength {
			it.Release()
			return nil, errUnusableArtifact
		}
		owners[string(it.Key()[len(prefix):])] = len(it.Value()) == 0
	}
	err := it.Error()
	it.Release()
	if err != nil || len(owners) > 0 {
		return owners, err
	}
	// Older freezes recorded only the latest selection for each target and
	// start. A superseded selection may still own the older batch.
	prefix = binary.BigEndian.AppendUint64([]byte{'t'}, p.Manifest.StartHeight)
	it = a.db.NewIterator(prefix, nil)
	defer it.Release()
	for it.Next() {
		owners[string(it.Key()[len(prefix):])] = true
	}
	return owners, it.Error()
}

type selectionAction uint8

const (
	selectTask selectionAction = iota
	renewTask
	consumeCollection
)

func (a *Archive) selectPreparedTask(p Prepared, target SettlementTarget, action selectionAction) error {
	a.handoff.Lock()
	defer a.handoff.Unlock()
	if a.handoffErr != nil {
		return a.handoffErr
	}
	if action == renewTask {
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
	if err := a.retainInputs(tx, p, target, true); err != nil {
		return err
	}
	if action == consumeCollection {
		if err := clearCollection(tx); err != nil {
			return err
		}
	}
	if err := tx.Put(taskSlot(p.Manifest.StartHeight, target), p.ID[:]); err != nil {
		return err
	}
	if a.handoffErr = tx.Write(); a.handoffErr != nil {
		return a.handoffErr
	}
	a.handoffErr = a.db.SyncKeyValue()
	return a.handoffErr
}

func (a *Archive) retainInputs(tx ethdb.Batch, p Prepared, target SettlementTarget, existing bool) error {
	prefix := objectKey(inputOwnerPrefix, p.ID)
	if existing {
		owners, err := a.inputOwners(p)
		if err != nil {
			return err
		}
		for owner, active := range owners {
			if active {
				if err := tx.Put(append(bytes.Clone(prefix), owner...), nil); err != nil {
					return err
				}
			}
		}
	}
	if err := tx.Put(append(prefix, target.Key()...), nil); err != nil {
		return err
	}
	return a.checkWitnessOpen(p.ID)
}

// ReleasePreparedSignatures closes the caller's task on the supplied finalized
// history. The caller authenticates the recovery coverage and the local GC
// window. authorize must recheck current release permissions before commit.
func (a *Archive) ReleasePreparedSignatures(ctx context.Context, id common.Hash, target SettlementTarget, coverage RecoveryCoverage, installed func(uint64) (protocol.ReplayRecord, error), authorize func() error) error {
	a.writer.Lock()
	defer a.writer.Unlock()
	a.handoff.Lock()
	defer a.handoff.Unlock()
	if a.handoffErr != nil {
		return a.handoffErr
	}
	p, err := a.prepared(id)
	if err != nil {
		return err
	}
	s, accepted, _ := coverage.Settlement()
	if accepted == (common.Hash{}) || len(s) == 0 || s.Last().NetworkInstanceID != p.Manifest.NetworkInstanceID || p.Manifest.EndHeight > s.Last().EndHeight {
		return errors.New("prepared range outside recovered finalized prefix")
	}
	owners, err := a.inputOwners(p)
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
	candidates, err := a.matchedWitnessObjects(ctx, p, installed)
	if err != nil {
		return err
	}
	tx := a.db.NewBatch()
	defer tx.Close()
	other := false
	for owner, open := range owners {
		key := append(objectKey(inputOwnerPrefix, id), owner...)
		if owner == target.Key() {
			err = tx.Put(key, accepted[:])
		} else if open {
			other = true
			err = tx.Put(key, nil)
		}
		if err != nil {
			return err
		}
	}
	if !other {
		if err := a.releaseUnsharedInputs(ctx, tx, id, candidates); err != nil {
			return err
		}
		if err := tx.Delete(p.candidateKey()); err != nil {
			return err
		}
		if err := tx.Put(objectKey(releasedInputPrefix, id), accepted[:]); err != nil {
			return err
		}
	}
	return a.commitInputRelease(ctx, tx, authorize, !other && len(candidates) > 0)
}

// Replay matching and the search for shared signing objects can take time.
// Recheck approval before committing any changes to Prepared custody.
func (a *Archive) commitInputRelease(ctx context.Context, tx ethdb.Batch, authorize func() error, compact bool) error {
	if authorize == nil {
		return errors.New("missing Prepared release approval")
	}
	if err := authorize(); err != nil {
		return err
	}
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
	if compact {
		return a.compactInputObjects()
	}
	return nil
}

func (a *Archive) compactInputObjects() error { return a.db.Compact([]byte{'o'}, []byte{'o' + 1}) }

func (a *Archive) matchedWitnessObjects(ctx context.Context, p Prepared, installed func(uint64) (protocol.ReplayRecord, error)) (map[common.Hash]bool, error) {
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
		raw, err := protocol.MarshalSSZ(&r)
		if err != nil {
			return nil, err
		}
		ref, err := a.readInputKey(proverInputRef(p.ID, h, ReplayInput))
		if err != nil || len(ref) != common.HashLength {
			return nil, errors.Join(err, errUnusableArtifact)
		}
		frozen, err := a.readInputObject(ReplayInput, common.Hash(ref))
		if err != nil || !bytes.Equal(frozen, raw) {
			return nil, errors.Join(err, errors.New("prepared input differs from recovered finalized history"))
		}
		ref, err = a.readInputKey(proverInputRef(p.ID, h, SignatureInput))
		if err != nil || len(ref) != common.HashLength {
			return nil, errors.Join(err, errUnusableArtifact)
		}
		// Only reclaim a signing object bound to this exact finalized replay.
		id := common.Hash(ref)
		sidecar, err := a.readInputObject(SignatureInput, id)
		if err != nil {
			return nil, err
		}
		hash, err := protocol.ReplayRecordHash(h, raw)
		if err != nil || !matchesSidecar(sidecar, hash, &r) {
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

func (a *Archive) releaseUnsharedInputs(ctx context.Context, tx ethdb.Batch, id common.Hash, candidates map[common.Hash]bool) error {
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
		if ProverInputKind(k[len(k)-1]) != SignatureInput {
			continue
		}
		batch := common.Hash(k[1 : 1+common.HashLength])
		if batch == id {
			continue
		}
		if previous != batch {
			var err error
			released, err = a.db.Has(objectKey(releasedInputPrefix, batch))
			if err != nil {
				return err
			}
			previous = batch
		}
		if !released {
			delete(candidates, common.Hash(it.Value()))
		}
	}
	if err := it.Error(); err != nil {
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
// A successful pin covers every signature input in the exact Batch.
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
		if err := a.checkWitnessOpen(id); err != nil {
			return err
		}
		if err := a.checkPinnedInputs(p, nil); err != nil {
			return err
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
