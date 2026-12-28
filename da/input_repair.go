package da

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

// NativeReader fetches the full, unsigned historical record from one fixed peer.
type NativeReader func(context.Context, protocol.ReplayRecord) (*protocol.ReplayRecord, error)

// RepairInvalidCandidate opens the exclusive archive before freeze recovery.
// Only an existing pin can be repaired. The ordinary writable open performs
// the final publication and cleanup, including after an interrupted repair.
func RepairInvalidCandidate(ctx context.Context, dir string, id common.Hash, h uint64, fetch NativeReader) error {
	a, err := openArchive(dir, false, false)
	if err != nil {
		return err
	}
	if err = errors.Join(a.repairInvalid(ctx, id, h, fetch), a.Close()); err != nil {
		return fmt.Errorf("prepared batch %s H%d %s: %w", id, h, InvalidCandidateInput.Part(), err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		return err
	}
	return a.Close()
}

func (a *Archive) repairInvalid(ctx context.Context, id common.Hash, h uint64, fetch NativeReader) error {
	if err := a.checkWitnessOpen(id); err != nil {
		return err
	}
	pending, err := a.db.Has([]byte(sealingKey))
	if err != nil {
		return err
	}
	var p Prepared
	if pending {
		raw, err := a.db.Get([]byte(sealingKey))
		if err != nil {
			return err
		}
		var intent pendingFreeze
		if err := json.Unmarshal(raw, &intent); err != nil {
			return err
		}
		p = intent.Prepared
	} else {
		p, err = a.prepared(id)
		if err != nil {
			return err
		}
	}
	if p.ID != id || h < p.Manifest.StartHeight || h > p.Manifest.EndHeight {
		return ErrPreparedInputNotFound
	}
	if err := a.checkStoredCarrier(p, nil); err != nil {
		return err
	}
	r, err := a.pinnedReplay(id, h)
	if err != nil {
		return err
	}
	if !r.PublicOnly() {
		return ErrPreparedInputNotFound
	}
	if err := a.checkReplayHash(p, r); err != nil {
		return err
	}
	pin := proverInputRef(id, h, InvalidCandidateInput)
	ref, err := a.readInputKey(pin)
	if err != nil || len(ref) != common.HashLength {
		return errors.Join(err, errors.New("original frozen input reference required"))
	}
	if _, err := a.pinnedWitness(id, InvalidCandidateInput, r); err == nil {
		return a.checkPinnedInputs(p, nil)
	} else if !errors.Is(err, errUnusableArtifact) {
		return err
	}
	original, err := a.repairOriginal(ctx, r, pending, fetch)
	if err != nil {
		return err
	}
	if _, err := r.WithCandidate(original); err != nil {
		return err
	}
	tx := a.db.NewBatch()
	defer tx.Close()
	if err := a.pinInput(tx, pin, InvalidCandidateInput, original, true); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Write(); err != nil {
		return err
	}
	if err := a.db.SyncKeyValue(); err != nil {
		return err
	}
	got, err := a.pinnedWitness(id, InvalidCandidateInput, r)
	if err != nil || !bytes.Equal(got, original) {
		return errors.Join(err, errUnusableArtifact)
	}
	return a.checkPinnedInputs(p, nil)
}

// An unpublished intent owns its staged signed record. After publication
// only an authorized Archive can supply a replacement.
func (a *Archive) repairOriginal(ctx context.Context, r *preparedReplay, pending bool, fetch NativeReader) ([]byte, error) {
	if pending {
		raw, err := a.db.Get(recordKey(r.Header.Height))
		if err != nil {
			return nil, err
		}
		record, err := protocol.DecodeRecord(raw)
		if err != nil {
			return nil, err
		}
		full, err := record.ReplayInputs()
		if err != nil || !full.EqualPublic(&r.ReplayRecord) {
			return nil, errors.Join(err, errUnusableArtifact)
		}
		return record.OriginalInput, nil
	}
	if fetch == nil {
		return nil, errors.New("authorized native archive required")
	}
	full, err := fetch(ctx, r.ReplayRecord)
	if err != nil {
		return nil, err
	}
	if full == nil || full.PublicOnly() || !full.EqualPublic(&r.ReplayRecord) {
		return nil, errUnusableArtifact
	}
	return full.OriginalInput, nil
}
