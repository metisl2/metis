package noderun

import (
	"context"
	"errors"
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// The role loop owns attempts and consumes Host progress. Urgent waiters
// can join or replace the active step under the node coordinator.
type syncCoordinator struct {
	schedule *syncSchedule
	closed   bool
	active   *historyStep
	workers  sync.WaitGroup
	running  map[*historyStep]struct{}
}

type historyStep struct {
	parent  protocol.Head
	from    peer.ID
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	err     error
}

// stop is called under the coordinator. Superseded downloads can still be
// authenticating an overlap and must drain before the host or signer closes.
func (q *syncCoordinator) stop() {
	q.closed = true
	q.active = nil
	for step := range q.running {
		step.cancel()
	}
}

func (s *service) schedule() *syncSchedule {
	if s.syncer.schedule == nil {
		s.syncer.schedule = newSyncSchedule()
	}
	return s.syncer.schedule
}

// Called with the node coordinator held. Late signed overlaps still pass
// through ReplaySigned, which authenticates them without installing again.
func (step *historyStep) admit(ctx context.Context, s *service, height uint64) error {
	head := s.node.Head()
	if height <= head.H {
		return nil
	}
	if step != s.syncer.active || step.parent != head || height != head.H+1 {
		return errSyncing
	}
	return ctx.Err()
}

// Install another item in the same download. A late overlap is still
// authenticated, but can never authorize a new suffix for an expired step.
func (step *historyStep) replay(ctx context.Context, w chainWriter, height uint64, b storage.SignedReplay, matches func(protocol.ResultHeader) bool) (installResult, error) {
	if err := step.admit(ctx, w.service, height); err != nil {
		return installResult{}, err
	}
	result, err := w.replay(ctx, b, matches, p2p.PublicationArrival{})
	if result.advanced() && step == w.service.syncer.active {
		step.parent = result.After
	}
	return result, err
}

// Both transports prefer an authenticated settlement, then a signature
// range. Keep the reasons for fallback only if signed history also fails.
func (s *service) download(ctx context.Context, step *historyStep, signed func() error) error {
	before := step.parent
	var failures error
	try := func(fetch func(context.Context, *historyStep) error) bool {
		err := fetch(ctx, step)
		if err == nil {
			failures = nil
			return true
		}
		failures = errors.Join(failures, err, ctx.Err())
		return errors.Is(err, consensus.ErrSafetyHalt) || ctx.Err() != nil || errors.Is(err, errSyncing)
	}
	if len(s.node.History().FinalizedCandidates(before.H)) > 0 && try(s.syncFinalizedRange) {
		return failures
	}
	if s.proofVerifier != nil && try(s.syncSignatureRange) {
		return failures
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if s.commonHead().H > before.H {
		return nil
	}
	if err := signed(); err != nil {
		return errors.Join(err, failures, ctx.Err())
	}
	return nil
}

// Run at most one atomic range or record for this parent. Each caller
// rechecks its own target after the shared step completes.
func (s *service) pullStep(ctx context.Context, id peer.ID, parent protocol.Head, urgent bool, run func(context.Context, *historyStep) error) error {
	return s.syncer.pull(ctx, &s.mu, s.node.Head, id, parent, urgent, run)
}

func (q *syncCoordinator) pull(ctx context.Context, mu sync.Locker, head func() protocol.Head, id peer.ID, parent protocol.Head, urgent bool, run func(context.Context, *historyStep) error) error {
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
		if q.running == nil {
			q.running = make(map[*historyStep]struct{})
		}
		q.running[step] = struct{}{}
		q.workers.Go(func() {
			defer cancel()
			err := run(work, step)
			mu.Lock()
			delete(q.running, step)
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
