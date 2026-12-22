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
type publicationAttempt struct {
	path         p2p.ProgressPath
	local        protocol.Head
	through      uint64
	acknowledged bool
	gapRetry
}

func (p publicationAttempt) due(path p2p.ProgressPath, local protocol.Head) bool {
	if path != p.path {
		return true
	}
	if p.acknowledged {
		return p.local != local
	}
	// Interrupted attempts have no deadline and are immediately retryable.
	return !time.Now().Before(p.next)
}

type syncAttempt struct {
	publication        publicationAttempt
	paths              []pathCheck
	compared           []p2p.ProgressPath
	noHeaders, waiting bool
	overlapOnly        bool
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
func (a syncAttempt) sameGap(target syncTarget) bool {
	// A failed Core overlap check has never requested the next record.
	// Public range requests probe that record even with a lagging tip.
	if a.overlapOnly && target.remote.H > target.local.H {
		return false
	}
	old := a.target
	if old.connection != target.connection && !slices.ContainsFunc(a.paths, func(p pathCheck) bool { return p.sample.Connection == target.connection }) {
		return false
	}
	return old.local.BlockID == target.local.BlockID && old.local.H == target.local.H
}

func (q *syncSchedule) due(id peer.ID, target syncTarget) (bool, bool) {
	a, ok := q.attempts[id]
	if !ok {
		return true, false
	}
	if a.next.IsZero() {
		return a.target != target, a.target == target
	}
	if !a.sameGap(target) || a.target.publish != target.publish || (target.publish && (target.remote != a.target.remote || target.connection != a.target.connection)) {
		return true, false
	}
	return !time.Now().Before(a.next), false
}

func (q *syncSchedule) backoff(previous gapRetry) gapRetry {
	delay := syncRetryInitialInterval
	if previous.delay > 0 {
		delay = min(2*previous.delay, syncRetryMaxInterval)
	}
	return gapRetry{delay: delay, next: time.Now().Add(q.sample(delay))}
}

func (q *syncSchedule) record(id peer.ID, target syncTarget, failed bool) {
	prev := q.attempts[id]
	a := syncAttempt{target: target, publication: prev.publication}
	if failed {
		if prev.sameGap(target) {
			a.gapRetry = prev.gapRetry
		}
		// A changed declaration requires a signing check, not an earlier retry.
		if !time.Now().Before(a.next) {
			a.gapRetry = q.backoff(a.gapRetry)
		}
	}
	q.attempts[id] = a
}

func (q *syncSchedule) retry() <-chan time.Time {
	if q == nil {
		return nil
	}
	var next time.Time
	for _, a := range q.attempts {
		var publication time.Time
		if a.target.publish {
			publication = a.publication.next
		}
		for _, deadline := range [...]time.Time{a.next, publication} {
			if !deadline.IsZero() && (next.IsZero() || deadline.Before(next)) {
				next = deadline
			}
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
	failed bool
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

func (s *service) scheduledSync(ctx context.Context, g peer.AddrInfo, publish bool, q *syncSchedule) error {
	if _, _, err := s.host.RemoteProgress(ctx, g.ID); err != nil {
		delete(q.attempts, g.ID)
		return err
	}
	return s.syncAdmitted(ctx, g, publish, q, s.host.ProgressPaths(g.ID))
}

func (s *service) syncAdmitted(ctx context.Context, g peer.AddrInfo, publish bool, q *syncSchedule, paths []p2p.ProgressPath) error {
	prior := q.attempts[g.ID]
	best := preferredPath(paths, prior.target.connection)
	target := syncTarget{connection: best.Connection, local: s.commonHead(), remote: best.Head, publish: publish}
	if target.connection == "" {
		delete(q.attempts, g.ID)
		return errSyncing
	}
	if s.role == GatewayRole {
		ctx = p2p.WithHistoryPath(ctx, g.ID, best.Connection)
	}
	err := s.reconcilePaths(ctx, g, q, target, paths)
	if !publish || s.signer == nil || errors.Is(err, consensus.ErrSafetyHalt) || errors.Is(err, errSyncing) || ctx.Err() != nil {
		return err
	}
	// A failed higher claim keeps its own retry, but cannot starve a
	// different, verified destination on the same peer.
	if pubErr := s.publishHistory(ctx, g, q); pubErr != nil {
		return pubErr
	}
	return err
}

// Claims sharing a Head can share a download. A new connection or revision
// still needs a fresh check even if another path already failed at that Head.
func (a syncAttempt) failedClaim(paths []p2p.ProgressPath, head protocol.Head) bool {
	for _, path := range paths {
		if path.Head == head && !slices.Contains(a.paths, pathCheck{sample: path, failed: true}) {
			return false
		}
	}
	return true
}

type pathFailure struct {
	parent   protocol.Head
	deferred bool
}

// The preferred connection or its revision can change while a retry waits.
func (a syncAttempt) originalSample() p2p.ProgressPath {
	for _, path := range a.paths {
		if path.sample.Connection == a.target.connection {
			return path.sample
		}
	}
	return p2p.ProgressPath{}
}

// Installed history is immutable. Cache successful comparisons by exact
// sample, separately from the connections sharing a download deadline.
func (a *syncAttempt) comparePaths(paths []p2p.ProgressPath, installed protocol.Head, lookup func(uint64) (protocol.Head, error)) []p2p.ProgressPath {
	checked := a.originalSample()
	var compared, mismatches []p2p.ProgressPath
	for _, path := range paths {
		if path.Head.H > installed.H || (path == checked && path.Head.H == installed.H) {
			continue
		}
		if slices.Contains(a.compared, path) {
			compared = append(compared, path)
			continue
		}
		overlap := installed
		if path.Head.H < installed.H {
			historical, err := lookup(path.Head.H)
			if err != nil {
				continue // Missing local history cannot establish a remote mismatch.
			}
			overlap = historical
		}
		compared = append(compared, path)
		if path.Head != overlap {
			mismatches = append(mismatches, path)
		}
	}
	a.compared = compared
	return mismatches
}

func (s *service) confirmMismatches(id peer.ID, a *syncAttempt, paths []p2p.ProgressPath, installed protocol.Head) {
	for _, path := range a.comparePaths(paths, installed, s.InstalledHeadAt) {
		s.host.RequestRefresh(id, path)
	}
}

func (s *service) cachedHistory(id peer.ID, q *syncSchedule, target syncTarget, paths []p2p.ProgressPath, production bool) (bool, error) {
	due, done := q.due(id, target)
	if due {
		return false, nil
	}
	prior := q.attempts[id]
	known, _ := checkedPaths(paths, prior.paths, target.local, false)
	if !known {
		if production || done {
			return false, nil
		}
		s.confirmMismatches(id, &prior, paths, target.local)
		q.attempts[id] = prior
	}
	if done {
		return true, nil
	}
	return true, errRetryPending
}

func (s *service) reconcilePaths(ctx context.Context, g peer.AddrInfo, q *syncSchedule, target syncTarget, paths []p2p.ProgressPath) error {
	prior := q.attempts[g.ID]
	// Every admitted Gateway can block a fresh Open, including one
	// awaiting registration. Only a lease authorizes publication.
	production := target.publish || s.role == ValidatorRole
	if cached, err := s.cachedHistory(g.ID, q, target, paths, production); cached {
		return err
	}
	backoff := production && prior.sameGap(target) && time.Now().Before(prior.next)
	// Keep the first failed gap. A later path can install its missing
	// record before this pass finishes, even when the failure was fresh.
	var failure *pathFailure
	check := func(head protocol.Head) error {
		if backoff && prior.target.local == s.commonHead() && prior.failedClaim(paths, head) {
			failure = &pathFailure{parent: prior.target.local, deferred: true}
			return errRetryPending
		}
		if backoff {
			q.productionChecks++
		}
		result := s.syncTarget(ctx, g, head, nil)
		if result != nil && failure == nil {
			parent := s.commonHead()
			failure = &pathFailure{parent: parent, deferred: backoff && prior.target.local == parent}
		}
		return result
	}
	err := check(target.remote)
	if errors.Is(err, consensus.ErrSafetyHalt) || errors.Is(err, errSyncing) || ctx.Err() != nil {
		return err
	}
	results := map[protocol.Head]error{target.remote: err}
	checks := make([]pathCheck, 0, len(paths))
	for _, path := range paths {
		result, checked := results[path.Head]
		if !checked {
			result = check(path.Head)
			results[path.Head] = result
			if errors.Is(result, consensus.ErrSafetyHalt) || errors.Is(result, errSyncing) || ctx.Err() != nil {
				return result
			}
		}
		if !errors.Is(result, errRetryPending) && needsConfirmation(result, target.local, path.Head) {
			s.host.RequestRefresh(g.ID, path)
		}
		// Equal claims share overlap checks, never publication acknowledgments.
		ready := result == nil && path.Head == s.commonHead()
		checks = append(checks, pathCheck{sample: path, ready: ready, failed: result != nil})
	}
	return s.recordPaths(g.ID, q, target, checks, failure, err)
}

// Publish only after all claims have been checked for signed conflicts.
// Retired Validators can still serve catch-up without a production lease.
func (s *service) publishHistory(ctx context.Context, g peer.AddrInfo, q *syncSchedule) error {
	a := q.attempts[g.ID]
	s.mu.Lock()
	auth := s.node.RouteAuthority()
	id := s.leasePath(g.ID, auth)
	s.mu.Unlock()
	if auth.Head != a.target.local {
		return errSyncing
	}
	if id == "" {
		id = a.target.connection
	}
	var destination *pathCheck
	for i := range a.paths {
		check := &a.paths[i]
		if check.sample.Head.H < auth.Head.H {
			check.ready = false
			if check.sample.Connection == id && !check.failed {
				destination = check
			}
		}
	}
	if destination != nil {
		path := destination.sample
		p := a.publication
		// Reconciliation already verified the full installed prefix.
		if path.Connection == p.path.Connection && path.Head.H > p.path.Head.H && path.Head.H <= p.through {
			p.path = path
			a.publication = p
			q.attempts[g.ID] = a
		}
		if !p.due(path, auth.Head) {
			if !p.acknowledged {
				return errRetryPending
			}
			destination.ready = true
			return nil
		}
		progress := p2p.PublicationProgress{Connection: id, Through: path.Head.H}
		if path == p.path {
			progress.Through = p.through
		}
		err := s.syncTarget(ctx, g, path.Head, &progress)
		a.publication = publicationAttempt{path: path, local: auth.Head, through: progress.Through, acknowledged: err == nil}
		destination.ready = err == nil
		if err != nil && !errors.Is(err, consensus.ErrSafetyHalt) && ctx.Err() == nil {
			if path != p.path || progress.Through > p.through {
				p.gapRetry = gapRetry{}
			}
			a.publication.gapRetry = q.backoff(p.gapRetry)
		}
		q.attempts[g.ID] = a
		return err
	}
	a.publication = publicationAttempt{}
	q.attempts[g.ID] = a
	return nil
}

// A service timeout says nothing about the reporting connection's Head.
func needsConfirmation(err error, installed, reported protocol.Head) bool {
	if err == nil || p2p.HistoryInterrupted(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, consensus.ErrSafetyHalt) || errors.Is(err, p2p.ErrNoHeaderService) {
		return false
	}
	return errors.Is(err, p2p.ErrHeadMismatch) || errors.Is(err, p2p.ErrInvalidBundle) || errors.Is(err, p2p.ErrInvalidHeaderPage) || errors.Is(err, p2p.ErrMissingHistory) || installed.H == reported.H && installed != reported
}

// Drop checks for the old gap without advancing publication retries.
func (q *syncSchedule) rescheduleDownload(id peer.ID) {
	q.attempts[id] = syncAttempt{publication: q.attempts[id].publication, next: time.Now()}
}

// A later Gateway can install the record an earlier Gateway failed to
// serve. Recheck both the remaining suffix and any newly covered
// overlap unless installation confirmed the exact advertised Head.
func (q *syncSchedule) invalidateStaleDownloads(installed protocol.Head) {
	for id, a := range q.attempts {
		if a.target.local != installed && slices.ContainsFunc(a.paths, func(p pathCheck) bool {
			return p.failed && p.sample.Head.H > a.target.local.H && p.sample.Head != installed
		}) {
			q.rescheduleDownload(id)
		}
	}
}

func (s *service) recordPaths(id peer.ID, q *syncSchedule, target syncTarget, checks []pathCheck, failure *pathFailure, err error) error {
	installed := s.commonHead()
	latest := s.host.ProgressPaths(id)
	if len(latest) == 0 {
		delete(q.attempts, id)
		return errSyncing
	}
	if failure != nil && failure.parent != installed {
		q.rescheduleDownload(id)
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
	// A production check that started during backoff can finish after
	// the deadline. Only an ordinary attempt may advance that deadline.
	a := q.attempts[id]
	if failure != nil && failure.deferred {
		a.target = target
	} else {
		q.record(id, target, failure != nil)
		a = q.attempts[id]
		a.overlapOnly = failure != nil && target.remote.H <= installed.H
	}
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
	q.invalidateStaleDownloads(local)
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
	if s.readyGatewayCount(q) == 0 {
		return errSyncing
	}
	return nil
}

// Caller holds the coordinator. Evaluate all leases against one parent
// after synchronization, since a later Gateway can advance the local Head.
func (s *service) readyGatewayCount(q *syncSchedule) int {
	count := 0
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
					count++
					break
				}
			}
		}
	}
	return count
}
