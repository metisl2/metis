package noderun

import (
	"context"
	"errors"
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

// The role loop owns attempts and consumes Host progress. Urgent waiters
// can join or replace the active step under the node coordinator.
type syncCoordinator struct {
	schedule *syncSchedule
	closed   bool
	active   *historyStep
	workers  sync.WaitGroup
}

type historyStep struct {
	parent  protocol.Head
	from    peer.ID
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	err     error
}
type stepKey struct{}

func (s *service) schedule() *syncSchedule {
	if s.syncer.schedule == nil {
		s.syncer.schedule = newSyncSchedule()
	}
	return s.syncer.schedule
}

// Called with the node coordinator held. Late signed overlaps still pass
// through ReplaySigned, which authenticates them without installing again.
func (s *service) admitStep(ctx context.Context, height uint64) error {
	step, _ := ctx.Value(stepKey{}).(*historyStep)
	if step == nil {
		return nil
	}
	head := s.node.Head()
	if height <= head.H {
		return nil
	}
	if step != s.syncer.active || step.parent != head || height != head.H+1 || s.stopping {
		return errSyncing
	}
	return ctx.Err()
}

// Run at most one atomic range or record for this parent. Each caller
// rechecks its own target after the shared step completes.
func (s *service) pullStep(ctx context.Context, id peer.ID, parent protocol.Head, urgent bool, run func(context.Context) error) error {
	return s.syncer.pull(ctx, &s.mu.Mutex, s.node.Head, id, parent, urgent, run)
}

func (q *syncCoordinator) pull(ctx context.Context, mu *sync.Mutex, head func() protocol.Head, id peer.ID, parent protocol.Head, urgent bool, run func(context.Context) error) error {
	mu.Lock()
	if q.closed || ctx.Err() != nil {
		mu.Unlock()
		return context.Canceled
	}
	if head() != parent {
		mu.Unlock()
		return nil
	}

	step := q.active
	if step == nil || step.parent != parent || (urgent && step.from != id) {
		work, cancel := context.WithCancel(context.WithoutCancel(ctx))
		step = &historyStep{parent: parent, from: id, done: make(chan struct{}), cancel: cancel}
		q.active = step
		q.workers.Go(func() {
			defer cancel()
			err := run(context.WithValue(work, stepKey{}, step))
			mu.Lock()
			if q.active == step {
				q.active = nil
			} else if !errors.Is(err, consensus.ErrSafetyHalt) {
				err = errSyncing
			}
			step.err = err
			close(step.done)
			mu.Unlock()
		})
	}
	step.waiters++
	mu.Unlock()
	select {
	case <-step.done:
		if step.from != id && !errors.Is(step.err, consensus.ErrSafetyHalt) {
			return errSyncing
		}
		return step.err
	case <-ctx.Done():
		mu.Lock()
		step.waiters--
		if step.waiters == 0 {
			if q.active == step {
				q.active = nil
			}
			step.cancel()
		}
		mu.Unlock()
		return ctx.Err()
	}
}

func preferredPath(paths []p2p.ProgressPath, previous string) p2p.ProgressPath {
	var best p2p.ProgressPath
	for _, p := range paths {
		if best.Connection == "" || p.Head.H > best.Head.H || (p.Head.H == best.Head.H && p.Connection == previous) {
			best = p
		}
	}
	return best
}
