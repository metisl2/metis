package noderun

import (
	"context"
	"errors"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

const (
	syncRetryInitialInterval = 250 * time.Millisecond
	syncRetryMaxInterval     = 4 * time.Second
)

// A role's history loop owns its schedule. Keep a failed target even if the
// publisher stops producing blocks. New connections must recheck overlap.
type syncTarget struct {
	connection    string
	local, remote protocol.Head
	publish       bool
	observed      uint64
}
type syncAttempt struct {
	paths              []pathCheck
	noHeaders, waiting bool
	target             syncTarget
	next               time.Time
	delay              time.Duration
}
type syncSchedule map[peer.ID]syncAttempt

func (q syncSchedule) due(id peer.ID, target syncTarget) (bool, bool) {
	a, ok := q[id]
	if !ok || a.target != target {
		return true, false
	}
	if a.next.IsZero() {
		return false, true
	}
	return !time.Now().Before(a.next), false
}

func (q syncSchedule) record(id peer.ID, target syncTarget, failed bool) {
	a := syncAttempt{target: target}
	if failed {
		a.delay = syncRetryInitialInterval
		if prev := q[id]; prev.target == target && prev.delay > 0 {
			a.delay = min(2*prev.delay, syncRetryMaxInterval)
		}
		a.next = time.Now().Add(a.delay)
	}
	q[id] = a
}

func (q syncSchedule) retry() <-chan time.Time {
	var next time.Time
	for _, a := range q {
		if !a.next.IsZero() && (next.IsZero() || a.next.Before(next)) {
			next = a.next
		}
	}
	if next.IsZero() {
		return nil
	}
	return time.After(time.Until(next))
}

var errSyncing = errors.New("gateway progress changed during synchronization")
var errRetryPending = errors.New("history retry pending")

type pathCheck struct {
	sample  p2p.ProgressPath
	success bool
}

func checkedPaths(paths []p2p.ProgressPath, checks []pathCheck, local protocol.Head, allowInstalled bool) (bool, bool) {
	ready := false
	for _, path := range paths {
		matched := false
		for _, check := range checks {
			if path.Connection == check.sample.Connection && (path == check.sample || (allowInstalled && path.Head == local)) {
				matched = true
				ready = ready || check.success
				break
			}
		}
		if !matched {
			return false, false
		}
	}
	return true, ready
}

func (s *service) scheduledSync(ctx context.Context, g peer.AddrInfo, publish bool, q syncSchedule) error {
	if _, _, err := s.host.RemoteProgress(ctx, g.ID); err != nil {
		delete(q, g.ID)
		return err
	}
	paths := s.host.ProgressPaths(g.ID)
	prior := q[g.ID]
	best := preferredPath(paths, prior.target.connection)
	if best.Connection == "" {
		delete(q, g.ID)
		return errSyncing
	}
	target := syncTarget{connection: best.Connection, local: s.commonHead(), remote: best.Head, publish: publish}
	known, _ := checkedPaths(paths, prior.paths, target.local, false)
	if due, done := q.due(g.ID, target); !due && known {
		if done {
			return nil
		}
		return errRetryPending
	}
	err := s.syncTarget(ctx, g, best.Head, publish)
	if errors.Is(err, consensus.ErrSafetyHalt) || errors.Is(err, errSyncing) || ctx.Err() != nil {
		return err
	}
	checks := make([]pathCheck, 0, len(paths))
	for _, path := range paths {
		result := err
		if path.Head != best.Head {
			result = s.syncTarget(ctx, g, path.Head, false)
			if errors.Is(result, consensus.ErrSafetyHalt) || errors.Is(result, errSyncing) || ctx.Err() != nil {
				return result
			}
		}
		checks = append(checks, pathCheck{path, result == nil})
	}
	installed := s.commonHead()
	latest := s.host.ProgressPaths(g.ID)
	if ok, _ := checkedPaths(latest, checks, installed, err == nil); !ok || len(latest) == 0 {
		return errSyncing
	}
	if err == nil && preferredPath(latest, best.Connection).Head == installed {
		target.local, target.remote = installed, installed
	}
	q.record(g.ID, target, err != nil)
	a := q[g.ID]
	a.paths = checks
	q[g.ID] = a
	if err != nil && !p2p.HistoryInterrupted(err) {
		s.host.RequestRefresh(g.ID)
	}
	return err
}

// BeforeOpen runs with the coordinator held. Only a reconciled live path
// can provide readiness. Every other current claim needs a matching check.
func (s *service) checkOpenProgress(q syncSchedule) error {
	local := s.node.Head()
	for _, g := range s.gateways {
		if !q[g.ID].target.publish && len(s.host.ProgressPaths(g.ID)) != 0 {
			return errSyncing
		}
	}
	ready := false
	for id, a := range q {
		if !a.target.publish {
			continue
		}
		current := s.host.ProgressPaths(id)
		sameParent := local == a.target.local
		known, success := checkedPaths(current, a.paths, local, sameParent)
		if !known {
			return errSyncing
		}
		if success && sameParent {
			ready = true
		}
	}
	if !ready {
		return errSyncing
	}
	return nil
}
