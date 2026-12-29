package noderun

import (
	"bytes"
	"io"

	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

func TestMetricsDuringProduction(t *testing.T) {
	s := serviceAtGenesis(t, testGenesis, "")
	n, err := telemetry.New(t.Context(), telemetry.Config{}, "validator", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	n.Registry.MustRegister(nodeCollector{s, n})
	s.mu.Lock()
	defer s.mu.Unlock()
	n.RecoveryRound.WithLabelValues().Set(3)
	done := make(chan error, 1)
	go func() {
		done <- testutil.GatherAndCompare(n.Registry, bytes.NewBufferString(`
# HELP metis_history_pruned_through_height End height of the last processed Accepted range, including retained native history.
# TYPE metis_history_pruned_through_height gauge
metis_history_pruned_through_height 0
# HELP metis_history_released_bytes_total Logical native L1 History witness bytes removed.
# TYPE metis_history_released_bytes_total counter
metis_history_released_bytes_total 0
# HELP metis_history_released_objects_total Distinct native L1 History witnesses removed.
# TYPE metis_history_released_objects_total counter
metis_history_released_objects_total 0
# HELP metis_recovery_round Current active recovery round.
# TYPE metis_recovery_round gauge
metis_recovery_round 3
# HELP metis_signature_pruned_through_height End height of the last finalized settlement range whose signatures were fully pruned.
# TYPE metis_signature_pruned_through_height gauge
metis_signature_pruned_through_height 0
`), "metis_recovery_round", "metis_signature_pruned_through_height", "metis_history_pruned_through_height", "metis_history_released_bytes_total", "metis_history_released_objects_total",
			// No settlement route is configured. Even zero-valued DA
			// counters and pending counts must be absent.
			"metis_da_finalized_height", "metis_da_finalized_execution_height",
			"metis_da_finalized_scan_height", "metis_da_finalized_target_height",
			"metis_da_finalized_last_success_timestamp_seconds",
			"metis_da_finalized_pending_batches", "metis_da_finalized_errors_total")
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("scrape blocked on production coordinator")
	}
}

func TestNodeOperationTraces(t *testing.T) {
	remote := archivedServices(t, "normal")[0]
	local := serviceAtGenesis(t, testGenesis, "")
	info := peer.AddrInfo{ID: remote.host.ID(), Addrs: remote.host.Addrs()}
	if err := local.host.Connect(t.Context(), info); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	spans := make(map[string]*tracepb.Span)
	collectorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var req collector.ExportTraceServiceRequest
		if err = proto.Unmarshal(raw, &req); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, resource := range req.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, s := range scope.Spans {
					spans[s.Name] = s
				}
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer collectorServer.Close()
	metrics, err := telemetry.New(t.Context(), telemetry.Config{SampleRatio: 1, Endpoint: collectorServer.URL}, "validator", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	local.metrics = metrics
	local.host.SetTelemetry(metrics)
	ctx := metrics.Context(t.Context())
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	// Source confirmation is required before choosing either production path.
	local.signer, err = testkeys.Open(t.TempDir(), key, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = local.signer.Close() }()
	if err = local.produce(ctx, protocol.SignedRoute{}, newSyncSchedule()); err == nil {
		t.Fatal("production without source confirmation")
	}
	if err = local.synchronize(ctx, info, false); err != nil {
		t.Fatal(err)
	}
	if local.node.Head() != remote.node.Head() {
		t.Fatal("sync did not install the archived head")
	}
	metrics.Close()
	mu.Lock()
	defer mu.Unlock()
	for _, pair := range [][2]string{{"node.produce", "production.context"}, {"sync.install", "sync.replay_local"}, {"node.sync", "sync.install"}, {"node.sync", "sync.bundle_fetch"}} {
		parent, child := spans[pair[0]], spans[pair[1]]
		if parent == nil || child == nil || !bytes.Equal(parent.SpanId, child.ParentSpanId) || !bytes.Equal(parent.TraceId, child.TraceId) {
			t.Fatalf("lost trace relationship %v", pair)
		}
	}
	if spans["auction.open"] != nil {
		t.Fatal("auction started without an authenticated build context")
	}
	if spans["sync.replay_verify"] != nil {
		t.Fatal("ordinary synchronization ran a remote Witness replay")
	}
	if spans["production.context"].Status.GetCode() != tracepb.Status_STATUS_CODE_ERROR || spans["node.produce"].Status.GetCode() != tracepb.Status_STATUS_CODE_ERROR || spans["sync.install"].Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR {
		t.Fatal("incorrect stage outcomes")
	}
}

func TestSignedOpenJailGauges(t *testing.T) {
	s := serviceAtGenesis(t, testGenesis, "")
	var logs bytes.Buffer
	n, err := telemetry.New(t.Context(), telemetry.Config{}, "relay", &logs)
	if err != nil {
		t.Fatal(err)
	}
	n.Registry.MustRegister(nodeCollector{s, n})
	head := s.node.Head()
	n.ObserveRoster(head, protocol.MaxSequencers, []uint64{5})
	if !strings.Contains(logs.String(), "sequencer registry full") || !strings.Contains(logs.String(), "last recoverable sequencer") {
		t.Fatal("missing registry warnings")
	}
	logs.Reset()
	n.ObserveRoster(head, 2, []uint64{5, 10})
	if !strings.Contains(logs.String(), "sequencer availability updated") {
		t.Fatal("missing recovery")
	}
	check := func(eligible, expiry int) {
		t.Helper()
		all, err := n.Registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int{}
		for _, metric := range all {
			if metric.GetType().String() == "GAUGE" {
				got[metric.GetName()] = int(metric.GetMetric()[0].GetGauge().GetValue())
			}
		}
		for name, want := range map[string]int{"registered_sequencers": 2, "recoverable_sequencers": 2, "eligible_sequencers": eligible, "earliest_jail_expiry": expiry} {
			if value, ok := got["metis_"+name]; ok != (want >= 0) || (ok && value != want) {
				t.Errorf("%s got %d (available=%t), want %d", name, value, ok, want)
			}
		}
	}
	check(-1, -1)
	o := protocol.Open{Parent: head, Height: head.H + 1, Attempt: protocol.FirstAttempt, OpenTime: 4}
	n.ObserveOpen(o)
	check(0, 5)
	o.Attempt++
	o.OpenTime = 5
	n.ObserveOpen(o)
	check(1, 10)
	o.Attempt++
	o.OpenTime = 10
	n.ObserveOpen(o)
	check(2, -1)
	o.Attempt--
	o.OpenTime = 4
	n.ObserveOpen(o)
	check(2, -1)
	if !strings.Contains(logs.String(), "all recoverable sequencers temporarily jailed") {
		t.Fatal("missing jail alert")
	}
}
