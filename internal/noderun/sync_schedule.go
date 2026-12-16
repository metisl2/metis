package noderun

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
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
	gapRetry
}
type gapRetry struct {
	next  time.Time
	delay time.Duration
}
type syncSchedule struct {
	attempts         map[peer.ID]syncAttempt
	timer            *time.Timer
	productionChecks uint64
	sample           func(time.Duration) time.Duration
}

func newSyncSchedule() *syncSchedule {
	return &syncSchedule{
		attempts: make(map[peer.ID]syncAttempt),
		sample: func(base time.Duration) time.Duration {
			lo, hi := retryBounds(base)
			return lo + rand.N(hi-lo+1) // #nosec G404 -- local scheduling jitter only
		},
	}
}

func retryBounds(base time.Duration) (time.Duration, time.Duration) {
	return base - base/5, min(base+base/5, syncRetryMaxInterval)
}

// A remote tip is a hint, not the identity of the missing object.
// Publication advances from the destination's last installed record.
func (a syncAttempt) sameGap(target syncTarget) bool {
	old := a.target
	if old.connection != target.connection && !slices.ContainsFunc(a.paths, func(p pathCheck) bool { return p.sample.Connection == target.connection }) {
		return false
	}
	if old.publish && old.local.H > old.remote.H {
		return target.publish && target.local.H > target.remote.H && old.remote.H == target.remote.H && old.remote.BlockID == target.remote.BlockID
	}
	if target.publish && target.local.H > target.remote.H {
		return false
	}
	return old.local.BlockID == target.local.BlockID && old.local.H == target.local.H && old.publish == target.publish
}

func (q *syncSchedule) due(id peer.ID, target syncTarget) (bool, bool) {
	a, ok := q.attempts[id]
	if !ok {
		return true, false
	}
	if a.next.IsZero() {
		return a.target != target, a.target == target
	}
	if !a.sameGap(target) || (target.publish && (target.remote != a.target.remote || target.connection != a.target.connection)) {
		return true, false
	}
	return !time.Now().Before(a.next), false
}

func (q *syncSchedule) record(id peer.ID, target syncTarget, failed bool) {
	a := syncAttempt{target: target}
	if failed {
		prev := q.attempts[id]
		a.delay = syncRetryInitialInterval
		if prev.delay > 0 && prev.sameGap(target) {
			if target.publish && time.Now().Before(prev.next) {
				// A changed declaration required a signing check. Keep the ordinary deadline.
				a.next, a.delay = prev.next, prev.delay
				q.attempts[id] = a
				return
			}
			a.delay = min(2*prev.delay, syncRetryMaxInterval)
		}
		a.next = time.Now().Add(q.sample(a.delay))
	}
	q.attempts[id] = a
}

func (q *syncSchedule) retry() <-chan time.Time {
	if q == nil {
		return nil
	}
	var next time.Time
	for _, a := range q.attempts {
		if !a.next.IsZero() && (next.IsZero() || a.next.Before(next)) {
			next = a.next
		}
	}
	if next.IsZero() {
		if q.timer != nil {
			q.timer.Stop()
		}
		return nil
	}
	if q.timer == nil {
		q.timer = time.NewTimer(time.Until(next))
	} else {
		q.timer.Reset(time.Until(next))
	}
	return q.timer.C
}

var errSyncing = errors.New("gateway progress changed during synchronization")
var errRetryPending = errors.New("history retry pending")

type pathCheck struct {
	sample p2p.ProgressPath
	ready  bool
}

func checkedPaths(paths []p2p.ProgressPath, checks []pathCheck, local protocol.Head, allowInstalled bool) (bool, bool) {
	ready := false
	for _, path := range paths {
		matched := false
		for _, check := range checks {
			if path.Connection == check.sample.Connection && (path == check.sample || (allowInstalled && path.Head == local)) {
				matched = true
				ready = ready || check.ready
				break
			}
		}
		if !matched {
			return false, false
		}
	}
	return true, ready
}

func (s *service) historyTarget(id peer.ID, paths []p2p.ProgressPath, previous string, publish bool) syncTarget {
	best := preferredPath(paths, previous)
	s.mu.Lock()
	defer s.mu.Unlock()
	local := s.node.Head()
	// Pull the highest claim first. Once caught up, publish from the
	// leased connection's own height, even if another path is newer.
	if publish && local.H >= best.Head.H {
		lease := s.leasePath(id, s.node.RouteAuthority())
		for _, path := range paths {
			if path.Connection == lease {
				best = path
				break
			}
		}
	}
	return syncTarget{connection: best.Connection, local: local, remote: best.Head, publish: publish}
}

func (s *service) scheduledSync(ctx context.Context, g peer.AddrInfo, publish bool, q *syncSchedule) error {
	if _, _, err := s.host.RemoteProgress(ctx, g.ID); err != nil {
		delete(q.attempts, g.ID)
		return err
	}
	paths := s.host.ProgressPaths(g.ID)
	prior := q.attempts[g.ID]
	target := s.historyTarget(g.ID, paths, prior.target.connection, publish)
	if target.connection == "" {
		delete(q.attempts, g.ID)
		return errSyncing
	}
	known, _ := checkedPaths(paths, prior.paths, target.local, false)
	if due, done := q.due(g.ID, target); !due && (known || (!publish && !done)) {
		if done {
			return nil
		}
		return errRetryPending
	}
	if publish && prior.sameGap(target) && time.Now().Before(prior.next) {
		q.productionChecks++
	}
	var destination string
	if publish && s.signer != nil && target.local.H > target.remote.H {
		destination = target.connection
	}
	err := s.syncTarget(ctx, g, target.remote, destination)
	if errors.Is(err, consensus.ErrSafetyHalt) || errors.Is(err, errSyncing) || ctx.Err() != nil {
		return err
	}
	pending := false
	checks := make([]pathCheck, 0, len(paths))
	for _, path := range paths {
		result := err
		if path.Head != target.remote {
			result = s.syncTarget(ctx, g, path.Head, "")
			if errors.Is(result, consensus.ErrSafetyHalt) || errors.Is(result, errSyncing) || ctx.Err() != nil {
				return result
			}
		}
		if needsConfirmation(result, target.local, path.Head) {
			s.host.RequestRefresh(g.ID, path)
		}
		// Equal claims share overlap checks, never publication acknowledgments.
		pending = pending || result != nil
		ready := result == nil && (path.Head == s.commonHead() || path.Connection == destination)
		checks = append(checks, pathCheck{sample: path, ready: ready})
	}
	return s.recordPaths(g.ID, q, target, checks, pending, err)
}

// A service timeout says nothing about the reporting connection's Head.
func needsConfirmation(err error, installed, reported protocol.Head) bool {
	if err == nil || p2p.HistoryInterrupted(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, consensus.ErrSafetyHalt) || errors.Is(err, p2p.ErrNoHeaderService) {
		return false
	}
	return errors.Is(err, p2p.ErrInvalidBundle) || errors.Is(err, p2p.ErrInvalidHeaderPage) || errors.Is(err, p2p.ErrMissingHistory) || installed.H == reported.H && installed != reported
}

func (s *service) recordPaths(id peer.ID, q *syncSchedule, target syncTarget, checks []pathCheck, pending bool, err error) error {
	installed := s.commonHead()
	latest := s.host.ProgressPaths(id)
	if len(latest) == 0 {
		delete(q.attempts, id)
		return errSyncing
	}
	current, _ := checkedPaths(latest, checks, installed, err == nil)
	if !current && err == nil {
		return errSyncing
	}
	if err == nil && slices.ContainsFunc(latest, func(p p2p.ProgressPath) bool { return p.Connection == target.connection && p.Head == installed }) {
		target.local, target.remote = installed, installed
	}
	if err != nil && installed != target.local {
		if installed.H >= target.remote.H {
			return errSyncing
		}
		target.local = installed
	}
	q.record(id, target, pending)
	a := q.attempts[id]
	a.paths = checks
	q.attempts[id] = a
	if !current {
		return errSyncing
	}
	return err
}

// BeforeOpen runs with the coordinator held. Only a reconciled live path
// can provide readiness. Every other current claim needs a matching check.
func (s *service) checkOpenProgress(q *syncSchedule) error {
	local := s.node.Head()
	for _, g := range s.gateways {
		if _, ok := q.attempts[g.ID]; !ok && len(s.host.ProgressPaths(g.ID)) != 0 {
			return errSyncing
		}
	}
	ready := false
	for id, a := range q.attempts {
		current := s.host.ProgressPaths(id)
		sameParent := local == a.target.local
		known, success := checkedPaths(current, a.paths, local, sameParent)
		if !known {
			return errSyncing
		}
		if success && sameParent && a.target.publish {
			ready = true
		}
	}
	if !ready {
		return errSyncing
	}
	return nil
}

// Called only for a fresh Open, after the progress gate. Registration,
// reservation and successful reconciliation must all name the same path.
func (s *service) checkGatewayLease(q *syncSchedule) error {
	auth := s.node.RouteAuthority()
	for _, g := range s.gateways {
		a := q.attempts[g.ID]
		if !a.target.publish || a.target.local != auth.Head {
			continue
		}
		id := s.leasePath(g.ID, auth)
		for _, p := range s.host.ProgressPaths(g.ID) {
			if p.Connection == id {
				if ok, valid := checkedPaths([]p2p.ProgressPath{p}, a.paths, auth.Head, true); ok && valid {
					return nil
				}
			}
		}
	}
	return errSyncing
}
