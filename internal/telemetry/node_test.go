package telemetry

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/metisl2/metis/storage"
)

func TestExportAndLogCorrelation(t *testing.T) {
	received := make(chan *collector.ExportTraceServiceRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/traces" {
			t.Errorf("path %s", r.URL.Path)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var req collector.ExportTraceServiceRequest
		if err = proto.Unmarshal(data, &req); err != nil {
			t.Error(err)
			return
		}
		received <- &req
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer server.Close()
	var output bytes.Buffer
	n, err := New(t.Context(), Config{Format: "json", Endpoint: server.URL, SampleRatio: 1}, "full", &output)
	if err != nil {
		t.Fatal(err)
	}
	ctx, end := Start(n.Context(t.Context()), "node", "sync")
	child, finish := Start(ctx, "sync", "replay_verify")
	Log(child, slog.LevelDebug, "filtered debug event")
	Log(child, slog.LevelWarn, "replay rejected", "height", 7)
	finish("error")
	end("error")
	n.Close()
	var req *collector.ExportTraceServiceRequest
	select {
	case req = <-received:
	default:
		t.Fatal("shutdown did not flush the sampled trace")
	}
	spans := map[string]*tracepb.Span{}
	for _, r := range req.ResourceSpans {
		for _, scope := range r.ScopeSpans {
			for _, s := range scope.Spans {
				spans[s.Name] = s
			}
		}
	}
	root, stage := spans["node.sync"], spans["sync.replay_verify"]
	if len(spans) != 2 || root == nil || stage == nil || !bytes.Equal(root.TraceId, stage.TraceId) || !bytes.Equal(root.SpanId, stage.ParentSpanId) || stage.Status.GetCode() != tracepb.Status_STATUS_CODE_ERROR {
		t.Fatalf("unexpected spans %v", spans)
	}
	var line struct {
		TraceID string `json:"trace_id"`
		SpanID  string `json:"span_id"`
		Role    string
		Height  int
		Msg     string
	}
	if err = json.Unmarshal(output.Bytes(), &line); err != nil || line.TraceID != hex.EncodeToString(stage.TraceId) || line.SpanID != hex.EncodeToString(stage.SpanId) || line.Role != "full" || line.Height != 7 || line.Msg != "replay rejected" {
		t.Fatalf("log %s (%v)", output.String(), err)
	}
}

type testRPC struct{}

func (testRPC) Missing() (string, error)          { return "", storage.ErrHeaderUnavailable }
func (testRPC) Ping() string                      { return "pong" }
func (testRPC) Observed(ctx context.Context) bool { return From(ctx) != nil }

func TestStreamRPCContext(t *testing.T) {
	n, err := New(t.Context(), Config{}, "archive", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	defer otel.SetTracerProvider(otel.GetTracerProvider())
	otel.SetTracerProvider(RPCProvider{node: n})
	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("metis", testRPC{}); err != nil {
		t.Fatal(err)
	}
	client := rpc.DialInProc(server)
	defer client.Close()
	var observed bool
	if err := client.CallContext(t.Context(), &observed, "metis_observed"); err != nil || !observed {
		t.Fatal("stream RPC lost the node metrics context", err)
	}
}

func TestBatchMetricsWithoutSampling(t *testing.T) {
	otel.SetTracerProvider(RPCProvider{})
	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("metis", testRPC{}); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []Config{{}, {Endpoint: "http://127.0.0.1:1", SampleRatio: 0}} {
		var logs bytes.Buffer
		n, err := New(t.Context(), cfg, "archive", &logs)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(`[{"jsonrpc":"2.0","id":"private-id","method":"metis_ping"},{"jsonrpc":"2.0","id":2,"method":"secret_unregistered"},{"jsonrpc":"2.0","method":"metis_missing","id":3}]`))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		n.ObserveHTTP(server).ServeHTTP(response, req)
		n.Close()
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "pong") || !strings.Contains(response.Body.String(), "-32601") {
			t.Fatal(response.Body.String())
		}
		if err = testutil.GatherAndCompare(n.Registry, strings.NewReader(`
# HELP metis_rpc_calls_total Dispatched JSON-RPC calls including batch items.
# TYPE metis_rpc_calls_total counter
metis_rpc_calls_total{method_group="metis",result="ok"} 1
metis_rpc_calls_total{method_group="metis",result="unavailable"} 1
metis_rpc_calls_total{method_group="other",result="method_not_found"} 1
`), "metis_rpc_calls_total"); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(logs.String(), "private-id") || strings.Contains(logs.String(), "secret_unregistered") {
			t.Fatal("request data in logs")
		}
	}
}
func TestExporterUnavailable(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	// The SDK may log a failed retry after Close returns at its deadline.
	logs, err := os.CreateTemp(t.TempDir(), "telemetry-*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := logs.Close(); err != nil {
			t.Error(err)
		}
	}()
	n, err := New(t.Context(), Config{Format: "json", Endpoint: server.URL + "/private-path", SampleRatio: 1}, "full", logs)
	if err != nil {
		t.Fatal(err)
	}
	n.InstallProcessHooks()
	_, end := Start(n.Context(t.Context()), "sync", "install")
	end("ok")
	done := make(chan struct{})
	go func() { n.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown waited for unreachable collector")
	}
	output, err := os.ReadFile(logs.Name())
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
		var entry struct{ Msg, Level string }
		if err := json.Unmarshal([]byte(line), &entry); err != nil || entry.Level != "WARN" || strings.Contains(line, "private-path") {
			t.Fatalf("unexpected exporter diagnostic: %q", line)
		}
		switch entry.Msg {
		case "telemetry SDK operation failed", "trace export did not finish":
		default:
			t.Fatalf("unexpected exporter diagnostic: %q", line)
		}
	}
}
func TestConfigErrors(t *testing.T) {
	for _, cfg := range []Config{{Level: "verbose"}, {Format: "xml"}, {SampleRatio: math.NaN()}, {SampleRatio: 1.1}, {Endpoint: "file:///tmp/private"}} {
		if _, err := New(context.Background(), cfg, "full", io.Discard); err == nil {
			t.Fatalf("accepted %+v", cfg)
		}
	}
}

func TestSampledRPCBoundary(t *testing.T) {
	otel.SetTracerProvider(RPCProvider{})
	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("metis", testRPC{}); err != nil {
		t.Fatal(err)
	}
	n, err := New(t.Context(), Config{}, "full", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	recorder := tracetest.NewSpanRecorder()
	n.provider = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer n.Close()
	n.tracer = n.provider.Tracer("metis-node")
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(`[{"jsonrpc":"2.0","method":"metis_ping","id":"request-secret"},{"jsonrpc":"2.0","method":"eth_method-secret","params":["input-secret"],"id":2}]`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("traceparent", "00-11111111111111111111111111111111-2222222222222222-01")
	response := httptest.NewRecorder()
	n.ObserveHTTP(server).ServeHTTP(response, req)
	spans := recorder.Ended()
	if len(spans) != 3 {
		t.Fatalf("expected one HTTP root and two calls, got %d", len(spans))
	}
	root := spans[2]
	if root.Name() != "node.rpc" || root.Parent().IsValid() || root.SpanContext().TraceID().String() == "11111111111111111111111111111111" {
		t.Fatal("RPC trace did not start locally")
	}
	for i, want := range []string{"rpc.metis", "rpc.other"} {
		s := spans[i]
		if s.Name() != want || s.Parent().SpanID() != root.SpanContext().SpanID() || s.Status().Description != "" && s.Status().Description != "method_not_found" || len(s.Attributes()) != 0 || len(s.Events()) != 0 {
			t.Fatalf("unexpected RPC child %s %v %v", s.Name(), s.Status(), s.Attributes())
		}
	}
}
