package p2p

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/control"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	"github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	quic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	ma "github.com/multiformats/go-multiaddr"
	mafmt "github.com/multiformats/go-multiaddr-fmt"
	manet "github.com/multiformats/go-multiaddr/net"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
)

func Decode[T any](raw []byte, value *T) error {
	if err := protocol.UnmarshalSSZ(value, raw); err != nil {
		return err
	}
	check, err := protocol.MarshalSSZ(value)
	if err != nil {
		return err
	}
	if !bytes.Equal(check, raw) {
		return errors.New("noncanonical wire object")
	}
	return nil
}

type coreGate map[peer.ID][]ma.Multiaddr

var coreGatewayEndpoint = mafmt.And(mafmt.IP, mafmt.Or(
	mafmt.Base(ma.P_TCP),
	mafmt.And(mafmt.Base(ma.P_UDP), mafmt.Base(ma.P_QUIC_V1)),
))

func newCoreGate(gateways []peer.AddrInfo) (coreGate, error) {
	gate := make(coreGate)
	for _, g := range gateways {
		if err := g.ID.Validate(); err != nil || len(g.Addrs) == 0 {
			return nil, fmt.Errorf("missing gateway identity or endpoint for %s", g.ID)
		}
		for _, addr := range g.Addrs {
			if !coreGatewayEndpoint.Matches(addr) || manet.IsIPUnspecified(addr) || addr[1].Value() == "0" {
				return nil, fmt.Errorf("gateway %s needs a fixed IP and nonzero QUIC or TCP port: %s", g.ID, addr)
			}
			gate[g.ID] = append(gate[g.ID], addr)
		}
	}
	if len(gate) < 1 || len(gate) > 2 {
		return nil, errors.New("one or two distinct gateways required")
	}
	return gate, nil
}

func (g coreGate) direct(p peer.ID, addr ma.Multiaddr) bool {
	return slices.ContainsFunc(g[p], addr.Equal)
}

func (g coreGate) circuit(a ma.Multiaddr) bool {
	prefix, via := ma.SplitLast(a)
	if via == nil || via.Protocol().Code != ma.P_CIRCUIT {
		return false
	}
	base, id := ma.SplitLast(prefix)
	if id == nil || id.Protocol().Code != ma.P_P2P {
		return false
	}
	p, err := peer.Decode(id.Value())
	return err == nil && g.direct(p, base)
}
func (g coreGate) InterceptPeerDial(peer.ID) bool { return true }
func (g coreGate) InterceptAddrDial(p peer.ID, a ma.Multiaddr) bool {
	return g.circuit(a) || g.direct(p, a)
}
func (g coreGate) InterceptAccept(c network.ConnMultiaddrs) bool {
	return g.circuit(c.RemoteMultiaddr())
}
func (g coreGate) InterceptSecured(d network.Direction, p peer.ID, c network.ConnMultiaddrs) bool {
	return g.circuit(c.RemoteMultiaddr()) || d == network.DirOutbound && g.direct(p, c.RemoteMultiaddr())
}
func (g coreGate) InterceptUpgraded(c network.Conn) (bool, control.DisconnectReason) {
	return g.InterceptSecured(c.Stat().Direction, c.RemotePeer(), c), 0
}

// Host's relay ACL is derived only from the local node's independently installed head.
type Host struct {
	snapshot                           *headSnapshot
	recipients                         []*connectionState
	broadcast, stopBroadcast           chan struct{}
	updates                            *updateWindow
	dialing                            map[peer.ID]chan struct{}
	metrics                            atomic.Pointer[telemetry.Node]
	publishing                         sync.Mutex
	connections                        map[string]*connectionState
	replayDownloads                    map[replayRequest]*replayDownload
	progress                           chan struct{}
	witnesses                          witnessStage
	background                         backgroundBudget
	servicing                          sync.WaitGroup
	closing                            bool
	consensusGenesis, executionGenesis common.Hash
	host.Host
	instance  common.Hash
	gate      coreGate
	lock      sync.RWMutex
	authority consensus.RouteAuthority
	routes    map[peer.ID]protocol.SignedRoute
	providers map[protocol.RouteIdentity]map[peer.ID]struct{}
	relay     *relay.Relay
}

func New(key crypto.PrivKey, authority consensus.RouteAuthority, listen ma.Multiaddr, gateways []peer.AddrInfo) (*Host, error) {
	return NewHost(key, authority, listen, nil, gateways, listen != nil)
}

func NewPublic(key crypto.PrivKey, authority consensus.RouteAuthority, listen ma.Multiaddr, announced ...ma.Multiaddr) (*Host, error) {
	return NewHost(key, authority, listen, nil, nil, false, announced...)
}

// NewHost opens the configured listeners. Hidden cores have no local listener.
func NewHost(key crypto.PrivKey, authority consensus.RouteAuthority, listen, tcpListen ma.Multiaddr, gateways []peer.AddrInfo, gateway bool, announced ...ma.Multiaddr) (*Host, error) {
	if listen != nil && len(gateways) > 0 {
		return nil, errors.New("hidden core gateway allowlist cannot be combined with a public listener")
	}
	h := &Host{instance: authority.Instance, consensusGenesis: authority.ConsensusGenesis, executionGenesis: authority.ExecutionGenesis, authority: authority, routes: make(map[peer.ID]protocol.SignedRoute), providers: make(map[protocol.RouteIdentity]map[peer.ID]struct{})}
	opts := []libp2p.Option{libp2p.Identity(key), libp2p.NoTransports, libp2p.Transport(quic.NewTransport), libp2p.Transport(tcp.NewTCPTransport), libp2p.Security(noise.ID, noise.New), libp2p.Muxer(yamux.ID, yamux.DefaultTransport), libp2p.DisableIdentifyAddressDiscovery(), libp2p.DisableMetrics()}
	if listen == nil {
		if tcpListen != nil || len(announced) != 0 || gateway {
			return nil, errors.New("hidden core cannot listen, announce or relay")
		}
		gate, err := newCoreGate(gateways)
		if err != nil {
			return nil, err
		}
		h.gate = gate
		opts = append(opts, libp2p.NoListenAddrs, libp2p.EnableRelay(), libp2p.ForceReachabilityPrivate(), libp2p.ConnectionGater(h.gate), libp2p.AddrsFactory(func([]ma.Multiaddr) []ma.Multiaddr { return nil }))
	} else {
		listeners := []ma.Multiaddr{listen}
		if tcpListen != nil {
			listeners = append(listeners, tcpListen)
		}
		opts = append(opts, libp2p.ListenAddrs(listeners...), libp2p.DisableRelay(), libp2p.ForceReachabilityPublic())
	}
	if len(announced) > 0 {
		opts = append(opts, libp2p.AddrsFactory(func(local []ma.Multiaddr) []ma.Multiaddr {
			return publicAddresses(local, announced)
		}))
	}
	// A compressed Recover response can reserve nearly 24 MiB for wire and
	// decoded data. High-priority reservations use at most 80% of each scope.
	const streamMemory = 32 << 20
	limits := rcmgr.DefaultLimits
	libp2p.SetDefaultServiceLimits(&limits)
	limits.StreamBaseLimit.Memory = streamMemory
	perPeer := limits.ProtocolPeerBaseLimit
	perPeer.Memory = streamMemory
	for _, m := range []method{Recover, Publish, deliveryStream} {
		limits.AddProtocolPeerLimit(m.ID(), perPeer, limits.ProtocolPeerLimitIncrease)
	}
	manager, err := rcmgr.NewResourceManager(rcmgr.NewFixedLimiter(limits.AutoScale()))
	if err != nil {
		return nil, err
	}
	opts = append(opts, libp2p.ResourceManager(manager))
	h.Host, err = libp2p.New(opts...)
	if err != nil {
		return nil, err
	}
	h.startProgress()
	if gateway {
		res := relay.DefaultResources()
		// The relay quota covers cumulative circuit traffic across streams.
		const circuitDataBytes = 64 << 20
		res.Limit.Data = circuitDataBytes
		res.MaxReservations = maxRegisteredRoutes
		res.MaxCircuits = maxRegisteredRoutes
		res.MaxReservationsPerIP = maxRegisteredRoutes // development roles share loopback
		h.relay, err = relay.New(h.Host, relay.WithACL(h), relay.WithResources(res))
		if err != nil {
			_ = h.Host.Close()
			return nil, err
		}
		h.Handle(register, h.registerRoute)
		h.Handle(lookup, h.lookupRoute)
	}
	return h, nil
}

// Apply public address overrides only to transports with a bound listener.
func publicAddresses(local, announced []ma.Multiaddr) []ma.Multiaddr {
	var out []ma.Multiaddr
	for _, proto := range []int{ma.P_QUIC_V1, ma.P_TCP} {
		matches := func(a ma.Multiaddr) bool {
			_, err := a.ValueForProtocol(proto)
			return err == nil
		}
		if !slices.ContainsFunc(local, matches) {
			continue
		}
		addrs := local
		if slices.ContainsFunc(announced, matches) {
			addrs = announced
		}
		for _, addr := range addrs {
			if matches(addr) {
				out = append(out, addr)
			}
		}
	}
	return out
}

func (h *Host) Close() error {
	h.lock.Lock()
	if !h.closing && h.stopBroadcast != nil {
		close(h.stopBroadcast)
	}
	h.closing = true
	for _, call := range h.replayDownloads {
		call.cancel()
	}
	for _, st := range h.connections {
		st.cancel()
	}
	h.lock.Unlock()
	defer func() {
		h.servicing.Wait()
		h.witnesses.mu.Lock()
		defer h.witnesses.mu.Unlock()
		if h.witnesses.temporary {
			_ = os.RemoveAll(h.witnesses.dir)
		}
	}()
	if h.relay != nil {
		_ = h.relay.Close()
	}
	return h.Host.Close()
}
func (h *Host) active(p peer.ID) (protocol.RouteIdentity, bool) {
	r, ok := h.routes[p]
	return r.Record.Identity(), ok && h.authority.AllowsRegisteredRoute(&r.Record, routeTime())
}
func (h *Host) Update(a consensus.RouteAuthority) {
	h.lock.Lock()
	changed := h.authority.Head != a.Head
	h.authority = a
	if changed {
		h.snapshot = h.newSnapshot(a.Head, h.snapshot.generation+1)
		signal(h.broadcast)
		signal(h.progress)
	}
	stale := h.pruneRoutes("", routeTime())
	h.lock.Unlock()
	for _, c := range stale {
		_ = c.Close()
	}
}

// Under the route lock, release expired or revoked entries before admission.
// Fresh registration can reuse its authenticated connection.
func (h *Host) pruneRoutes(renewing peer.ID, now uint64) []network.Conn {
	var stale []network.Conn
	for id, r := range h.routes {
		if !h.authority.AllowsRegisteredRoute(&r.Record, now) {
			h.removeRoute(id, r.Record.Identity())
			if id != renewing {
				stale = append(stale, h.Network().ConnsToPeer(id)...)
			}
		}
	}
	return stale
}
func (h *Host) AllowReserve(p peer.ID, _ ma.Multiaddr) bool {
	h.lock.RLock()
	defer h.lock.RUnlock()
	_, ok := h.active(p)
	return ok
}
func (h *Host) AllowConnect(p peer.ID, _ ma.Multiaddr, d peer.ID) bool {
	h.lock.RLock()
	defer h.lock.RUnlock()
	a, ok := h.active(p)
	b, other := h.active(d)
	return ok && other && a.Role != b.Role
}

func (m method) ID() libprotocol.ID {
	return libprotocol.ID("/metis/" + m.name + "/" + m.version)
}

func (h *Host) publicPrefix() libprotocol.ID {
	return libprotocol.ID(fmt.Sprintf("/metis/%x/%x/%x/public", h.instance[:], h.consensusGenesis[:], h.executionGenesis[:]))
}

func (h *Host) Handle(m method, fn func(peer.ID, []byte) ([]byte, error)) {
	h.handle(context.Background(), m, func(_ context.Context, id peer.ID, raw []byte) ([]byte, error) { return fn(id, raw) })
}
func (h *Host) handle(parent context.Context, m method, fn func(context.Context, peer.ID, []byte) ([]byte, error)) {
	h.handleStream(parent, m, nil, func(ctx context.Context, s network.Stream) error { return h.serve(ctx, s, m, fn) })
}
func (h *Host) handleStream(parent context.Context, m method, allowPeer func(peer.ID) bool, fn func(context.Context, network.Stream) error) {
	h.SetStreamHandler(m.ID(), func(s network.Stream) {
		ctx, finish := h.request(parent, m, "inbound")
		result := "rejected"
		defer func() { finish(result) }()
		s = h.observeStream(s, false)
		h.lock.Lock()
		if h.closing {
			h.lock.Unlock()
			_ = s.Reset()
			return
		}
		h.servicing.Add(1)
		h.lock.Unlock()
		defer h.servicing.Done()
		if (m != status && h.waitReady(ctx, s.Conn()) != nil) || !h.allowsStream(s, m, allowPeer) {
			_ = s.Reset()
			return
		}
		if m == Publish {
			if !h.publishing.TryLock() {
				_ = s.Reset()
				return
			}
			defer h.publishing.Unlock()
		}
		release, err := h.admitBackground(s.Conn().ID(), m)
		if err != nil {
			_ = s.Reset()
			return
		}
		if release != nil {
			defer release()
		}
		deadline := time.Now().Add(m.inboundTimeout())
		ctx, finishDuty := inboundDuty(ctx, s.Conn(), m, deadline)
		defer finishDuty()
		if err = s.SetDeadline(deadline); err == nil && m == BidUpdate {
			if cutoff, ok := ctx.Deadline(); ok && cutoff.Before(deadline) {
				err = s.SetReadDeadline(cutoff)
			}
		}
		if err == nil {
			err = fn(ctx, s)
		}
		if err != nil {
			result = telemetry.Result(err)
			if errors.Is(err, errBackgroundBusy) {
				result = "rejected"
			}
			telemetry.Log(ctx, slog.LevelDebug, "stream handling failed", "operation", m.name)
			_ = s.Reset()
			return
		}
		result = "ok"
		_ = s.Close()
	})
}

const requestTimeout = 8 * time.Second

func (h *Host) Call(ctx context.Context, to peer.ID, m method, body []byte) ([]byte, error) {
	return h.exchange(ctx, streamTarget{peer: to}, m, body, nil)
}
func (h *Host) exchange(ctx context.Context, to streamTarget, m method, body []byte, receive func(*bufio.Reader, network.StreamScope) error) (reply []byte, retErr error) {
	ctx, finish := h.request(ctx, m, "outbound")
	defer func() {
		res := telemetry.Result(retErr)
		if errors.Is(retErr, errBackgroundBusy) {
			res = "rejected"
		}
		finish(res)
	}()
	if m == Open && receive == nil {
		return nil, errors.New("auction response requires a durable receiver")
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	s, err := h.openStream(ctx, to, m)
	if err != nil {
		return nil, err
	}
	s = h.observeStream(s, false)
	defer func() { _ = s.Close() }()
	release, err := h.admitBackground(s.Conn().ID(), m)
	if err != nil {
		_ = s.Reset()
		return nil, err
	}
	if release != nil {
		defer release()
	}
	stop := context.AfterFunc(ctx, func() { _ = s.Reset() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err = s.SetDeadline(deadline); err != nil {
		_ = s.Reset()
		return nil, err
	}
	if err = writeFrame(s, requestFrame, body, m.requestLimit, m.compressRequest); err != nil {
		_ = s.Reset()
		return nil, err
	}
	r := bufio.NewReader(s)
	var resp []byte
	if m == TransactionsByHash {
		resp, err = readTransactions(r, s.Scope())
	} else if receive != nil {
		err = receive(r, s.Scope())
	} else {
		resp, err = readScopedFrame(r, responseFrame, m.responseLimit, m.compressResponse, s.Scope())
	}
	if err != nil {
		_ = s.Reset()
		return nil, err
	}
	if m == Open {
		if err = writeFrame(s, terminalFrame, nil, 0, false); err != nil {
			return nil, err
		}
	}
	_, err = readFrame(r, terminalFrame, 0, false)
	return resp, err
}

const routesPerRole = 2
const maxRegisteredRoutes = routesPerRole * (protocol.MaxSequencers + 1)

type roleRoutes struct {
	Routes []protocol.SignedRoute `ssz-max:"2"`
}

func (h *Host) lookupCandidates(ctx context.Context, g peer.AddrInfo, index protocol.RouteIdentity) ([]protocol.SignedRoute, error) {
	raw, err := protocol.MarshalSSZ(&index)
	if err != nil {
		return nil, err
	}
	data, err := h.Call(ctx, g.ID, lookup, raw)
	if err != nil {
		return nil, err
	}
	var list roleRoutes
	if err := Decode(data, &list); err != nil {
		return nil, err
	}
	h.lock.RLock()
	defer h.lock.RUnlock()
	for _, r := range list.Routes {
		if _, err := peer.IDFromBytes(r.Record.Peer); err != nil {
			return nil, err
		}
		if r.Record.Identity() != index {
			return nil, errors.New("wrong target role")
		}
		if err := h.authority.VerifyRoute(r, r.Record.Peer, routeTime()); err != nil {
			return nil, err
		}
	}
	return list.Routes, nil
}

func (h *Host) Resolve(ctx context.Context, g peer.AddrInfo, index protocol.RouteIdentity) (network.Conn, error) {
	routes, err := h.lookupCandidates(ctx, g, index)
	if err != nil {
		return nil, err
	}
	return h.connectCandidates(ctx, g, routes, "")
}

func (h *Host) connectCandidates(ctx context.Context, g peer.AddrInfo, routes []protocol.SignedRoute, required peer.ID) (network.Conn, error) {
	last := errors.New("no reachable target route")
	for attempt := range h.candidateAttempts(ctx, g, routes, required, nil) {
		if attempt.err == nil {
			return attempt.conn, nil
		}
		last = attempt.err
	}
	return nil, last
}

type candidateAttempt struct {
	ctx   context.Context
	conn  network.Conn
	route protocol.RolePeerRecord
	err   error
}

// Keep the per-candidate budget alive through the caller's exchange.
func (h *Host) candidateAttempts(ctx context.Context, g peer.AddrInfo, routes []protocol.SignedRoute, required peer.ID, preferred network.Conn) iter.Seq[candidateAttempt] {
	return func(yield func(candidateAttempt) bool) {
		for i, r := range routes {
			p := peer.ID(r.Record.Peer)
			if ctx.Err() != nil {
				return
			}
			if required != "" && required != p {
				continue
			}
			h.lock.Lock()
			active := h.authority.AllowsRegisteredRoute(&r.Record, routeTime())
			if active {
				h.routes[p] = r
			}
			h.lock.Unlock()
			if !active {
				continue
			}
			attempt := ctx
			cancel := func() {}
			if deadline, ok := ctx.Deadline(); ok && required == "" && i+1 < len(routes) {
				attempt, cancel = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(routes)-i))
			}
			conn, err := h.dialCircuit(attempt, g, p, preferred)
			more := yield(candidateAttempt{attempt, conn, r.Record, err})
			cancel()
			if !more {
				return
			}
		}
	}
}

func (h *Host) dialCircuit(ctx context.Context, g peer.AddrInfo, p peer.ID, preferred network.Conn) (network.Conn, error) {
	// Serialize replacement decisions for one endpoint, including fallback.
	for {
		h.lock.Lock()
		done := h.dialing[p]
		if done == nil {
			if h.dialing == nil {
				h.dialing = make(map[peer.ID]chan struct{})
			}
			done = make(chan struct{})
			h.dialing[p] = done
			h.lock.Unlock()
			defer func() { h.lock.Lock(); delete(h.dialing, p); close(done); h.lock.Unlock() }()
			break
		}
		h.lock.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
		}
	}
	ctx = network.WithAllowLimitedConn(ctx, "role route")
	addrs, err := peer.AddrInfoToP2pAddrs(&g)
	if err != nil {
		return nil, err
	}
	for i, a := range addrs {
		addrs[i] = a.Encapsulate(ma.StringCast("/p2p-circuit"))
	}
	// libp2p may reuse the old circuit or another cached address. Restrict
	// this role dial to the verified route, including after relay failover.
	matches := func(c network.Conn) bool {
		return slices.ContainsFunc(addrs, func(addr ma.Multiaddr) bool { return addr.Equal(c.RemoteMultiaddr()) })
	}
	if preferred != nil && preferred.RemotePeer() == p && !preferred.IsClosed() && matches(preferred) {
		return preferred, h.waitCircuit(ctx, preferred)
	}
	conns := h.Network().ConnsToPeer(p)
	for _, c := range conns {
		if !c.IsClosed() && matches(c) {
			return c, h.waitCircuit(ctx, c)
		}
	}
	// Reject replacement before closing any connection or clearing addresses.
	h.lock.Lock()
	for _, c := range conns {
		if st := h.connections[c.ID()]; st != nil && len(st.uses) > 0 {
			h.lock.Unlock()
			return nil, errors.New("auction circuit in use")
		}
	}
	for _, c := range conns {
		if st := h.connections[c.ID()]; st != nil {
			st.replacing = true
		}
	}
	h.lock.Unlock()
	for _, c := range conns {
		if err := c.Close(); err != nil {
			return nil, err
		}
	}
	// Identify can expire Connect's temporary addresses while finishing
	// the previous circuit's disconnect. Pin only the verified route for
	// this serialized dial and release it on both success and failure.
	store := h.Peerstore()
	store.ClearAddrs(p)
	store.AddAddrs(p, addrs, peerstore.PermanentAddrTTL)
	err = h.Connect(ctx, peer.AddrInfo{ID: p})
	store.SetAddrs(p, addrs, 0)
	if err != nil {
		return nil, err
	}
	for _, c := range h.Network().ConnsToPeer(p) {
		if matches(c) {
			return c, h.waitCircuit(ctx, c)
		}
	}
	return nil, network.ErrNoConn
}
func (h *Host) registerRoute(p peer.ID, data []byte) ([]byte, error) {
	var r protocol.SignedRoute
	if err := Decode(data, &r); err != nil {
		return nil, err
	}
	h.lock.Lock()
	now := routeTime()
	if err := h.authority.VerifyRoute(r, []byte(p), now); err != nil {
		h.lock.Unlock()
		return nil, err
	}
	stale := h.pruneRoutes(p, now)
	defer func() {
		h.lock.Unlock()
		for _, c := range stale {
			_ = c.Close()
		}
	}()
	role := r.Record.Identity()
	peers := h.providers[role]
	_, sameRole := peers[p]
	old, renewing := h.routes[p]
	if !sameRole && len(peers) >= routesPerRole || !renewing && len(h.routes) >= maxRegisteredRoutes {
		return nil, errors.New("route limit")
	}
	if renewing && !sameRole {
		h.removeRoute(p, old.Record.Identity())
	}
	if peers == nil {
		peers = make(map[peer.ID]struct{})
		h.providers[role] = peers
	}
	peers[p] = struct{}{}
	h.routes[p] = r
	return nil, nil
}

func (h *Host) removeRoute(id peer.ID, role protocol.RouteIdentity) {
	delete(h.routes, id)
	delete(h.providers[role], id)
	if len(h.providers[role]) == 0 {
		delete(h.providers, role)
	}
}

func (h *Host) lookupRoute(p peer.ID, data []byte) ([]byte, error) {
	var index protocol.RouteIdentity
	if err := Decode(data, &index); err != nil {
		return nil, err
	}
	h.lock.RLock()
	defer h.lock.RUnlock()
	if _, ok := h.active(p); !ok {
		return nil, errors.New("route lookup unauthorized")
	}
	var list roleRoutes
	for id := range h.providers[index] {
		if _, ok := h.active(id); ok && h.Network().Connectedness(id) == network.Connected {
			list.Routes = append(list.Routes, h.routes[id])
		}
	}
	if len(list.Routes) == 0 {
		return nil, errors.New("route unavailable")
	}
	slices.SortFunc(list.Routes, func(a, b protocol.SignedRoute) int {
		if a.Record.Issued != b.Record.Issued {
			return cmp.Compare(b.Record.Issued, a.Record.Issued)
		}
		return bytes.Compare(a.Record.Peer, b.Record.Peer)
	})
	return protocol.MarshalSSZ(&list)
}

func (h *Host) serve(ctx context.Context, s network.Stream, m method, fn func(context.Context, peer.ID, []byte) ([]byte, error)) error {
	raw, err := readScopedFrame(bufio.NewReader(s), requestFrame, m.requestLimit, m.compressRequest, s.Scope())
	if err != nil {
		return err
	}
	resp, err := fn(ctx, s.Conn().RemotePeer(), raw)
	if err != nil {
		return err
	}
	if m == TransactionsByHash {
		err = writeTransactions(s, resp)
	} else {
		err = writeFrame(s, responseFrame, resp, m.responseLimit, m.compressResponse)
	}
	if err != nil {
		return err
	}
	if m == Open {
		if _, err := readFrame(bufio.NewReader(s), terminalFrame, 0, false); err != nil {
			return err
		}
	}
	return writeFrame(s, terminalFrame, nil, 0, false)
}

func routeTime() uint64 { return uint64(time.Now().Unix()) } // #nosec G115 -- development routing uses current Unix seconds

func (h *Host) allowsStream(s network.Stream, m method, allowPeer func(peer.ID) bool) bool {
	if !h.acceptingStream(s.Conn(), m) {
		return false
	}
	if allowPeer != nil && !allowPeer(s.Conn().RemotePeer()) {
		return false
	}
	if keyRevealMethod(m) && h.gate != nil {
		return h.gate.direct(s.Conn().RemotePeer(), s.Conn().RemoteMultiaddr())
	}
	if (m == Open || m == BidUpdate || m == deliveryStream || m == l1Witness) && (h.gate == nil || !h.gate.circuit(s.Conn().RemoteMultiaddr())) {
		return false
	}
	if h.gate != nil && (m == AnnounceTransactions || m == TransactionInventory || m == TransactionsByHash || m == SubmitTransaction) && h.gate[s.Conn().RemotePeer()] == nil {
		return false
	}
	if h.gate != nil && !h.gate.InterceptAddrDial(s.Conn().RemotePeer(), s.Conn().RemoteMultiaddr()) {
		return false
	}
	return true
}

func (h *Host) SetTelemetry(n *telemetry.Node) { h.metrics.Store(n) }

// observedStream carries local frame accounting without changing wire framing.
type observedStream struct {
	network.Stream
	metrics *telemetry.Node
	reveal  bool
}
type observedScope struct {
	network.StreamScope
	metrics *telemetry.Node
	reveal  bool
}

func (s observedStream) Scope() network.StreamScope {
	return observedScope{s.Stream.Scope(), s.metrics, s.reveal}
}
func (h *Host) observeStream(s network.Stream, reveal bool) network.Stream {
	if n := h.metrics.Load(); n != nil {
		return observedStream{s, n, reveal}
	}
	return s
}
func (h *Host) request(ctx context.Context, m method, direction string) (context.Context, func(string)) {
	n := h.metrics.Load()
	if n == nil {
		return ctx, func(string) {}
	}
	ctx, finish := telemetry.Start(n.Context(ctx), "p2p", m.name)
	started := time.Now()
	return ctx, func(result string) {
		n.P2P.WithLabelValues(m.name, direction, result).Observe(time.Since(started).Seconds())
		finish(result)
	}
}
