package telemetry

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/metisl2/metis/storage"
)

// RPCProvider consumes geth's per-dispatch hook even when export sampling is zero.
// Geth may attach request IDs, user-supplied method names and raw error messages.
// Only a local method group and a classified result enter our span or registry.
type RPCProvider struct {
	noop.TracerProvider
	node *Node
}

func (p RPCProvider) Tracer(string, ...trace.TracerOption) trace.Tracer {
	return dispatchTracer{node: p.node}
}

type dispatchTracer struct {
	noop.Tracer
	node *Node
}

func (t dispatchTracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	n := From(ctx)
	if n == nil {
		if _, ok := gethrpc.ClientFromContext(ctx); ok && t.node != nil {
			n = t.node
			ctx = n.Context(ctx)
		}
	}
	if n == nil || !strings.HasPrefix(name, "jsonrpc.") || !strings.Contains(name, "/") {
		return ctx, noop.Span{}
	}
	service, method, _ := strings.Cut(strings.TrimPrefix(name, "jsonrpc."), "/")
	group := "other"
	switch service {
	case "eth":
		switch method {
		case "getLogs", "newFilter", "getFilterLogs", "getFilterChanges":
			group = "logs"
		case "getProof":
			group = "proof"
		case "sendRawTransaction":
			group = "tx_submit"
		case "getBalance", "getCode", "getStorageAt", "getTransactionCount", "call", "estimateGas", "createAccessList":
			group = "state"
		default:
			group = "chain"
		}
	case "debug", "trace":
		group = "trace"
	case "metis":
		group = "metis"
	case "net", "web3":
		group = "chain"
	}
	child, span := n.tracer.Start(ctx, "rpc."+group)
	return trace.ContextWithSpanContext(child, span.SpanContext()), &dispatchSpan{node: n, group: group, result: "ok", child: span}
}

type dispatchSpan struct {
	noop.Span
	node          *Node
	group, result string
	child         trace.Span
}

func (s *dispatchSpan) RecordError(err error, _ ...trace.EventOption) {
	s.result = "error"
	if e, ok := errors.AsType[interface {
		error
		ErrorCode() int
	}](err); ok {
		switch e.ErrorCode() {
		case -32600:
			s.result = "invalid_request"
		case -32601:
			s.result = "method_not_found"
			s.group = "other"
			s.child.SetName("rpc.other")
		case -32602:
			s.result = "invalid_params"
		case -32002:
			s.result = "timeout"
		case storage.HistoryUnavailableCode:
			s.result = "unavailable"
		}
	}
}
func (s *dispatchSpan) End(...trace.SpanEndOption) {
	s.node.Calls.WithLabelValues(s.group, s.result).Inc()
	if s.result != "ok" {
		s.child.SetStatus(codes.Error, s.result)
	}
	s.child.End()
}

type responseStatus struct {
	http.ResponseWriter
	status int
}

func (w *responseStatus) WriteHeader(code int)        { w.status = code; w.ResponseWriter.WriteHeader(code) }
func (w *responseStatus) Flush()                      { _ = http.NewResponseController(w.ResponseWriter).Flush() }
func (w *responseStatus) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (n *Node) ObserveHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		n.InFlight.WithLabelValues().Inc()
		defer n.InFlight.WithLabelValues().Dec()
		ctx, end := Start(n.Context(r.Context()), "node", "rpc")
		status := responseStatus{w, http.StatusOK}
		defer func() {
			class := "other"
			switch status.status / 100 {
			case 2:
				class = "2xx"
			case 4:
				class = "4xx"
			case 5:
				class = "5xx"
			}
			n.HTTP.WithLabelValues(class).Observe(time.Since(start).Seconds())
			result := "ok"
			if status.status >= 400 {
				result = "error"
			}
			end(result)
		}()
		rpcCtx := trace.ContextWithSpanContext(ctx, trace.SpanContextFromContext(ctx))
		next.ServeHTTP(&status, r.WithContext(rpcCtx))
	})
}
