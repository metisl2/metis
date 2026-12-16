package p2p

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/protocol"
)

// AuctionRoutes owns discovery only. Background work cannot dial or
// replace a Circuit. Every round still gets a private AuctionCircuit.
type AuctionRoutes struct {
	mu      sync.Mutex
	targets map[uint64]*auctionTarget
	slots   chan struct{}
	workers sync.WaitGroup
	closed  bool
}

type auctionTarget struct {
	key         protocol.KeyRecord
	gateways    map[peer.ID]*routeLookup
	preferred   peer.ID
	circuit     network.Conn
	lastSuccess time.Time
}
type routeLookup struct {
	routes          []protocol.SignedRoute
	completed, next time.Time
	pending         chan struct{}
}

// Retain entries only for the same permanent index and signing authority.
func (r *AuctionRoutes) Roster(keys map[uint64]protocol.KeyRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if r.targets == nil {
		r.targets = make(map[uint64]*auctionTarget)
		r.slots = make(chan struct{}, 16)
	}
	for idx, t := range r.targets {
		if k, ok := keys[idx]; !ok || k != t.key {
			delete(r.targets, idx)
		}
	}
	for idx, k := range keys {
		if r.targets[idx] == nil {
			r.targets[idx] = &auctionTarget{key: k, gateways: make(map[peer.ID]*routeLookup)}
		}
	}
}

func (r *AuctionRoutes) Close() {
	r.mu.Lock()
	r.closed = true
	clear(r.targets)
	r.mu.Unlock()
	r.workers.Wait()
}

func (r *AuctionRoutes) lookup(ctx context.Context, h *Host, g peer.AddrInfo, idx uint64, l *routeLookup) {
	if l.pending != nil {
		return
	}
	l.pending = make(chan struct{})
	r.workers.Go(func() {
		ctx, stop := context.WithTimeout(ctx, ArchiveLookupTimeout)
		defer stop()
		var routes []protocol.SignedRoute
		var err error
		select {
		case r.slots <- struct{}{}:
			routes, err = h.lookupCandidates(ctx, g, protocol.SequencerRoute(idx))
			<-r.slots
		case <-ctx.Done():
			err = ctx.Err()
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if err == nil {
			l.routes = routes
		}
		l.completed = time.Now()
		l.next = l.completed.Add(time.Second)
		if err == nil && len(routes) > 0 {
			l.next = l.completed.Add(time.Duration(protocol.RouteLifetimeSeconds/2) * time.Second)
			for _, route := range routes {
				at := time.Unix(int64(route.Record.Expires), 0).Add(-ArchiveLookupTimeout) // #nosec G115 -- verified live route
				if at.Before(l.next) {
					l.next = at
				}
			}
		}
		close(l.pending)
		l.pending = nil
	})
}

func (t *auctionTarget) snapshot(d *AuctionCircuit) bool {
	d.prepared = make([][]protocol.SignedRoute, len(d.Gateways))
	available := false
	d.Host.lock.RLock()
	defer d.Host.lock.RUnlock()
	for i, g := range d.Gateways {
		l := t.gateways[g.ID]
		if l == nil || d.Host.Network().Connectedness(g.ID) != network.Connected {
			continue
		}
		for _, route := range l.routes {
			if d.Host.authority.AllowsRegisteredRoute(&route.Record, routeTime()) {
				d.prepared[i] = append(d.prepared[i], route)
				available = true
			}
		}
	}
	if t.circuit != nil && !t.circuit.IsClosed() {
		for i, g := range d.Gateways {
			if g.ID == t.preferred && slices.ContainsFunc(d.prepared[i], func(route protocol.SignedRoute) bool { return peer.ID(route.Record.Peer) == t.circuit.RemotePeer() }) {
				d.gateway, d.circuit = t.preferred, t.circuit
			}
		}
	}
	return available
}

func (r *AuctionRoutes) Prepare(ctx context.Context, d *AuctionCircuit) {
	r.mu.Lock()
	t := r.targets[d.Target]
	if t == nil {
		r.mu.Unlock()
		return
	}
	if t.circuit != nil && t.circuit.IsClosed() {
		if l := t.gateways[t.preferred]; l != nil {
			l.next = time.Time{}
		}
		t.circuit = nil
	}
	snapshotAt := time.Now()
	warm := t.snapshot(d)
	var pending []chan struct{}
	for _, g := range d.Gateways {
		if d.Host.Network().Connectedness(g.ID) != network.Connected {
			delete(t.gateways, g.ID)
			continue
		}
		l := t.gateways[g.ID]
		if l == nil {
			l = &routeLookup{}
			t.gateways[g.ID] = l
		}
		if !warm || !time.Now().Before(l.next) {
			r.lookup(ctx, d.Host, g, d.Target, l)
		}
		if l.pending != nil {
			pending = append(pending, l.pending)
		}
	}
	r.mu.Unlock()
	prepare, cancel := context.WithTimeout(ctx, ArchiveLookupTimeout)
	defer cancel()
	if !warm {
		// A slow lookup can outlive preparation. Preserve the verified results
		// already available for the independently budgeted Open exchange.
	wait:
		for _, done := range pending {
			select {
			case <-done:
			case <-prepare.Done():
				break wait
			}
		}
		r.mu.Lock()
		snapshotAt = time.Now()
		t.snapshot(d)
		r.mu.Unlock()
	}
	d.observePreparation(warm)
	r.trackAttempts(d, t, snapshotAt)
	if prepare.Err() != nil {
		return
	}
	if d.prepare(prepare, d.prepared) {
		d.onSuccess()
	} else {
		d.onExhausted()
	}
}

// Preparation and Bid use the same route snapshot. Neither may invalidate
// a newer discovery result or another round's successful connection.
func (r *AuctionRoutes) trackAttempts(d *AuctionCircuit, t *auctionTarget, snapshotAt time.Time) {
	lastUse := snapshotAt
	d.onSuccess = func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.targets[d.Target] == t {
			lastUse = time.Now()
			t.preferred, t.circuit, t.lastSuccess = d.gateway, d.circuit, lastUse
		}
	}
	d.onExhausted = func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.targets[d.Target] != t || t.lastSuccess.After(lastUse) {
			return
		}
		// A warm lookup can finish while dialing the previous snapshot.
		// Keep its result and let the next Prepare refresh only stale groups.
		for i, group := range d.prepared {
			l := t.gateways[d.Gateways[i].ID]
			if len(group) != 0 && l != nil && !l.completed.After(snapshotAt) {
				l.next = time.Time{}
			}
		}
	}
}

func (d *AuctionCircuit) observePreparation(warm bool) {
	if n := d.Host.metrics.Load(); n != nil {
		label := "cold"
		if warm {
			label = "warm"
		}
		count := 0
		for _, group := range d.prepared {
			if len(group) != 0 {
				count++
			}
		}
		n.RoutePreparations.WithLabelValues(label, strconv.Itoa(count)).Inc()
	}
}
