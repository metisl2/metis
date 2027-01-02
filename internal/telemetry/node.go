// Package telemetry records local node diagnostics. Protocol decisions never read these values.
package telemetry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/metisl2/metis/protocol"
)

type Config struct {
	Format, Level, Endpoint string
	SampleRatio             float64
}

type Node struct {
	Registry     *prometheus.Registry
	Logger       *slog.Logger
	tracer       trace.Tracer
	provider     *sdk.TracerProvider
	remote       atomic.Pointer[RemoteHead]
	availability atomic.Pointer[AuctionAvailability]

	daPriceFallbacks     prometheus.Counter
	firstDAPriceFallback sync.Once

	Production, ValidatorTips, PenaltyCharges, TreasuryPaid, KeyRejections, KeyRefunds         *prometheus.CounterVec
	PendingPenalty, LastEligible, HubQueued, HubExported, PendingKeys, EarliestKeyExpiry       *prometheus.GaugeVec
	ValidatorSeconds                                                                           *prometheus.GaugeVec
	validatorSince                                                                             uint64
	Installed, Publications, Failures                                                          *prometheus.CounterVec
	Signed, Delivery, Deadlines, Recovery                                                      *prometheus.CounterVec
	StatusTriggers, HeadEncodings, RoutePreparations, Reservations, Fallbacks, Payload, Gossip *prometheus.CounterVec
	BidSpent, WinningBids                                                                      *prometheus.CounterVec
	Calls, Admissions, Attempts, Dropped, DroppedHeaders, LedgerHeights                        *prometheus.CounterVec

	LastAdvance, RecoveryRound, Usable, InFlight, BidWork                                      *prometheus.GaugeVec
	SyncStage, ProductionStage, AuctionStage, P2P, Maintenance, HTTP, LedgerReplay, StateDrain *prometheus.HistogramVec
}

type RemoteHead struct {
	H, E     uint64
	Observed time.Time
}

func (n *Node) ObserveRemote(h, e uint64) {
	if n != nil {
		n.remote.Store(&RemoteHead{h, e, time.Now()})
	}
}
func (n *Node) Remote() *RemoteHead { return n.remote.Load() }

type contextKey struct{}

func (n *Node) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, contextKey{}, n)
}
func From(ctx context.Context) *Node { n, _ := ctx.Value(contextKey{}).(*Node); return n }

// WithoutNode isolates a disposable replay from the live node's counters,
// gauges and logs. Keep deadlines and cancellation, but prevent replay from
// writing height attributes onto the caller's maintenance span.
func WithoutNode(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, contextKey{}, (*Node)(nil))
	return trace.ContextWithSpanContext(ctx, trace.SpanContextFromContext(ctx))
}

func New(ctx context.Context, c Config, role string, output io.Writer) (*Node, error) {
	var level slog.Level
	if c.Level != "" {
		switch strings.ToLower(c.Level) {
		case "debug", "info", "warn", "error":
		default:
			return nil, errors.New("invalid log level")
		}
		if err := level.UnmarshalText([]byte(c.Level)); err != nil {
			return nil, err
		}
	}
	opts := &slog.HandlerOptions{Level: level}
	var handler slog.Handler
	switch c.Format {
	case "", "text":
		handler = slog.NewTextHandler(output, opts)
	case "json":
		handler = slog.NewJSONHandler(output, opts)
	default:
		return nil, errors.New("invalid log format")
	}
	if math.IsNaN(c.SampleRatio) || c.SampleRatio < 0 || c.SampleRatio > 1 {
		return nil, errors.New("trace sample ratio outside [0,1]")
	}
	n := &Node{Registry: prometheus.NewRegistry(), Logger: slog.New(handler).With("role", role), tracer: noop.NewTracerProvider().Tracer("metis-node")}
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
			return nil, errors.New("trace endpoint must be an HTTP(S) collector URL")
		}
		if u.Path == "" || u.Path == "/" {
			u.Path = "/v1/traces"
		}
		exp, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(u.String()))
		if err != nil {
			return nil, err
		}
		n.provider = sdk.NewTracerProvider(sdk.WithSampler(sdk.ParentBased(sdk.TraceIDRatioBased(c.SampleRatio))), sdk.WithResource(resource.NewSchemaless(attribute.String("service.name", "metis-node"), attribute.String("metis.role", role))), sdk.WithBatcher(exp, sdk.WithMaxQueueSize(2048), sdk.WithExportTimeout(3*time.Second)))
		n.tracer = n.provider.Tracer("metis-node")
	}
	n.register(role)
	return n, nil
}

// InstallProcessHooks directs Geth dispatch and asynchronous SDK errors to this node.
func (n *Node) InstallProcessHooks() {
	otel.SetTracerProvider(RPCProvider{node: n})
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) { n.Logger.Warn("telemetry SDK operation failed") }))
}

func (n *Node) Close() {
	if n.provider != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := n.provider.Shutdown(ctx); err != nil {
			n.Logger.Warn("trace export did not finish")
		}
	}
}

func Result(err error) string {
	var timeout net.Error
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	default:
		return "error"
	}
}
func Log(ctx context.Context, level slog.Level, msg string, args ...any) {
	n := From(ctx)
	if n == nil {
		return
	}
	sc := trace.SpanContextFromContext(ctx)
	if sc.IsSampled() {
		args = append(args, "trace_id", sc.TraceID().String(), "span_id", sc.SpanID().String())
	}
	n.Logger.Log(ctx, level, msg, args...)
}

// Start measures a bounded operation, preserving its parent span and local cancellation.
func Start(ctx context.Context, group, stage string) (context.Context, func(string)) {
	n := From(ctx)
	if n == nil {
		return ctx, func(string) {}
	}
	ctx, span := n.tracer.Start(ctx, group+"."+stage)
	start := time.Now()
	return ctx, func(result string) {
		elapsed := time.Since(start).Seconds()
		switch group {
		case "sync":
			n.SyncStage.WithLabelValues(stage, result).Observe(elapsed)
		case "production":
			n.ProductionStage.WithLabelValues(stage, result).Observe(elapsed)
		case "auction":
			n.AuctionStage.WithLabelValues(stage, result).Observe(elapsed)
		case "maintenance":
			n.Maintenance.WithLabelValues(stage, result).Observe(elapsed)
		}
		span.SetAttributes(attribute.String("result", result))
		if result == "error" || result == "timeout" || result == "rejected" || result == "unavailable" {
			span.SetStatus(codes.Error, result)
		}
		Log(ctx, slog.LevelDebug, "operation finished", "operation", group+"."+stage, "result", result, "duration_seconds", elapsed)
		span.End()
	}
}
func Kind(kind uint8) string {
	switch protocol.CommitResult(kind) {
	case protocol.Normal:
		return "normal"
	case protocol.NoReveal:
		return "no_reveal"
	case protocol.InvalidPayload:
		return "invalid_payload"
	default:
		return "unknown"
	}
}

// ObserveDAPriceFallback counts attempts even if the installed history is
// unavailable. A hot block with a missing index should not flood the node log.
func (n *Node) ObserveDAPriceFallback(ctx context.Context, h *types.Header) {
	if n == nil {
		return
	}
	n.daPriceFallbacks.Inc()
	n.firstDAPriceFallback.Do(func() {
		Log(n.Context(ctx), slog.LevelWarn, "Missing or malformed DA price index, checking installed NORMAL", "block", h.Hash(), "number", h.Number)
	})
}

func (n *Node) register(role string) {
	r := promauto.With(n.Registry)
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return r.NewCounterVec(prometheus.CounterOpts{Name: "metis_" + name, Help: help}, labels)
	}
	gauge := func(name, help string, labels ...string) *prometheus.GaugeVec {
		return r.NewGaugeVec(prometheus.GaugeOpts{Name: "metis_" + name, Help: help}, labels)
	}
	buckets := []float64{.001, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60}
	hist := func(name, help string, bounds []float64, labels ...string) *prometheus.HistogramVec {
		return r.NewHistogramVec(prometheus.HistogramOpts{Name: "metis_" + name + "_duration_seconds", Help: help, Buckets: bounds}, labels)
	}
	gauge("node_info", "Configured node role.", "role").WithLabelValues(role).Set(1)
	n.Production = counter("production_blocks_total", "Installed heights by production source.", "source")
	n.ValidatorTips = counter("validator_tips_wei_total", "Gross Tips paid on installed Validator builds in wei.", "kind")
	n.ValidatorSeconds = gauge("validator_production_seconds", "Signed elapsed time of the current consecutive Validator run observed by this process.")
	n.Installed = counter("blocks_installed_total", "New heights installed by this process.", "kind")
	n.Publications = counter("l1_publications_total", "Installed CL publications on execution advances.", "mode")
	n.Failures = counter("sync_failures_total", "Failed attempts to synchronize from a source.", "reason")
	n.Signed = counter("results_signed_total", "Fresh result signatures durably recorded.", "kind")
	n.Delivery = counter("auction_delivery_events_total", "Local Reveal delivery milestones.", "event")
	n.Deadlines = counter("auction_deadline_misses_total", "Late arrivals or signing operations.", "window")
	n.Recovery = counter("recovery_events_total", "Observed recovery transitions.", "event")
	n.StatusTriggers = counter("p2p_status_triggers_total", "Outbound Status starts by trigger and merged anomaly requests.", "trigger")
	n.HeadEncodings = counter("p2p_head_encodings_total", "Installed snapshots encoded for one-way HeadUpdate delivery.")
	n.RoutePreparations = counter("auction_route_preparations_total", "Targets prepared for Open by route cache state and number of eligible gateways.", "cache", "gateways")
	n.Reservations = counter("relay_reservations_total", "Actual relay reservation requests.", "action", "result")
	n.Fallbacks = counter("relay_fallbacks_total", "Successful operations through a fallback gateway.", "operation")
	n.Payload = counter("p2p_payload_bytes_total", "Encoded application payload bytes transferred, excluding frame headers.", "direction")
	n.Gossip = counter("p2p_gossip_validation_total", "Local gossip validator decisions.", "topic", "decision")
	n.daPriceFallbacks = counter("da_price_fallbacks_total", "Receipt price lookups that fall back to installed NORMAL history.").WithLabelValues()
	n.LedgerHeights = counter("ledger_replay_heights_total", "Consensus heights verified while reconstructing historical ledgers.")
	n.LedgerReplay = hist("ledger_replay", "Elapsed time rebuilding a historical ledger.", buckets, "result")
	n.StateDrain = hist("state_writer_wait", "Wait for exclusive access to the state generation.", buckets, "operation")
	n.Calls = counter("rpc_calls_total", "Dispatched JSON-RPC calls including batch items.", "method_group", "result")
	n.BidSpent = counter("sequencer_bid_spent_gwei_total", "Winning price paid on installed auction NORMALs.", "index")
	n.PenaltyCharges = counter("penalty_charged_gwei_total", "Bid and Bond charges on installed CL-only heights.", "kind", "balance")
	n.TreasuryPaid = counter("treasury_penalty_paid_gwei_total", "Accumulated penalty settled by installed NORMALs.")
	n.PendingPenalty = gauge("pending_penalty_gwei", "Penalty awaiting the next NORMAL.")
	n.LastEligible = gauge("last_build_eligible_sequencers", "Eligible count at the last installed signed build context.")
	n.HubQueued = gauge("hub_queued_requests", "Outstanding Hub requests after a NORMAL.")
	n.HubExported = gauge("hub_exported_sequence", "Last exported Hub sequence.")
	n.PendingKeys = gauge("pending_keys", "Requests waiting for key activation or cleanup.")
	n.EarliestKeyExpiry = gauge("earliest_key_expiry_height", "Earliest outstanding key expiry height.")
	n.KeyRefunds = counter("key_reveal_refunds_total", "KeyReveal fee refunds made claimable or claimed at installed heights.", "stage")
	n.KeyRejections = counter("key_requests_rejected_total", "Rejected key requests by terminal CL reason.", "reason")
	n.WinningBids = counter("auction_selections_total", "Signed selections by score tie, amount tie and bid ceiling.", "score_tie", "amount_tie", "max_bid")
	n.Admissions = counter("txpool_admissions_total", "Transaction pool admission outcomes.", "result")
	n.Attempts = counter("auction_attempts_total", "New auction open intents.")
	n.Dropped = counter("tx_announcement_dropped_total", "Pool admissions with a full local announcement queue.")
	n.DroppedHeaders = counter("header_announcement_dropped_total", "Installed signed headers with a full local announcement queue.")
	n.LastAdvance = gauge("head_last_advance_timestamp_seconds", "Local time when this process last advanced the common head.")
	n.RecoveryRound = gauge("recovery_round", "Current active recovery round.")
	n.Usable = gauge("relay_usable_gateways", "Gateways reserved and synchronized during the latest maintenance pass.")
	n.InFlight = gauge("rpc_http_requests_in_flight", "JSON-RPC HTTP requests being processed.")
	n.SyncStage = hist("sync_stage", "Duration of one synchronization stage.", buckets, "stage", "result")
	n.BidWork = gauge("auction_bid_work", "Resources used by the latest auction intake and freeze.", "stage")
	n.ProductionStage = hist("production_stage", "Time to prepare a build context or complete a Validator build.", buckets, "stage", "result")
	n.AuctionStage = hist("auction_stage", "Duration of one auction stage.", buckets, "stage", "result")
	n.P2P = hist("p2p_request", "Local application protocol request duration.", buckets, "operation", "direction", "result")
	n.Maintenance = hist("history_maintenance", "History maintenance pass duration.", append(buckets, 120, 300, 600), "task", "result")
	n.HTTP = hist("rpc_http_request", "JSON-RPC HTTP request duration including history lock wait.", buckets, "status_class")
	n.Registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
}

func Height(ctx context.Context, height uint64) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("metis.height", strconv.FormatUint(height, 10)))
}
func Auction(ctx context.Context, height, attempt uint64) {
	Height(ctx, height)
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("metis.attempt", strconv.FormatUint(attempt, 10)))
	Log(ctx, slog.LevelDebug, "auction opened", "height", height, "attempt", attempt)
}

// InstalledProduction runs after joint publication under the node coordinator.
// Only the successful candidate contributes income, including reverted transactions.
type Production struct {
	Height, ExecutionHeight, Time, OpenTime uint64
	Updated                                 bool
	Kind                                    uint8
	Validator                               bool
	BidIndex, BidAmount                     uint64
	Previous, Pending                       uint64
	Priority, Reveal                        float64
	Eligible                                int
}

func (n *Node) InstalledProduction(ctx context.Context, r Production) {
	n.installedHead(ctx, r)
	previous, pending := r.Previous, r.Pending
	n.LastEligible.WithLabelValues().Set(float64(r.Eligible))
	n.PendingPenalty.WithLabelValues().Set(float64(pending))
	kind := protocol.CommitResult(r.Kind)
	if kind == protocol.Normal {
		n.TreasuryPaid.WithLabelValues().Add(float64(previous))
	}
	if !r.Validator {
		n.Production.WithLabelValues("auction").Inc()

		if kind == protocol.Normal {
			n.BidSpent.WithLabelValues(strconv.FormatUint(r.BidIndex, 10)).Add(float64(r.BidAmount))
		} else {
			n.PenaltyCharges.WithLabelValues(Kind(r.Kind), "bid").Add(float64(r.BidAmount))
			if kind == protocol.InvalidPayload {
				n.PenaltyCharges.WithLabelValues(Kind(r.Kind), "bond").Add(float64(pending - previous - r.BidAmount))
			}
		}
		n.validatorSince = 0
		n.ValidatorSeconds.WithLabelValues().Set(0)
		return
	}
	n.Production.WithLabelValues("validator").Inc()
	if n.validatorSince == 0 {
		n.validatorSince = r.OpenTime
		n.Logger.Warn("Validator production started with no eligible sequencers", "height", r.Height, "open_time", n.validatorSince)
	}
	n.ValidatorSeconds.WithLabelValues().Set(float64(r.Time - n.validatorSince))
	n.ValidatorTips.WithLabelValues("priority").Add(r.Priority)
	n.ValidatorTips.WithLabelValues("key_reveal").Add(r.Reveal)
}

func (n *Node) installedHead(ctx context.Context, r Production) {
	kind := Kind(r.Kind)
	n.Installed.WithLabelValues(kind).Inc()
	n.LastAdvance.WithLabelValues().SetToCurrentTime()
	if protocol.CommitResult(r.Kind) == protocol.Normal {
		mode := "inherit"
		if r.Updated {
			mode = "update"
		}
		n.Publications.WithLabelValues(mode).Inc()
	}
	n.RecoveryRound.DeleteLabelValues()
	Log(ctx, slog.LevelInfo, "head installed", "height", r.Height, "slot", r.Height, "execution_height", r.ExecutionHeight, "kind", kind)
}
