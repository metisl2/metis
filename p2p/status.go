package p2p

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	multistream "github.com/multiformats/go-multistream"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
)

const (
	headBytes                = 3*8 + 4*common.HashLength
	statusBytes              = 3*common.HashLength + headBytes
	statusHandshakeTimeout   = 2 * time.Second
	statusRefreshInterval    = 12 * time.Second
	statusListenerInterval   = 15 * time.Second
	statusRefreshMinInterval = time.Second
	statusRefreshTimeout     = 2 * time.Second
	headUpdateMinInterval    = 100 * time.Millisecond
	headUpdateSendTimeout    = 500 * time.Millisecond
)

type Status struct {
	NetworkInstanceID, ConsensusGenesisID, ExecutionGenesisHash common.Hash
	Head                                                        protocol.Head
}

var errIdentity = errors.New("network identity mismatch")

// Host.lock protects the installed snapshot, admission and remote observations.
// A relay circuit has its own state even when another path reaches the same peer.
type connectionState struct {
	sentGeneration             uint64
	failures                   int
	confirmations              uint64
	drained                    chan struct{}
	uses                       map[*auctionUse]struct{}
	replacing                  bool
	ctx                        context.Context
	cancel                     context.CancelFunc
	ready, send, refresh       chan struct{}
	admitted, accepting, stale bool
	remote                     protocol.Head
	// Every Status orders concurrent replies. Only changed contents
	// distinguish requests for a new Head during an in-flight refresh.
	generation, headRevision, refreshRevision uint64
	refreshing                                bool
	confirmed                                 time.Time
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (h *Host) Progress() <-chan struct{} { return h.progress }

func (h *Host) localStatus() Status { return h.sampleStatus(nil) }

func (h *Host) startProgress() {
	h.progress = make(chan struct{}, 1)
	h.snapshot = h.newSnapshot(h.authority.Head, 1)
	h.broadcast = make(chan struct{}, 1)
	h.stopBroadcast = make(chan struct{})
	h.servicing.Go(h.broadcastHeads)
	h.connections = make(map[string]*connectionState)
	h.handleStream(context.Background(), status, nil, h.acceptStatus)
	h.handleStream(context.Background(), headUpdate, nil, h.receiveUpdate)
	h.Network().Notify(&network.NotifyBundle{
		ConnectedF: func(_ network.Network, c network.Conn) { h.track(c) },
		DisconnectedF: func(_ network.Network, c network.Conn) {
			h.lock.Lock()
			if st := h.connections[c.ID()]; st != nil {
				delete(h.connections, c.ID())
				h.removeRecipient(st)
				st.cancel()
				// A rejected dial has no cached progress to invalidate. Waking
				// discovery here would immediately redial an incompatible seed.
				if st.admitted {
					signal(h.progress)
				}
			}
			h.lock.Unlock()
		},
	})
	for _, c := range h.Network().Conns() {
		h.track(c)
	}
}

// The swarm may expose a connection to a stream caller before ConnectedF returns.
func (h *Host) track(c network.Conn) *connectionState {
	h.lock.Lock()
	defer h.lock.Unlock()
	if h.closing || c.IsClosed() {
		return nil
	}
	if st := h.connections[c.ID()]; st != nil {
		return st
	}
	ctx, cancel := context.WithCancel(network.WithAllowLimitedConn(context.Background(), "connection status"))
	st := &connectionState{ctx: ctx, cancel: cancel, ready: make(chan struct{}), send: make(chan struct{}, 1), refresh: make(chan struct{}, 1)}
	h.connections[c.ID()] = st
	h.servicing.Go(func() { h.runConnection(c, st) })
	return st
}

func (h *Host) waitReady(ctx context.Context, c network.Conn) error {
	st := h.track(c)
	if st == nil {
		return network.ErrNoConn
	}
	select {
	case <-st.ready:
		if st.ctx.Err() != nil || c.IsClosed() {
			return network.ErrNoConn
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-st.ctx.Done():
		return network.ErrNoConn
	}
}

// RemoteProgress reads the last announcement without opening an application stream.
func (h *Host) RemoteProgress(ctx context.Context, id peer.ID) (protocol.Head, string, error) {
	conns := h.Network().ConnsToPeer(id)
	for {
		if err := ctx.Err(); err != nil {
			return protocol.Head{}, "", err
		}
		head, path, pending := h.cachedProgress(conns)
		if path != "" {
			return head, path, nil
		}
		if pending < 0 {
			return protocol.Head{}, "", network.ErrNoConn
		}
		if err := h.waitReady(ctx, conns[pending]); err != nil {
			conns = slices.Delete(conns, pending, pending+1)
		}
	}
}

// CachedProgress never waits for admission, including inside a signing window.
func (h *Host) CachedProgress(id peer.ID) (protocol.Head, string) {
	head, path, _ := h.cachedProgress(h.Network().ConnsToPeer(id))
	return head, path
}

func (h *Host) cachedProgress(conns []network.Conn) (head protocol.Head, path string, pending int) {
	pending = -1
	h.lock.RLock()
	for i, c := range conns {
		if c.IsClosed() {
			continue
		}
		st := h.connections[c.ID()]
		if st == nil || !st.admitted {
			pending = i
			continue
		}
		// A dropped announcement on one circuit must not hide progress
		// on another. Keep the first path on ties to avoid rescheduling.
		if st.drained == nil && !st.stale && (path == "" || st.remote.H > head.H) {
			head, path = st.remote, c.ID()
		}
	}
	h.lock.RUnlock()
	return head, path, pending
}

// RequestRefresh only confirms the connection and revision that supplied
// a suspicious declaration, even if the data stream used another path.
func (h *Host) RequestRefresh(id peer.ID, sample ProgressPath) {
	for _, c := range h.Network().ConnsToPeer(id) {
		if c.ID() != sample.Connection || c.IsClosed() {
			continue
		}
		h.lock.RLock()
		st := h.connections[c.ID()]
		if st != nil && st.admitted && st.drained == nil && st.headRevision == sample.Revision && st.remote == sample.Head {
			if st.refreshing && st.refreshRevision == sample.Revision {
				h.statusTrigger("coalesced")
			} else {
				select {
				case st.refresh <- struct{}{}:
				default:
					h.statusTrigger("coalesced")
				}
			}
		}
		h.lock.RUnlock()
		return
	}
}

func (h *Host) statusTrigger(trigger string) {
	if n := h.metrics.Load(); n != nil {
		n.StatusTriggers.WithLabelValues(trigger).Inc()
	}
}

func silenceInterval(dir network.Direction) time.Duration {
	if dir == network.DirInbound {
		return statusListenerInterval
	}
	return statusRefreshInterval
}

func (h *Host) runConnection(c network.Conn, st *connectionState) {
	ctx, cancel := context.WithTimeout(st.ctx, statusHandshakeTimeout)
	var err error
	if c.Stat().Direction == network.DirOutbound {
		h.statusTrigger("initial")
		err = h.exchangeStatus(ctx, c, st)
	} else {
		select {
		case <-st.ready:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	cancel()
	if err != nil {
		_ = c.Close()
		return
	}
	// Keep notification delivery independent of a stalled refresh.
	done := make(chan struct{})
	go func() { defer close(done); h.sendUpdates(c, st) }()
	defer func() { st.cancel(); <-done }()
	silence := silenceInterval(c.Stat().Direction)
	timer := time.NewTimer(silence)
	defer timer.Stop()
	var last time.Time

	urgent := false
	for {
		select {
		case <-st.ctx.Done():
			return
		case <-st.refresh:
			urgent = true
		case <-timer.C:
		}
		h.lock.RLock()
		due, trigger := st.refreshDue(last, silence, urgent)
		h.lock.RUnlock()
		if wait := time.Until(due); wait > 0 {
			timer.Reset(wait)
			continue
		}
		h.statusTrigger(trigger)
		urgent = false
		last = time.Now()
		h.lock.RLock()
		confirmation := st.confirmations
		h.lock.RUnlock()
		ctx, cancel := context.WithTimeout(st.ctx, statusRefreshTimeout)
		err = h.exchangeStatus(ctx, c, st)
		cancel()
		if errors.Is(err, errIdentity) {
			_ = c.Close()
			return
		}
		if err != nil && h.refreshFailed(st, confirmation) && h.drainConnection(st) {
			_ = c.Close()
			return
		}
		// A reverse confirmation can supersede this exchange. Its timestamp
		// remains the silence origin even when our stream finishes later.
		h.lock.RLock()
		due, _ = st.refreshDue(last, silence, false)
		h.lock.RUnlock()
		timer.Reset(time.Until(due))
	}
}

// A reverse Status accepted while our stream was pending supersedes its
// failure. Progress alone never authenticates another Status exchange.
func (h *Host) refreshFailed(st *connectionState, confirmed uint64) bool {
	h.lock.Lock()
	defer h.lock.Unlock()
	if st.confirmations != confirmed || st.ctx.Err() != nil {
		return false
	}
	st.stale = true
	st.failures++
	if st.failures == 2 {
		st.drained = make(chan struct{}, 1)
		h.removeRecipient(st)
		if len(st.uses) == 0 {
			signal(st.drained)
		}
	}
	signal(h.progress)
	return true
}

func (h *Host) drainConnection(st *connectionState) bool {
	h.lock.RLock()
	drained := st.drained
	h.lock.RUnlock()
	if drained == nil {
		return false
	}
	select {
	case <-st.ctx.Done():
	case <-drained:
	}
	return true
}

func (h *Host) acceptingStream(c network.Conn, m method) bool {
	if m == status {
		return true
	}
	h.lock.RLock()
	defer h.lock.RUnlock()
	st := h.connections[c.ID()]
	return st != nil && (st.drained == nil || m == l1Witness || m == BidUpdate)
}

type observationKind uint8

const (
	announcement observationKind = iota
	statusRequest
	statusReply
)

func (h *Host) observe(st *connectionState, head protocol.Head, kind observationKind, generation uint64) {
	fromStatus := kind != announcement
	h.lock.Lock()
	defer h.lock.Unlock()
	if st.ctx.Err() != nil || st.drained != nil {
		return
	}
	if fromStatus && generation != st.generation && head.H <= st.remote.H && head != st.remote {
		// A newer stream completed during this exchange.
		return
	}
	// Only a reply to our own fresh query can confirm a rollback.
	if kind != statusReply && head.H < st.remote.H {
		signal(st.refresh)
		return
	}
	if !fromStatus && head.H == st.remote.H && head != st.remote {
		signal(st.refresh)
	}
	if fromStatus {
		st.confirmations++
		st.failures = 0
	}
	changed := !st.admitted || st.stale || head != st.remote
	if !st.admitted || fromStatus || head.H > st.remote.H {
		st.confirmed = time.Now()
		st.stale = false
	}
	if !st.admitted || head != st.remote || fromStatus {
		if head != st.remote {
			st.headRevision++
		}
		st.remote = head
		h.metrics.Load().ObserveRemote(head.H, head.E)
		st.generation++
		if !st.admitted {
			st.admitted = true
			h.recipients = append(slices.Clip(h.recipients), st)
			if h.snapshot != nil && st.sentGeneration < h.snapshot.generation {
				signal(st.send)
			}
			close(st.ready)
		}
		if changed {
			signal(h.progress)
		}
	}
}

func (h *Host) decodeStatus(raw []byte) (Status, error) {
	var remote Status
	if err := Decode(raw, &remote); err != nil {
		return remote, err
	}
	if remote.NetworkInstanceID != h.instance || remote.ConsensusGenesisID != h.consensusGenesis || remote.ExecutionGenesisHash != h.executionGenesis {
		return remote, errIdentity
	}
	return remote, nil
}

func (h *Host) acceptStatus(_ context.Context, s network.Stream) (err error) {
	c := s.Conn()
	st := h.track(c)
	if st == nil {
		return network.ErrNoConn
	}
	h.lock.Lock()
	initial := !st.admitted
	if initial && (st.accepting || c.Stat().Direction != network.DirInbound) {
		h.lock.Unlock()
		return errors.New("unexpected initial status")
	}
	if initial {
		st.accepting = true
	}
	gen := st.generation
	h.lock.Unlock()
	defer func() {
		if err != nil && (initial || errors.Is(err, errIdentity)) {
			_ = c.Close()
		}
	}()
	raw, err := readScopedFrame(bufio.NewReader(s), requestFrame, statusBytes, false, s.Scope())
	if err != nil {
		return err
	}
	remote, err := h.decodeStatus(raw)
	if err != nil {
		return err
	}
	local := h.sampleStatus(st)
	body, err := protocol.MarshalSSZ(&local)
	if err != nil {
		return err
	}
	if err = writeFrame(s, responseFrame, body, statusBytes, false); err != nil {
		return err
	}
	if err = writeFrame(s, terminalFrame, nil, 0, false); err != nil {
		return err
	}
	h.observe(st, remote.Head, statusRequest, gen)
	return nil
}

func (h *Host) exchangeStatus(ctx context.Context, c network.Conn, st *connectionState) (retErr error) {
	ctx, finish := h.request(ctx, status, "outbound")
	defer func() { finish(telemetry.Result(retErr)) }()
	h.lock.Lock()
	gen := st.generation
	if st.admitted {
		// A timer and a business request can become ready together.
		select {
		case <-st.refresh:
		default:
		}
		st.refreshing, st.refreshRevision = true, st.headRevision
		defer func() {
			h.lock.Lock()
			st.refreshing = false
			h.lock.Unlock()
		}()
	}
	h.lock.Unlock()
	rawStream, err := c.NewStream(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = rawStream.Close() }()
	s, err := h.negotiate(ctx, rawStream, status)
	if err != nil {
		return err
	}
	s = h.observeStream(s, false)
	stop := context.AfterFunc(ctx, func() { _ = s.Reset() })
	defer stop()
	local := h.sampleStatus(st)
	body, err := protocol.MarshalSSZ(&local)
	if err != nil {
		return err
	}
	if err = writeFrame(s, requestFrame, body, statusBytes, false); err != nil {
		return err
	}
	r := bufio.NewReader(s)
	raw, err := readScopedFrame(r, responseFrame, statusBytes, false, s.Scope())
	if err != nil {
		return err
	}
	remote, err := h.decodeStatus(raw)
	if err != nil {
		return err
	}
	if _, err = readFrame(r, terminalFrame, 0, false); err != nil {
		return err
	}
	h.observe(st, remote.Head, statusReply, gen)
	return nil
}

func (h *Host) receiveUpdate(_ context.Context, s network.Stream) error {
	raw, err := readScopedFrame(bufio.NewReader(s), requestFrame, headBytes, false, s.Scope())
	if err != nil {
		return err
	}
	var head protocol.Head
	if err = Decode(raw, &head); err != nil {
		return err
	}
	if st := h.track(s.Conn()); st != nil {
		h.observe(st, head, announcement, 0)
	}
	return nil
}

func (h *Host) sendUpdates(c network.Conn, st *connectionState) {
	var next time.Time
	for {
		select {
		case <-st.ctx.Done():
			return
		case <-st.send:
		}
		if wait := time.Until(next); wait > 0 {
			select {
			case <-st.ctx.Done():
				return
			case <-time.After(wait):
			}
			select {
			case <-st.send:
			default:
			}
		}
		h.lock.Lock()
		snapshot := h.snapshot
		if h.connections[c.ID()] != st || st.drained != nil || st.ctx.Err() != nil || c.IsClosed() {
			h.lock.Unlock()
			return
		}
		if st.sentGeneration >= snapshot.generation {
			h.lock.Unlock()
			continue
		}
		st.sentGeneration = snapshot.generation
		h.lock.Unlock()
		next = time.Now().Add(headUpdateMinInterval)
		h.sendUpdate(st.ctx, c, snapshot)
	}
}

func (h *Host) sendUpdate(parent context.Context, c network.Conn, snapshot *headSnapshot) {
	ctx, cancel := context.WithTimeout(parent, headUpdateSendTimeout)
	defer cancel()
	ctx, finish := h.request(ctx, headUpdate, "outbound")
	raw, err := c.NewStream(ctx)
	defer func() { finish(telemetry.Result(err)) }()
	if err != nil {
		return
	}
	defer func() { _ = raw.Close() }()
	s, err := h.negotiate(ctx, raw, headUpdate)
	if err == nil {
		var data []byte
		data, err = snapshot.encode()
		if err == nil {
			err = writeFrame(h.observeStream(s, false), requestFrame, data, headBytes, false)
		}
	}
	if err != nil {
		_ = raw.Reset()
	}
}

// Keep connection, scope and reset operations on the selected stream.
type negotiatedStream struct {
	network.Stream
	rw multistream.LazyConn
}

func (s negotiatedStream) Read(b []byte) (int, error)  { return s.rw.Read(b) }
func (s negotiatedStream) Write(b []byte) (int, error) { return s.rw.Write(b) }

// Host.NewStream could select a different connection after Status.
func (h *Host) negotiate(ctx context.Context, s network.Stream, m method) (network.Stream, error) {
	deadline, _ := ctx.Deadline()
	if err := s.SetDeadline(deadline); err != nil {
		return nil, err
	}
	id := m.ID()
	if err := s.SetProtocol(id); err != nil {
		return nil, err
	}
	// Selection evidence must start only after successful negotiation.
	if m != deliveryStream {
		if supported, err := h.Peerstore().FirstSupportedProtocol(s.Conn().RemotePeer(), id); err == nil && supported == id {
			return negotiatedStream{s, multistream.NewMSSelect(s, id)}, nil
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = s.Reset() })
	defer stop()
	if err := multistream.SelectProtoOrFail(id, s); err != nil {
		return nil, err
	}
	if m != deliveryStream {
		_ = h.Peerstore().AddProtocols(s.Conn().RemotePeer(), id)
	}
	return s, nil
}

// Public services select by peer. A selected Circuit must never be
// replaced by the swarm's preferred connection to the same peer.
type streamTarget struct {
	peer    peer.ID
	circuit network.Conn
}

type historyPathKey struct{}

type historyPath struct {
	peer       peer.ID
	connection string
}

// WithHistoryPath binds the primary source to its admitted connection for
// the entire step. Auxiliary providers must also have completed Status.
func WithHistoryPath(ctx context.Context, id peer.ID, connection string) context.Context {
	return context.WithValue(ctx, historyPathKey{}, historyPath{id, connection})
}

func (h *Host) historyConn(id peer.ID, path historyPath) network.Conn {
	conns := h.Network().ConnsToPeer(id)
	if id != path.peer {
		_, path.connection, _ = h.cachedProgress(conns)
	}
	for _, c := range conns {
		if c.ID() == path.connection {
			if _, ready, _ := h.cachedProgress([]network.Conn{c}); ready != "" {
				return c
			}
			break
		}
	}
	return nil
}

func (h *Host) openStream(ctx context.Context, to streamTarget, m method) (network.Stream, error) {
	ctx = network.WithAllowLimitedConn(ctx, "approved circuit")
	var s network.Stream
	var err error
	if to.circuit != nil {
		s, err = to.circuit.NewStream(ctx)
	} else if path, ok := ctx.Value(historyPathKey{}).(historyPath); ok {
		conn := h.historyConn(to.peer, path)
		if conn == nil {
			return nil, network.ErrNoConn
		}
		s, err = conn.NewStream(ctx)
	} else {
		if noDial, _ := network.GetNoDial(ctx); !noDial {
			if err := h.Connect(ctx, peer.AddrInfo{ID: to.peer}); err != nil {
				return nil, err
			}
		}
		s, err = h.Network().NewStream(network.WithNoDial(ctx, "already connected"), to.peer)
	}
	if err != nil {
		return nil, err
	}
	if err = h.waitReady(ctx, s.Conn()); err != nil {
		_ = s.Reset()
		return nil, fmt.Errorf("status handshake: %w", err)
	}
	// A pinned Open or Selection already acquired its use before setup.
	bound := to.circuit != nil && (m == Open || m == deliveryStream)
	if !bound && !h.acceptingStream(s.Conn(), m) {
		_ = s.Reset()
		return nil, network.ErrNoConn
	}
	stream, err := h.negotiate(ctx, s, m)
	if err != nil {
		_ = s.Reset()
		return nil, err
	}
	return stream, nil
}

// Caller holds the Host lock. Recompute at wakeup since either endpoint
// may have confirmed progress while the timer was armed.
func (st *connectionState) refreshDue(last time.Time, silence time.Duration, urgent bool) (time.Time, string) {
	if st.failures > 0 {
		return last.Add(statusRefreshMinInterval), "retry"
	}
	if urgent {
		return last.Add(statusRefreshMinInterval), "anomaly"
	}
	due := st.confirmed.Add(silence)
	if earliest := last.Add(statusRefreshMinInterval); due.Before(earliest) {
		due = earliest
	}
	if silence == statusListenerInterval {
		return due, "fallback"
	}
	return due, "silence"
}
