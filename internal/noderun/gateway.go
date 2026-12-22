package noderun

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

// One writer per Gateway. The role loop only reads immutable snapshots and
// never waits for a renewal while holding the node coordinator.
type gatewayWorker struct {
	wake  chan struct{}
	lease atomic.Pointer[p2p.GatewayLease]
}
type gatewayMaintenance struct {
	byPeer  map[peer.ID]*gatewayWorker
	changed chan struct{}
}

func (s *service) startGateways(ctx context.Context) {
	s.links = gatewayMaintenance{byPeer: make(map[peer.ID]*gatewayWorker), changed: make(chan struct{}, 1)}
	for _, g := range s.gateways {
		if s.links.byPeer[g.ID] != nil {
			continue
		}
		w := &gatewayWorker{wake: make(chan struct{}, 1)}
		s.links.byPeer[g.ID] = w
		s.workers.Go(func() { s.keepGateway(ctx, g, w) })
	}
}

func (s *service) keepGateway(ctx context.Context, g peer.AddrInfo, w *gatewayWorker) {
	held := p2p.Reservations{}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	var due <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-due:
		}
		route := s.roleRoute.Load()
		if route == nil {
			due = nil
			continue
		}
		err := held.Ensure(ctx, s.host, g, *route)
		l := held[g.ID]
		w.lease.Store(&l)
		wake(s.links.changed)
		wait := time.Until(l.Renewal())
		if err != nil {
			wait = time.Second
		}
		if timer == nil {
			timer = time.NewTimer(wait)
		} else {
			timer.Reset(wait)
		}
		due = timer.C
	}
}

func (s *service) updateLinks(route protocol.SignedRoute) {
	old := s.roleRoute.Load()
	changed := old == nil || old.Record.Issued != route.Record.Issued || old.Record.KeyID != route.Record.KeyID || old.Record.Identity() != route.Record.Identity()
	if changed {
		s.roleRoute.Store(&route)
	}
	for _, w := range s.links.byPeer {
		l := w.lease.Load()
		if changed || (l != nil && l.Connection() == "" && !l.Renewal().IsZero()) {
			wake(w.wake)
		}
	}
}

func (s *service) leasePath(id peer.ID, auth consensus.RouteAuthority) string {
	w := s.links.byPeer[id]
	if w == nil {
		return ""
	}
	lease := w.lease.Load()
	if lease == nil || !lease.Valid(auth, time.Now()) {
		return ""
	}
	return lease.Connection()
}

func (s *service) maintainGateways(ctx context.Context, q *syncSchedule) bool {
	usable := 0
	registered := false
	progress := syncProgress{State: waitingSource, Reason: "no connected gateway"}
	for _, g := range s.gateways {
		if len(s.host.ProgressPaths(g.ID)) == 0 {
			delete(q.attempts, g.ID)
			continue
		}
		s.mu.Lock()
		path := s.leasePath(g.ID, s.node.RouteAuthority())
		s.mu.Unlock()
		registered = registered || path != ""
		err := s.scheduledSync(ctx, g, path != "" && s.role == ValidatorRole, q)
		progress.recordSource(g.ID, err)
		if s.role != ValidatorRole && err == nil && path != "" {
			usable++
		}
	}
	s.setProgress(progress)
	var parent protocol.Head
	if s.role == ValidatorRole {
		s.mu.Lock()
		parent = s.node.Head()
		q.invalidateStaleDownloads(parent)
		usable = s.readyGatewayCount(q)
		s.mu.Unlock()
	} else {
		parent = s.node.History().Head()
	}
	stage, reason := "checking_duties", ""
	switch {
	case !registered:
		stage, reason = "blocked", "no registered gateway lease"
	case usable == 0:
		stage, reason = "blocked", "gateway history unconfirmed"
	case s.role == SequencerRole:
		stage = "waiting_open"
	}
	s.reportGateways(ctx, parent, usable, stage, reason)
	return registered
}
