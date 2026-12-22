package noderun

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

type publicEvidence struct {
	Push, LargePull, Announcements              uint64
	Headers                                     uint64
	HeaderHeight                                uint64
	HeaderParent                                common.Hash
	HeaderReceived                              time.Time
	HeaderTiming                                string
	ActiveOpen, ActiveSelection, ActiveRecovery uint64
	Selection, Recovery                         p2p.AuctionRef
	LastActiveHeight, ObservedParent            uint64
	HistoryPeer                                 string
	FirstSource                                 string
	FirstSourceThrough                          uint64
}

func (s *service) startExchange(ctx context.Context, plan exchangePlan) error {
	if plan.publishAuctions {
		s.auctionOut = p2p.NewAuctionPublisher(s.gateways)
		s.workers.Go(func() { s.auctionOut.Run(ctx, s.host, &s.active) })
	}
	s.events = make(chan common.Hash, 128)
	s.headerWake = make(chan struct{}, 1)
	s.inventoryWake = make(chan struct{}, 1)
	s.pool.OnAdmission = func(h common.Hash) {
		select {
		case s.events <- h:
		default:
			if s.metrics != nil {
				s.metrics.Dropped.WithLabelValues().Inc()
			}
		}
	}
	seeds := plan.seeds
	var gateways []peer.ID
	for _, seed := range seeds {
		gateways = append(gateways, seed.ID)
	}
	auctions := auctionSubscriber{s, gateways}
	if plan.mesh {
		mesh, err := s.host.JoinPublic(ctx, seeds, s.validateTransactionGossip, s.headerExchange().ValidateGossip, auctions.validate)
		if err != nil {
			return err
		}
		s.mesh = mesh

		s.active.Serve(s.host)
		if !s.observer {
			s.host.ServeAuctionPublication(ctx, mesh.Auctions, s.acceptPublication)
		}
		s.headers = make(chan protocol.SignedHeader, p2p.HeaderPageSize)
		s.host.Handle(p2p.HeadersByRange, s.headerExchange().ServeRange)
		s.workers.Go(func() { s.publishHeaders(ctx) })
	}
	s.serveTransactions(ctx, plan.public)
	s.workers.Go(func() { s.propagateTransactions(ctx) })
	if plan.discover {
		s.workers.Go(func() { s.discover(ctx, seeds, auctions) })
	}
	return nil
}

func (s *service) publishHeaders(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case h := <-s.headers:
			_ = s.mesh.PublishHeader(ctx, h)
		}
	}
}

func (s *service) propagateTransactions(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case hash := <-s.events:
			s.broadcastTransaction(ctx, hash)
		}
	}
}

type syncProgress struct {
	State  string
	Source peer.ID `json:",omitempty"`
	Reason string
}

const (
	waitingSource  = "waiting_source"
	waitingHeader  = "waiting_header"
	blockedHistory = "blocked_history"
	syncingHistory = "syncing"
	safetyHalt     = "safety_halt"
)

// Only the public history loop consumes progress and owns the schedule.
// Core nodes already have a role loop for their configured Gateways.
func (s *service) discover(ctx context.Context, seeds []peer.AddrInfo, auctions auctionSubscriber) {
	deadline := time.Now().Add(p2p.ArchiveLookupTimeout)
	inventoryTick := time.NewTicker(time.Second)
	defer inventoryTick.Stop()
	wake(s.inventoryWake)
	if s.mesh == nil {
		s.pollInventories(ctx, inventoryTick.C, seeds, deadline, auctions)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if len(seeds) > 0 {
		s.workers.Go(func() { s.maintainSeeds(ctx, seeds, time.Second) })
	}
	var initialArchives <-chan struct{}
	if len(s.archives) > 0 {
		first := make(chan struct{})
		initialArchives = first
		s.workers.Go(func() { s.maintainArchives(ctx, deadline, first) })
	}
	s.workers.Go(func() { s.pollInventories(ctx, inventoryTick.C, seeds, deadline, auctions) })
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var preferred peer.ID
	q := s.schedule()
	for ctx.Err() == nil {
		sources := s.historySources(s.publicSources(seeds, preferred, deadline))
		// Admitted Archives can serve immediately. Allow fallback to seeds
		// and other peers after the first lookup pass, including failures.
		if initialArchives != nil {
			sources = slices.DeleteFunc(sources, func(id peer.ID) bool { return !slices.Contains(s.archives, id) })
		}
		for id := range q.attempts {
			if !slices.Contains(sources, id) {
				delete(q.attempts, id)
			}
		}
		result := s.syncSources(ctx, sources, q)
		if result.State == safetyHalt {
			telemetry.Log(ctx, slog.LevelError, "history synchronization halted")
			return
		}
		if result.State == syncingHistory && slices.Contains(s.archives, result.Source) {
			preferred = result.Source
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-initialArchives:
			initialArchives = nil
		case <-s.host.Progress():
		case <-q.retry():
		case <-s.headerWake:
		}
	}
}

// Dialing and DHT lookups may take longer than a history retry. Connection
// admission wakes the history loop independently of the remaining dials.
func (s *service) maintainSeeds(ctx context.Context, seeds []peer.AddrInfo, timeout time.Duration) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		for _, seed := range seeds {
			attempt, cancel := context.WithTimeout(ctx, timeout)
			_ = s.host.Connect(attempt, seed)
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *service) maintainArchives(ctx context.Context, deadline time.Time, first chan<- struct{}) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		if !s.awaitingRouting(deadline) {
			for _, id := range s.archives {
				err := s.mesh.ConnectArchive(ctx, s.host, id)
				if err == nil && first != nil {
					// Connect can return before the initial Status exchange.
					_, _, err = s.host.RemoteProgress(ctx, id)
				}
				if err != nil && ctx.Err() == nil && s.metrics != nil {
					s.metrics.Failures.WithLabelValues(syncFailure(err, false)).Inc()
				}
			}
			if first != nil {
				close(first)
				first = nil
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *service) awaitingRouting(deadline time.Time) bool {
	return len(s.archives) > 0 && s.mesh.Routing.RoutingTable().Size() == 0 && time.Now().Before(deadline)
}

// One worker owns all inventory cursors. Hints coalesce while it waits for
// a peer, and a history wake never initiates an inventory sweep.
func (s *service) pollInventories(ctx context.Context, tick <-chan time.Time, seeds []peer.AddrInfo, deadline time.Time, auctions auctionSubscriber) {
	cursors := make(map[peer.ID]common.Hash)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
		case <-s.inventoryWake:
		}
		s.refreshInventories(ctx, s.publicSources(seeds, "", deadline), cursors, auctions)
	}
}

func (s *service) refreshInventories(ctx context.Context, sources []peer.ID, cursors map[peer.ID]common.Hash, auctions auctionSubscriber) {
	// Configured peers remain candidates across disconnects. Dynamic
	// peers lose their cursor when they leave the candidate set.
	for id := range cursors {
		if !slices.Contains(sources, id) {
			delete(cursors, id)
		}
	}
	for _, id := range sources {
		if ctx.Err() != nil {
			return
		}
		if s.observer {
			if len(s.host.Network().ConnsToPeer(id)) == 0 {
				continue
			}
			auctions.refresh(ctx, id)
		}
		next := s.host.PullInventory(ctx, id, cursors[id], s.pullTransactions)
		if next == (common.Hash{}) {
			delete(cursors, id)
		} else {
			cursors[id] = next
		}
	}
}

// A responsive peer at the same head can coexist with another peer missing required replay inputs.
func (s *service) syncSources(ctx context.Context, sources []peer.ID, q *syncSchedule) syncProgress {
	result := syncProgress{State: waitingSource, Reason: "discovering history sources"}
choose:
	for _, id := range sources {
		if ctx.Err() != nil {
			break
		}
		attempt := s.syncFrom(ctx, id, q)
		switch attempt.State {
		case safetyHalt, syncingHistory:
			result = attempt
			for _, other := range sources {
				if other != id && !q.attempts[other].noHeaders {
					delete(q.attempts, other)
				}
			}
			break choose
		case blockedHistory:
			if result.State != blockedHistory {
				result = attempt
			}
		case waitingHeader:
			if result.State != blockedHistory {
				result = attempt
			}
		case waitingSource:
			if result.Source == "" {
				result = attempt
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if result.State != safetyHalt && s.node.Halted() {
		result = syncProgress{State: safetyHalt, Reason: consensus.ErrSafetyHalt.Error()}
	}
	if s.lastSyncState != result.State {
		telemetry.Log(ctx, slog.LevelInfo, "sync state changed", "state", result.State)
	}
	s.lastSyncState = result.State
	s.setProgress(result)
	return result
}

func (s *service) syncFrom(ctx context.Context, id peer.ID, q *syncSchedule) (out syncProgress) {
	ctx, end := telemetry.Start(ctx, "node", "sync")
	defer func() {
		result := "ok"
		switch out.State {
		case blockedHistory, safetyHalt:
			result = "error"
		case waitingSource:
			result = "unavailable"
		}
		end(result)
	}()
	s.mu.Lock()
	if s.node.Halted() {
		s.mu.Unlock()
		return syncProgress{State: safetyHalt, Reason: consensus.ErrSafetyHalt.Error()}
	}
	s.setProgress(syncProgress{State: "checking_source", Source: id})
	s.mu.Unlock()
	// Admission signals Progress when Status completes. Waiting for it here
	// would serialize already admitted sources behind a pending seed.
	paths := s.host.ProgressPaths(id)
	sample := preferredPath(paths, q.attempts[id].target.connection)
	if sample.Connection == "" {
		delete(q.attempts, id)
		return syncProgress{waitingSource, id, "no fresh connection"}
	}
	s.mu.Lock()
	target := syncTarget{connection: sample.Connection, local: s.node.Head(), remote: sample.Head, observed: s.node.ObservedHeight()}
	s.mu.Unlock()
	if wait := s.historyWait(id, target, q); wait.State != "" {
		if a := q.attempts[id]; !a.noHeaders {
			s.confirmMismatches(id, &a, paths, target.local)
			q.attempts[id] = a
		}
		return wait
	}
	err := s.pullStep(ctx, id, target.local, false, func(work context.Context, step *historyStep) error {
		return s.refreshPublicHistory(p2p.WithHistoryPath(work, id, sample.Connection), step)
	})
	advanced := s.commonHead().H > target.local.H
	if errors.Is(err, p2p.ErrNoHeaderService) {
		q.attempts[id] = syncAttempt{target: target, noHeaders: true}
		return syncProgress{waitingSource, id, err.Error()}
	}
	return s.recordPage(ctx, id, q, target, sample, paths, advanced, err)
}

func (s *service) recordPage(ctx context.Context, id peer.ID, q *syncSchedule, target syncTarget, sample p2p.ProgressPath, paths []p2p.ProgressPath, advanced bool, err error) syncProgress {
	remote := target.remote
	installed := s.commonHead()
	if err == nil && !advanced && remote.H > installed.H {
		err = p2p.ErrMissingHistory
	}
	if err == nil && installed.H == remote.H {
		if installed != remote {
			err = errors.New("advertised head differs from installed history")
		} else {
			// The page already confirmed this sample. No trailing empty probe.
			target.local = installed
			if target.observed <= installed.H {
				target.observed = 0
			}
		}
	}
	// A signed observation may precede installation at this peer.
	// Keep probing the missing suffix without blaming an honest source.
	waiting := err == nil && !advanced && target.observed > target.local.H
	if ctx.Err() != nil || errors.Is(err, errSyncing) {
		return syncProgress{waitingSource, id, "history interrupted"}
	}
	if advanced && err != nil {
		target.local = installed
	}
	previous := q.attempts[id].compared
	q.record(id, target, err != nil || waiting)
	a := q.attempts[id]
	a.compared = previous
	// Only paths present when this request started share its backoff.
	// Later Status checks must not enroll a replacement connection.
	if a.next.IsZero() {
		// Reuse the exact checked sample on a hit without rereading its
		// historical record on every unrelated scheduler wakeup.
		a.paths = []pathCheck{{sample: sample}}
	} else {
		for _, path := range paths {
			a.paths = append(a.paths, pathCheck{sample: path})
		}
	}
	s.confirmMismatches(id, &a, s.host.ProgressPaths(id), installed)
	a.waiting = waiting
	q.attempts[id] = a
	if needsConfirmation(err, installed, remote) {
		s.host.RequestRefresh(id, sample)
	}
	if s.metrics != nil && err != nil && !errors.Is(ctx.Err(), context.Canceled) {
		s.metrics.Failures.WithLabelValues(syncFailure(err, len(s.host.Network().ConnsToPeer(id)) != 0)).Inc()
	}
	switch {
	case errors.Is(err, consensus.ErrSafetyHalt):
		return syncProgress{safetyHalt, id, err.Error()}
	case err != nil:
		if len(s.host.Network().ConnsToPeer(id)) == 0 {
			return syncProgress{waitingSource, id, err.Error()}
		}
		return syncProgress{blockedHistory, id, err.Error()}
	case advanced:
		return syncProgress{syncingHistory, id, ""}
	default:
		return syncProgress{waitingHeader, id, ""}
	}
}

// A negative protocol response applies only to this connection and expires
// when Identify advertises the service. Do not cache it as a completed page.
func (s *service) historyWait(id peer.ID, target syncTarget, q *syncSchedule) syncProgress {
	if a := q.attempts[id]; a.noHeaders && a.target.connection == target.connection {
		if supported, _ := s.host.Peerstore().FirstSupportedProtocol(id, p2p.HeadersByRange.ID()); supported == "" {
			return syncProgress{waitingSource, id, p2p.ErrNoHeaderService.Error()}
		}
		delete(q.attempts, id)
	}
	if due, done := q.due(id, target); !due {
		if done || q.attempts[id].waiting {
			return syncProgress{waitingHeader, id, ""}
		}
		return syncProgress{blockedHistory, id, errRetryPending.Error()}
	}
	return syncProgress{}
}

// Keep configured and routed candidates while Identify is pending. A
// transaction-only peer is useful for inventory but cannot serve history.
func (s *service) historySources(inventory []peer.ID) []peer.ID {
	// Preserve the initial archive routing wait before considering other peers.
	if len(inventory) == 0 && len(s.archives) != 0 {
		return nil
	}
	var history []peer.ID
	for _, id := range inventory {
		method, _ := s.host.Peerstore().FirstSupportedProtocol(id, p2p.HeadersByRange.ID(), p2p.TransactionInventory.ID())
		if method != p2p.TransactionInventory.ID() || len(s.host.Network().ConnsToPeer(id)) == 0 {
			history = append(history, id)
		}
	}
	for _, id := range s.host.Network().Peers() {
		if slices.Contains(inventory, id) {
			continue
		}
		if method, _ := s.host.Peerstore().FirstSupportedProtocol(id, p2p.HeadersByRange.ID()); method != "" {
			history = append(history, id)
		}
	}
	return history
}

func (s *service) publicSources(seeds []peer.AddrInfo, preferred peer.ID, discoveryDeadline time.Time) []peer.ID {
	var sources []peer.ID
	if s.mesh == nil {
		for _, g := range s.gateways {
			sources = append(sources, g.ID)
		}
		return sources
	}
	if s.awaitingRouting(discoveryDeadline) {
		return nil
	}
	if preferred != "" {
		sources = append(sources, preferred)
	}
	for _, id := range s.archives {
		if id != preferred {
			sources = append(sources, id)
		}
	}
	for _, seed := range seeds {
		if !slices.Contains(sources, seed.ID) {
			sources = append(sources, seed.ID)
		}
	}
	for _, id := range s.mesh.InventoryPeers(s.host) {
		if !slices.Contains(sources, id) {
			sources = append(sources, id)
		}
	}
	return sources
}

func syncFailure(err error, connected bool) string {
	switch {
	case errors.Is(err, consensus.ErrSafetyHalt):
		return "conflict"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, protocol.ErrUnsupportedVersion):
		return "unsupported_version"
	case errors.Is(err, p2p.ErrNoHeaderService):
		return "no_header_service"
	case errors.Is(err, errSyncing):
		return "superseded"
	case telemetry.Result(err) == "timeout":
		return "timeout"
	case errors.Is(err, p2p.ErrMissingWitness):
		return "missing_witness"
	case errors.Is(err, p2p.ErrMissingHistory):
		return "missing_history"
	case errors.Is(err, consensus.ErrInvalidSignedHeader), errors.Is(err, p2p.ErrInvalidHeaderPage):
		return "invalid_header"
	case errors.Is(err, p2p.ErrInvalidBundle):
		return "invalid_bundle"
	case !connected:
		return "source_unavailable"
	default:
		return "other"
	}
}
