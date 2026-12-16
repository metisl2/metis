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

func (s *service) scheduledSync(ctx context.Context, g peer.AddrInfo, publish bool, q syncSchedule) error {
	remote, conn, err := s.host.RemoteProgress(ctx, g.ID)
	if err != nil {
		delete(q, g.ID)
		return err
	}
	target := syncTarget{connection: conn, local: s.commonHead(), remote: remote, publish: publish}
	if due, done := q.due(g.ID, target); !due {
		if done {
			return nil
		}
		return errRetryPending
	}
	err = s.syncTarget(ctx, g, remote, publish)
	if err != nil {
		q.record(g.ID, target, true)
		if !errors.Is(err, consensus.ErrSafetyHalt) && !p2p.HistoryInterrupted(err) {
			s.host.RequestRefresh(g.ID)
		}
		return err
	}
	installed := s.commonHead()
	latest, path := s.host.CachedProgress(g.ID)
	if path != conn || (latest != remote && latest != installed) {
		q.record(g.ID, target, false)
		return errSyncing
	}
	// A publication may have already reached the Gateway, and a pull
	// may have changed our own Head. Only cache the verified overlap.
	if installed == latest {
		target.local, target.remote = installed, latest
	}
	q.record(g.ID, target, false)
	return nil
}

// Called with the node coordinator held after circuit preparation. A failed
// source in backoff cannot veto a healthy peer. A changed sample from a
// reconciled source must go through history before a new attempt.
func (s *service) checkOpenProgress(q syncSchedule) error {
	ready := false
	for id, a := range q {
		if !a.target.publish {
			continue
		}
		remote, path := s.host.CachedProgress(id)
		if path == "" {
			continue
		}
		if path != a.target.connection || (remote != a.target.remote && remote != s.node.Head()) {
			return errSyncing
		}
		// A failed attempt cannot establish readiness. Its retry time
		// controls scheduling only, never the validity of a changed target.
		if a.next.IsZero() && a.target.local == s.node.Head() {
			ready = true
		}
	}
	if !ready {
		return errSyncing
	}
	return nil
}
