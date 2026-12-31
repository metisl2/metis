package da

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

// ErrSelectedTailPending means the target still owns a selection whose
// installed tail is in the future. No replacement is ready for publication.
var ErrSelectedTailPending = errors.New("selected batch awaits installed tail")

var errPrefixMismatch = errors.New("candidate differs from durable collection")

// Never let an optional repair change which task this target already owns.
func (a *Archive) chooseFrozen(ctx context.Context, active *collection, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error), current *Prepared) (*Prepared, error) {
	if active.expired() {
		return nil, nil
	}
	probe := ctx
	if !active.First.IsZero() {
		var cancel context.CancelFunc
		probe, cancel = context.WithDeadline(ctx, active.Deadline)
		defer cancel()
	}
	choice, err := a.findFrozen(probe, active, schedule, policy, load, current)
	if active.expired() && (err == nil || errors.Is(err, context.DeadlineExceeded)) {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return choice, ctx.Err()
}

func (a *Archive) findFrozen(ctx context.Context, active *collection, schedule protocol.Schedule, policy CollectionPolicy, load func(context.Context, uint64) ([]byte, error), current *Prepared) (*Prepared, error) {
	selected := current
	if current != nil {
		if err := a.checkWitnessOpen(current.ID); err != nil {
			return nil, fmt.Errorf("selected batch %s: %w. Check the settlement target and Accepted anchor", current.ID, err)
		}
		// Selected retries are strict, even if repair needs signatures.
		ok, future, err := policy.tail(ctx, *current, load)
		if err != nil {
			return nil, err
		}
		if ok {
			return current, nil
		}
		if !future {
			current = nil
		}
	}
	if policy.InstalledHead == nil && policy.ReadInstalled == nil {
		return nil, nil
	}
	var pending, repairs []Prepared
	if current != nil && policy.WatchTail != nil && current.Manifest.EndHeight >= active.End && current.Manifest.EndHeight <= policy.Through {
		pending = append(pending, *current)
	}
	alternative, err := a.alternative(ctx, *active, schedule, policy, selected, &pending, &repairs)
	if err != nil {
		return nil, err
	}
	// Look for the nearest complete future tail before the final selected
	// probe. Checking KZG and the pins may itself outlast upstream catch-up.
	var watch uint64
	if alternative == nil {
		watch, err = a.nearestCompleteTail(ctx, *active, schedule, pending)
		if err != nil {
			return nil, err
		}
		// Arm the independent Header probe before a repair can block on
		// retired or unavailable signed inputs. The selected tail is
		// checked again below even if a repair made another task usable.
		if watch != 0 {
			policy.WatchTail(watch)
		}
		alternative, err = a.repairAlternative(ctx, *active, schedule, policy.ReadInstalled, repairs)
		if err != nil {
			return nil, err
		}
	}
	if current != nil {
		ok, future, err := policy.tail(ctx, *current, load)
		if err != nil {
			return nil, err
		}
		if ok {
			return current, nil
		}
		// A future tail is not proof of a different installed chain. A
		// shorter freeze may acquire custody but cannot take this slot.
		active.keepSelection = future
		if !future && watch == current.Manifest.EndHeight {
			policy.WatchTail(0)
		}
	}
	return alternative, nil
}

func (a *Archive) nearestCompleteTail(ctx context.Context, active collection, schedule protocol.Schedule, pending []Prepared) (uint64, error) {
	slices.SortFunc(pending, func(a, b Prepared) int { return cmp.Compare(a.Manifest.EndHeight, b.Manifest.EndHeight) })
	for _, p := range pending {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		err := a.verifyCandidate(p, schedule, active)
		if err == nil {
			return p.Manifest.EndHeight, nil
		}
		if !unusableCandidate(err) {
			return 0, err
		}
	}
	return 0, nil
}

func unusableCandidate(err error) bool {
	return errors.Is(err, errUnusableArtifact) || errors.Is(err, ErrPreparedInputReleased) || errors.Is(err, errPrefixMismatch)
}

func (a *Archive) alternative(ctx context.Context, active collection, schedule protocol.Schedule, policy CollectionPolicy, current *Prepared, pending, repairs *[]Prepared) (*Prepared, error) {
	parent := active.Parent
	prefix := candidatePrefix(parent.H + 1)
	it := a.db.NewIterator(prefix, binary.BigEndian.AppendUint64(nil, ^policy.Through))
	defer it.Release()
	for it.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := it.Key()[len(prefix):]
		if len(key) != 8+common.HashLength {
			return nil, errors.New("invalid prepared candidate key")
		}
		end := ^binary.BigEndian.Uint64(key)
		if end < active.End {
			break
		}
		id := common.Hash(key[8:])
		if current != nil && id == current.ID {
			continue
		}
		p, ok, err := a.matchParent(parent, id)
		if errors.Is(err, errUnusableArtifact) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !ok || p.Manifest.EndHeight != end {
			continue
		}
		ok, future, err := policy.tail(ctx, p, policy.ReadInstalled)
		if err != nil {
			return nil, err
		}
		if !ok {
			if future && policy.WatchTail != nil {
				*pending = append(*pending, p)
			}
			continue
		}
		err = a.verifyCandidate(p, schedule, active)
		switch {
		case err == nil:
			return &p, nil
		case errors.Is(err, errUnusableArtifact) && policy.ReadInstalled != nil:
			*repairs = append(*repairs, p)
		case unusableCandidate(err):
		default:
			return nil, err
		}
	}
	return nil, it.Error()
}

// Do not read any signed records until all complete candidates are exhausted.
func (a *Archive) repairAlternative(ctx context.Context, active collection, schedule protocol.Schedule, load func(context.Context, uint64) ([]byte, error), repairs []Prepared) (*Prepared, error) {
	for _, p := range repairs {
		err := a.repair(ctx, p, schedule, load)
		if a.handoffErr != nil {
			return nil, a.handoffErr
		}
		if err == nil && !active.First.IsZero() {
			err = a.verifyCandidate(p, schedule, active)
		}
		if unusableCandidate(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &p, nil
	}
	return nil, nil
}

func (a *Archive) ensureSelected(ctx context.Context, p Prepared, schedule protocol.Schedule, load func(context.Context, uint64) ([]byte, error)) error {
	err := a.verifyFrozen(p, schedule)
	if errors.Is(err, errUnusableArtifact) {
		err = a.repair(ctx, p, schedule, load)
		if errors.Is(err, errUnusableArtifact) {
			return fmt.Errorf("cannot repair selected batch %s H%d-H%d: %w. Restore the original pinned inputs", p.ID, p.Manifest.StartHeight, p.Manifest.EndHeight, err)
		}
	}
	return err
}

func (policy CollectionPolicy) tail(ctx context.Context, p Prepared, load func(context.Context, uint64) ([]byte, error)) (match, future bool, err error) {
	h := p.Manifest.EndHeight
	if policy.InstalledHead != nil {
		head, err := policy.InstalledHead(ctx, h)
		return head.H == h && head.BlockID == p.Manifest.LastBlockID, head.H == 0, err
	}
	raw, err := load(ctx, h)
	if raw == nil || err != nil {
		return false, false, err
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		return false, false, err
	}
	root, err := protocol.HashTreeRoot(&r.Header)
	return common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root))) == p.Manifest.LastBlockID, false, err
}
