package noderun

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	gethnode "github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p/netutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/gorilla/websocket"

	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"

	metisrpc "github.com/metisl2/metis/rpc"
)

type RPCConfig struct {
	HTTP, WS, IPCDisable                                   bool
	HTTPAddr, WSAddr, IPCPath                              string
	HTTPPort, WSPort                                       int
	HTTPAPI, WSAPI                                         []string
	HTTPCorsDomain, WSOrigins                              []string `json:",omitempty"`
	HTTPVHosts                                             []string
	HTTPRPCPrefix, WSRPCPrefix                             string
	BatchRequestLimit, BatchResponseMaxSize, HTTPBodyLimit int
}

func DefaultRPCConfig() RPCConfig {
	d := gethnode.DefaultConfig
	return RPCConfig{HTTPAddr: gethnode.DefaultHTTPHost, WSAddr: gethnode.DefaultWSHost, HTTPPort: d.HTTPPort, WSPort: d.WSPort,
		HTTPAPI: []string{"eth", "net", "web3"}, WSAPI: []string{"eth", "net", "web3"}, HTTPVHosts: slices.Clone(d.HTTPVirtualHosts),
		IPCPath: "metis.ipc", BatchRequestLimit: d.BatchRequestLimit, BatchResponseMaxSize: d.BatchResponseMaxSize, HTTPBodyLimit: d.HTTPBodyLimit}
}

var hostLabel = regexp.MustCompile("^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$")
var interfaceZone = regexp.MustCompile("^[a-zA-Z0-9_.-]+$")

// Validate the host alone, without resolving names or echoing a misplaced URL.
func validListenHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Zone() == "" || interfaceZone.MatchString(addr.Zone())
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func (c RPCConfig) validate() error {
	for _, modules := range [][]string{c.HTTPAPI, c.WSAPI} {
		if len(modules) == 0 {
			return errors.New("RPC API list is empty")
		}
		for _, module := range modules {
			switch module {
			case "rpc", "eth", "net", "web3", "metis", "debug", "txpool":
			default:
				return fmt.Errorf("unknown RPC module %q", module)
			}
		}
	}
	for _, prefix := range []string{c.HTTPRPCPrefix, c.WSRPCPrefix} {
		if prefix != "" && (!strings.HasPrefix(prefix, "/") || strings.ContainsAny(prefix, "?#")) {
			return fmt.Errorf("invalid RPC prefix %q", prefix)
		}
	}
	if c.HTTPPort < 0 || c.HTTPPort > 65535 || c.WSPort < 0 || c.WSPort > 65535 {
		return errors.New("invalid RPC port")
	}
	if c.HTTPAddr == "" || c.WSAddr == "" || (!c.IPCDisable && c.IPCPath == "") {
		return errors.New("missing RPC address or IPC path")
	}
	if !validListenHost(c.HTTPAddr) || !validListenHost(c.WSAddr) {
		return errors.New("RPC listen address must be an IP or host name without a scheme, path or port")
	}
	if c.BatchRequestLimit < 0 || c.BatchResponseMaxSize < 0 || c.HTTPBodyLimit < 0 {
		return errors.New("negative RPC limit")
	}
	return nil
}

type rpcRoute struct {
	handler http.Handler
	prefix  string
}
type rpcRoutes struct {
	http, ws rpcRoute
	workers  *sync.WaitGroup
}

func (routes *rpcRoutes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route := routes.http
	if websocket.IsWebSocketUpgrade(r) {
		route = routes.ws
	}
	if route.handler != nil && ((route.prefix == "" && r.URL.Path == "/") || (route.prefix != "" && strings.HasPrefix(r.URL.Path, route.prefix))) {
		routes.workers.Add(1)
		defer routes.workers.Done()
		route.handler.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// rpcEndpoints owns the listeners and handlers for one node startup.
type rpcEndpoints struct {
	clients     sync.WaitGroup
	servers     []*gethrpc.Server
	listeners   []net.Listener
	httpServers []*http.Server
}

func (e *rpcEndpoints) stop() {
	for _, ln := range e.listeners {
		_ = ln.Close()
	}
	for _, srv := range e.servers {
		srv.Stop()
	}
	shutdown, cancel := context.WithTimeout(context.Background(), gethrpc.DefaultHTTPTimeouts.WriteTimeout)
	defer cancel()
	for _, srv := range e.httpServers {
		if err := srv.Shutdown(shutdown); err != nil {
			_ = srv.Close()
		}
	}
	e.clients.Wait()
}

func (e *rpcEndpoints) server(c RPCConfig, apis []gethrpc.API, modules []string) (*gethrpc.Server, error) {
	srv := gethrpc.NewServer()
	e.servers = append(e.servers, srv)
	srv.SetBatchLimits(c.BatchRequestLimit, c.BatchResponseMaxSize)
	if c.HTTPBodyLimit > 0 {
		srv.SetHTTPBodyLimit(c.HTTPBodyLimit)
	}
	return srv, gethnode.RegisterApis(apis, modules, srv)
}

func (s *service) serveRPC(ctx context.Context, dir string, c RPCConfig, keyReveal bool) (func(), error) {
	var events metisrpc.Subscriptions
	var endpoints rpcEndpoints
	var opts []metisrpc.Option
	if s.replayConfig != nil {
		opts = append(opts, metisrpc.WithReplayConfig(*s.replayConfig))
	}
	apis := metisrpc.APIs(s.node.InstalledView, s.openRPCState, s.pool, wallClock{}, &events, opts...)
	if keyReveal {
		apis = append(apis, gethrpc.API{Namespace: "metis", Service: keyRevealRPC{s}})
	}
	start, err := endpoints.prepare(ctx, dir, c, apis, s.metrics.ObserveHTTP)
	if err != nil {
		endpoints.stop()
		return nil, err
	}
	s.node.ConfigureLogIndex(ctx, s.retention.Logs, s.retention.DisableLogs)
	s.mu.Lock()
	s.node.OnExecutionHead = events.Publish
	s.mu.Unlock()
	for _, serve := range start {
		endpoints.clients.Go(serve)
	}
	return func() {
		s.mu.Lock()
		s.node.OnExecutionHead = nil
		s.mu.Unlock()
		endpoints.stop()
		events.Wait()
	}, nil
}

type keyRevealRPC struct{ s *service }

// SubmitKeyPreimage receives the SSZ KeyRevealSidecar from an operator.
func (a keyRevealRPC) SubmitKeyPreimage(raw hexutil.Bytes) (bool, error) {
	if len(raw) > protocol.MaxKeyRevealSidecarBytes {
		return false, errors.New("invalid key reveal length")
	}
	var v protocol.KeyRevealSidecar
	if err := p2p.Decode(raw, &v); err != nil {
		return false, err
	}
	err := a.s.admitKeyReveal(v)
	return err == nil, err
}

// Bind all configured RPC addresses before dispatching the first request.
func (e *rpcEndpoints) prepare(ctx context.Context, dir string, c RPCConfig, apis []gethrpc.API, observe func(http.Handler) http.Handler) ([]func(), error) {
	var start []func()
	routes := make(map[string]*rpcRoutes)
	if c.HTTP {
		srv, err := e.server(c, apis, c.HTTPAPI)
		if err != nil {
			return nil, err
		}
		addr := net.JoinHostPort(c.HTTPAddr, strconv.Itoa(c.HTTPPort))
		routes[addr] = &rpcRoutes{workers: &e.clients, http: rpcRoute{gethnode.NewHTTPHandlerStack(observe(srv), c.HTTPCorsDomain, c.HTTPVHosts, nil, false), c.HTTPRPCPrefix}}
	}
	if c.WS {
		srv, err := e.server(c, apis, c.WSAPI)
		if err != nil {
			return nil, err
		}
		addr := net.JoinHostPort(c.WSAddr, strconv.Itoa(c.WSPort))
		if routes[addr] == nil {
			routes[addr] = &rpcRoutes{workers: &e.clients}
		}
		routes[addr].ws = rpcRoute{srv.WebsocketHandler(c.WSOrigins), c.WSRPCPrefix}
	}
	for addr, handler := range routes {
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		e.listeners = append(e.listeners, ln)
		t := gethrpc.DefaultHTTPTimeouts
		srv := &http.Server{Handler: handler, BaseContext: func(net.Listener) context.Context { return ctx }, ReadTimeout: t.ReadTimeout, ReadHeaderTimeout: t.ReadHeaderTimeout, WriteTimeout: t.WriteTimeout, IdleTimeout: t.IdleTimeout}
		e.httpServers = append(e.httpServers, srv)
		start = append(start, func() { _ = srv.Serve(ln) })
	}
	if !c.IPCDisable {
		serve, err := e.prepareIPC(ctx, dir, c, apis)
		if err != nil {
			return nil, err
		}
		start = append(start, serve)
	}
	return start, nil
}

func (e *rpcEndpoints) prepareIPC(ctx context.Context, dir string, c RPCConfig, apis []gethrpc.API) (func(), error) {
	srv, err := e.server(c, apis, nil)
	if err != nil {
		return nil, err
	}
	path := c.IPCPath
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	ln, err := listenIPC(ctx, path)
	if err != nil {
		return nil, err
	}
	e.listeners = append(e.listeners, ln)
	return func() { e.serveIPC(ctx, ln, srv) }, nil
}

const ipcAcceptRetryDelay = time.Second

func (e *rpcEndpoints) serveIPC(ctx context.Context, ln net.Listener, srv *gethrpc.Server) {
	for {
		conn, err := ln.Accept()
		if err == nil {
			e.clients.Go(func() { srv.ServeCodec(gethrpc.NewCodec(conn), 0) })
			continue
		}
		if !netutil.IsTemporaryError(err) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(ipcAcceptRetryDelay):
		}
	}
}

func listenIPC(ctx context.Context, path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	var config net.ListenConfig
	ln, err := config.Listen(ctx, "unix", path)
	if errors.Is(err, syscall.EADDRINUSE) {
		// Preserve live sockets and files. A dead node can leave a refused socket behind.
		info, statErr := os.Lstat(path)
		if statErr != nil || info.Mode()&os.ModeSocket == 0 {
			return nil, err
		}
		dialer := net.Dialer{Timeout: time.Second}
		conn, dialErr := dialer.DialContext(ctx, "unix", path)
		if dialErr == nil {
			_ = conn.Close()
			return nil, err
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, err
		}
		if err = os.Remove(path); err != nil {
			return nil, err
		}
		ln, err = config.Listen(ctx, "unix", path)
	}
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}
