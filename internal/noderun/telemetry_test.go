package noderun

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/internal/testtrace"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/snapshot"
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
# HELP metis_recovery_round Current active recovery round.
# TYPE metis_recovery_round gauge
metis_recovery_round 3
# HELP metis_signature_pruned_through_height End height of the last finalized settlement range whose signatures were fully pruned.
# TYPE metis_signature_pruned_through_height gauge
metis_signature_pruned_through_height 0
`), "metis_recovery_round", "metis_signature_pruned_through_height",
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
	endpoint, collected := testtrace.Collect(t)
	metrics, err := telemetry.New(t.Context(), telemetry.Config{SampleRatio: 1, Endpoint: endpoint}, "validator", io.Discard)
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
	spans := collected()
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

// A temporary Archive node independently installs H1, but the live node has
// only one production and its current auction must remain visible.
func TestArchiveRecoveryTelemetry(t *testing.T) {
	m, err := telemetry.New(t.Context(), telemetry.Config{}, "observer", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	ctx := m.Context(t.Context())
	source := unpackHistory(t, "source")
	live := serviceAtGenesis(t, source, HistoryFull)
	live.metrics = m
	live.host.SetTelemetry(m)
	if err := live.bootstrap(ctx, source, 1); err != nil {
		t.Fatal(err)
	}
	head := live.node.Head()
	m.ObserveRoster(head, 2, []uint64{0, 0})
	m.ObserveOpen(protocol.Open{Parent: head, Height: head.H + 1, Attempt: 1, OpenTime: head.Time + 1})
	check := func() {
		t.Helper()
		produced := testutil.ToFloat64(m.Production.WithLabelValues("auction")) + testutil.ToFloat64(m.Production.WithLabelValues("validator"))
		installed := testutil.ToFloat64(m.Installed.WithLabelValues("normal"))
		roster := m.Availability(head)
		if live.node.Head() != head || produced != 1 || installed != 1 || roster == nil || roster.Attempt != 1 {
			t.Fatalf("live H%d, produced %g, installed %g, availability %+v", live.node.Head().H, produced, installed, roster)
		}
	}
	check()
	stage, end := telemetry.Start(ctx, "maintenance", "state_prune")
	defer end("ok")
	for range 2 {
		archive := serviceAtGenesis(t, source, HistoryArchive)
		if err := archive.bootstrap(t.Context(), source, 1); err != nil {
			t.Fatal(err)
		}
		archive.handlers(t.Context(), false)
		info := peer.AddrInfo{ID: archive.host.ID(), Addrs: archive.host.Addrs()}
		if err := live.host.Connect(stage, info); err != nil {
			t.Fatal(err)
		}
		before := outboundCount(t, m, "history/manifest")
		cursor, err := live.recoverArchiveRange(stage, info.ID, snapshot.Trust{}, false, head)
		if err != nil || cursor.Head != head {
			t.Fatalf("archive replay H%d: %v", cursor.Head.H, err)
		}
		if outboundCount(t, m, "history/manifest") <= before {
			t.Fatal("lost live archive fetch metrics")
		}
		check()
	}
}
