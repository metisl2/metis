package p2p

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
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
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	quic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	ma "github.com/multiformats/go-multiaddr"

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
	return err == nil && slices.ContainsFunc(g[p], func(known ma.Multiaddr) bool { return known.Equal(base) })
}
func (g coreGate) InterceptPeerDial(peer.ID) bool { return true }
func (g coreGate) InterceptAddrDial(p peer.ID, a ma.Multiaddr) bool {
	return g.circuit(a) || slices.ContainsFunc(g[p], func(known ma.Multiaddr) bool { return known.Equal(a) })
}
func (g coreGate) InterceptAccept(c network.ConnMultiaddrs) bool {
	return g.circuit(c.RemoteMultiaddr())
}
func (g coreGate) InterceptSecured(d network.Direction, p peer.ID, c network.ConnMultiaddrs) bool {
	return g.circuit(c.RemoteMultiaddr()) || d == network.DirOutbound && g.InterceptAddrDial(p, c.RemoteMultiaddr())
}
func (g coreGate) InterceptUpgraded(c network.Conn) (bool, control.DisconnectReason) {
	return g.InterceptSecured(c.Stat().Direction, c.RemotePeer(), c), 0
}

// Host's relay ACL is derived only from the local node's independently installed head.
type Host struct {
	metrics                            atomic.Pointer[telemetry.Node]
	publishing                         sync.Mutex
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
	relay     *relay.Relay
}

func New(key crypto.PrivKey, authority consensus.RouteAuthority, listen ma.Multiaddr, gateways []peer.AddrInfo) (*Host, error) {
	return newHost(key, authority, listen, gateways, listen != nil)
}

func NewPublic(key crypto.PrivKey, authority consensus.RouteAuthority, listen ma.Multiaddr, announced ...ma.Multiaddr) (*Host, error) {
	return newHost(key, authority, listen, nil, false, announced...)
}
func newHost(key crypto.PrivKey, authority consensus.RouteAuthority, listen ma.Multiaddr, gateways []peer.AddrInfo, gateway bool, announced ...ma.Multiaddr) (*Host, error) {
	h := &Host{instance: authority.Instance, consensusGenesis: authority.ConsensusGenesis, executionGenesis: authority.ExecutionGenesis, authority: authority, routes: make(map[peer.ID]protocol.SignedRoute)}
	opts := []libp2p.Option{libp2p.Identity(key), libp2p.NoTransports, libp2p.Transport(quic.NewTransport), libp2p.Security(noise.ID, noise.New), libp2p.Muxer(yamux.ID, yamux.DefaultTransport), libp2p.DisableIdentifyAddressDiscovery(), libp2p.DisableMetrics()}
	if listen == nil {
		h.gate = make(coreGate)
		for _, g := range gateways {
			h.gate[g.ID] = g.Addrs
		}
		if len(h.gate) != 2 {
			return nil, errors.New("two distinct gateways required")
		}
		opts = append(opts, libp2p.NoListenAddrs, libp2p.EnableRelay(), libp2p.ForceReachabilityPrivate(), libp2p.ConnectionGater(h.gate), libp2p.AddrsFactory(func([]ma.Multiaddr) []ma.Multiaddr { return nil }))
	} else {
		opts = append(opts, libp2p.ListenAddrs(listen), libp2p.DisableRelay(), libp2p.ForceReachabilityPublic())
	}
	if len(announced) > 0 {
		opts = append(opts, libp2p.AddrsFactory(func([]ma.Multiaddr) []ma.Multiaddr { return announced }))
	}
	var err error
	h.Host, err = libp2p.New(opts...)
	if err != nil {
		return nil, err
	}
	if gateway {
		res := relay.DefaultResources()
		res.Limit.Data = 2 * historyLimit
		res.MaxReservationsPerIP = 16 // local development peers share loopback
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
func (h *Host) Close() error {
	h.lock.Lock()
	h.closing = true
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
func (h *Host) active(p peer.ID) (uint64, bool) {
	r, ok := h.routes[p]
	return r.Record.Index, ok && h.authority.AllowsRegisteredRoute(&r.Record, routeTime())
}
func (h *Host) Update(a consensus.RouteAuthority) {
	h.lock.Lock()
	h.authority = a
	var stale []peer.ID
	for id := range h.routes {
		if _, ok := h.active(id); !ok {
			delete(h.routes, id)
			stale = append(stale, id)
		}
	}
	h.lock.Unlock()
	for _, id := range stale {
		_ = h.Network().ClosePeer(id)
	}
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
	return ok && other && ((a == 0) != (b == 0))
}
func (h *Host) IDFor(m method) libprotocol.ID {
	return libprotocol.ID(fmt.Sprintf("/metis/%x/%x/%x/dev/1/%s", h.instance[:], h.consensusGenesis[:], h.executionGenesis[:], m.name))
}
func (h *Host) Handle(m method, fn func(peer.ID, []byte) ([]byte, error)) {
	h.handle(context.Background(), m, func(_ context.Context, id peer.ID, raw []byte) ([]byte, error) { return fn(id, raw) })
}
func (h *Host) handle(parent context.Context, m method, fn func(context.Context, peer.ID, []byte) ([]byte, error)) {
	h.handleStream(parent, m, nil, func(ctx context.Context, s network.Stream) error { return h.serve(ctx, s, m, fn) })
}
func (h *Host) handleStream(parent context.Context, m method, allowPeer func(peer.ID) bool, fn func(context.Context, network.Stream) error) {
	h.SetStreamHandler(h.IDFor(m), func(s network.Stream) {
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
		if !h.allowsStream(s, m, allowPeer) {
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
		if err = s.SetDeadline(time.Now().Add(10 * time.Second)); err == nil {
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
func (h *Host) Call(ctx context.Context, to peer.ID, m method, body []byte) ([]byte, error) {
	return h.Exchange(ctx, to, m, body, nil)
}
func (h *Host) Exchange(ctx context.Context, to peer.ID, m method, body []byte, receive func(func() ([]byte, error)) error) (reply []byte, retErr error) {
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
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	s, err := h.NewStream(network.WithAllowLimitedConn(ctx, "approved circuit"), to, h.IDFor(m))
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
	_ = s.SetDeadline(deadline)
	if err = writeFrame(s, requestFrame, body, m.requestLimit, m.compressRequest); err != nil {
		_ = s.Reset()
		return nil, err
	}
	r := bufio.NewReader(s)
	var resp []byte
	if m == TransactionsByHash {
		resp, err = readTransactions(r, s.Scope())
	} else {
		read, readErr := readObject(r, responseFrame, m.responseLimit, m.compressResponse, s.Scope())
		if readErr != nil {
			return nil, readErr
		}
		if receive != nil {
			err = receive(read.decode)
		} else {
			resp, err = read.decode()
		}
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
func (h *Host) reserve(ctx context.Context, g peer.AddrInfo, r protocol.SignedRoute, action string) error {
	if err := h.Connect(ctx, g); err != nil {
		return err
	}
	raw, err := protocol.MarshalSSZ(&r)
	if err != nil {
		return err
	}
	if _, err = h.Call(ctx, g.ID, register, raw); err != nil {
		return err
	}
	_, err = client.Reserve(ctx, h.Host, g)
	if t := h.metrics.Load(); t != nil {
		t.Reservations.WithLabelValues(action, telemetry.Result(err)).Inc()
	}
	return err
}
func (h *Host) Resolve(ctx context.Context, g peer.AddrInfo, index uint64) (peer.ID, error) {
	raw, err := protocol.MarshalSSZ(&index)
	if err != nil {
		return "", err
	}
	data, err := h.Call(ctx, g.ID, lookup, raw)
	if err != nil {
		return "", err
	}
	var route protocol.SignedRoute
	if err = Decode(data, &route); err != nil {
		return "", err
	}
	p, err := peer.IDFromBytes(route.Record.Peer)
	if err != nil {
		return "", err
	}
	h.lock.Lock()
	if err = h.authority.VerifyRoute(route, []byte(p), routeTime()); err == nil && route.Record.Index == index {
		h.routes[p] = route
	} else {
		h.lock.Unlock()
		return "", errors.New("unverified target route")
	}
	h.lock.Unlock()
	addrs, err := peer.AddrInfoToP2pAddrs(&g)
	if err != nil {
		return "", err
	}
	info := peer.AddrInfo{ID: p}
	for _, a := range addrs {
		info.Addrs = append(info.Addrs, a.Encapsulate(ma.StringCast("/p2p-circuit")))
	}
	// libp2p may reuse the old circuit or another cached address. Restrict
	// this role dial to the verified route, including after relay failover.
	for _, c := range h.Network().ConnsToPeer(p) {
		if slices.ContainsFunc(info.Addrs, func(addr ma.Multiaddr) bool { return addr.Equal(c.RemoteMultiaddr()) }) {
			return p, nil
		}
		if err := c.Close(); err != nil {
			return "", err
		}
	}
	h.Peerstore().ClearAddrs(p)
	return p, h.Connect(network.WithAllowLimitedConn(ctx, "role route"), info)
}
func (h *Host) registerRoute(p peer.ID, data []byte) ([]byte, error) {
	var r protocol.SignedRoute
	if err := Decode(data, &r); err != nil {
		return nil, err
	}
	h.lock.Lock()
	defer h.lock.Unlock()
	if err := h.authority.VerifyRoute(r, []byte(p), routeTime()); err != nil {
		return nil, err
	}
	if _, exists := h.routes[p]; !exists && len(h.routes) >= 32 {
		return nil, errors.New("route limit")
	}
	h.routes[p] = r
	return nil, nil
}

func (h *Host) lookupRoute(p peer.ID, data []byte) ([]byte, error) {
	var index uint64
	if err := Decode(data, &index); err != nil {
		return nil, err
	}
	h.lock.RLock()
	defer h.lock.RUnlock()
	if _, ok := h.active(p); !ok {
		return nil, errors.New("route lookup unauthorized")
	}
	for id, r := range h.routes {
		if i, ok := h.active(id); ok && i == index {
			return protocol.MarshalSSZ(&r)
		}
	}
	return nil, errors.New("route unavailable")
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
	if allowPeer != nil && !allowPeer(s.Conn().RemotePeer()) {
		return false
	}
	if keyRevealMethod(m) && h.gate != nil {
		return slices.ContainsFunc(h.gate[s.Conn().RemotePeer()], func(addr ma.Multiaddr) bool {
			return addr.Equal(s.Conn().RemoteMultiaddr())
		})
	}
	if (m == Open || m == deliveryStream || m == l1Witness) && (h.gate == nil || !h.gate.circuit(s.Conn().RemoteMultiaddr())) {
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

type reservation struct {
	renewAt    time.Time
	connection string
}

// Reservations tracks a core node's relay reservations on the connections that obtained them.
type Reservations map[peer.ID]reservation

func (held Reservations) Ensure(ctx context.Context, h *Host, g peer.AddrInfo, route protocol.SignedRoute) error {
	prev := held[g.ID]
	if time.Now().Before(prev.renewAt) && slices.ContainsFunc(h.Network().ConnsToPeer(g.ID), func(c network.Conn) bool { return c.ID() == prev.connection }) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	action := "create"
	if prev.connection != "" {
		action = "renew"
	}
	err := h.reserve(ctx, g, route, action)
	if err != nil {
		return err
	}
	if conns := h.Network().ConnsToPeer(g.ID); len(conns) > 0 {
		held[g.ID] = reservation{time.Now().Add(30 * time.Second), conns[0].ID()}
	}
	return nil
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
