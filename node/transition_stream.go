package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

// TransitionStream exports consecutive rows on one pinned view. It belongs
// to a single consumer. Gaps and failed writes discard the previous step.
type TransitionStream struct {
	view *History
	last *transitionStep
}

type transitionStep struct {
	epoch      uint64
	head       protocol.Head
	plan       common.Hash
	permission replayPermission

	// A CL-only step inherits the publication of an earlier EL producer.
	// Its authority can differ from that of the immediately preceding row.
	inherited *protocol.SourcePublication
	producer  replayPermission
}

func (v History) TransitionStream() *TransitionStream {
	return &TransitionStream{view: &v}
}

// WriteTransition verifies the supplied Replay against local history and
// returns its installed parent publication. A nil writer requests only
// history facts and does not require a retained Witness.
func (s *TransitionStream) WriteTransition(ctx context.Context, out io.Writer, record *protocol.ReplayRecord) (*protocol.SourcePublication, error) {
	prev := s.last
	s.last = nil
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v := s.view.WithContext(ctx)
	var next transitionStep
	h := record.Header.Height
	if v.authentication != nil {
		next.epoch = v.authentication.generation()
	}
	if prev != nil && (v.authentication == nil || prev.epoch != next.epoch || prev.head.H+1 != h) {
		prev = nil
	}
	local, permission, err := v.transitionReplay(h)
	if err != nil {
		return nil, fmt.Errorf("replay at H%d: %w", h, err)
	}
	if !local.EqualInputs(record) {
		return nil, fmt.Errorf("replay at H%d differs from installed history", h)
	}
	c := local.BuildContext()
	next.permission, next.plan = permission, c.PublicationPlan
	parent, producer, err := v.transitionParent(h-1, prev)
	if err != nil {
		return nil, fmt.Errorf("parent publication at H%d: %w", h-1, err)
	}
	if parent.Head != c.Parent {
		return nil, errors.New("unmatched parent publication")
	}
	var material TransitionWitness
	if out != nil {
		material, err = v.openTransition(ctx, &local, parent)
		next.head = material.Head
	} else {
		next.head, err = v.rawRecords().HeadAt(local.Header)
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if v.authentication != nil && next.epoch != v.authentication.generation() {
		return nil, errHistoryChanged
	}
	if out != nil {
		if err := writeTransition(out, &local, material); err != nil {
			return nil, err
		}
	}
	if next.head.ExecutionHash == parent.Head.ExecutionHash {
		// Keep the producer private even if the caller mutates its fees.
		next.inherited, next.producer = parent, producer
		result := *parent
		result.BaseFee = new(big.Int).Set(parent.BaseFee)
		result.BlobBaseFee = new(big.Int).Set(parent.BlobBaseFee)
		parent = &result
	}
	s.last = &next
	return parent, nil
}

// Keep the same import and authentication boundaries as InstalledReplay.
// Retain only the authority needed to recheck a subsequent parent read.
func (v *History) transitionReplay(h uint64) (protocol.ReplayRecord, replayPermission, error) {
	if h > v.rawRecords().HistoryBaseHeight() && h <= v.authenticateThrough() {
		r, cursor, err := v.checkedReplay(h, observeHistory)
		if err != nil {
			return protocol.ReplayRecord{}, replayPermission{}, err
		}
		return r, v.replayPermission(h, cursor), nil
	}
	r, err := v.Records().InstalledReplay(h)
	return r, replayPermission{}, err
}

func (v *History) transitionParent(h uint64, prev *transitionStep) (*protocol.SourcePublication, replayPermission, error) {
	var head protocol.Head
	var producer replayPermission
	// A revoked grant can have an independent replacement. Fall back to
	// the regular endpoint and producer lookups to resolve it.
	if prev != nil && prev.permission.check(v) == nil {
		head = prev.head
	} else {
		var err error
		head, err = v.Records().InstalledHeadAt(h)
		if err != nil {
			return nil, producer, err
		}
		prev = nil
	}
	view := v.readView()
	root, slot, err := view.PublicationOrigin(head)
	if err != nil {
		return nil, producer, err
	}
	if prev != nil && prev.inherited != nil && (prev.producer == prev.permission || prev.producer.check(v) == nil) {
		prev.inherited.Head = head
		return prev.inherited, prev.producer, nil
	}
	if slot != nil {
		if prev != nil && prev.head.H == *slot {
			root, producer = prev.plan, prev.permission
		} else {
			r, permission, err := v.transitionReplay(*slot)
			if err != nil {
				return nil, producer, err
			}
			if r.Header.ExecutionHash != head.ExecutionHash {
				return nil, producer, errors.New("source execution block mismatch")
			}
			root, producer = r.BuildContext().PublicationPlan, permission
		}
	}
	source, _, err := view.OpenPublicationPlan(root)
	if err != nil {
		return nil, producer, err
	}
	source.Head = head
	return source, producer, nil
}
