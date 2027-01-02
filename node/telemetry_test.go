package node

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/internal/testtrace"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

func TestTelemetrySignedAndInstalled(t *testing.T) {
	img := testgenesis.Approved(t)
	n := installed(t, t.TempDir(), img)
	v := validatorSigner(t, t.TempDir(), 1)
	s := sequencerSigner(t, t.TempDir(), 2)
	defer func() {
		if err := errors.Join(n.Close(), v.Close(), s.Close()); err != nil {
			t.Error(err)
		}
	}()
	metrics, err := telemetry.New(t.Context(), telemetry.Config{}, "validator", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ctx := metrics.Context(t.Context())
	clock := testClock(n.Head().Time)
	raw, err := n.Produce(ctx, &clock, v, s, protocol.Quote{BidGwei: 20})
	if err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(metrics.WinningBids.WithLabelValues("false", "false", "false")); got != 1 {
		t.Fatal("fresh selections", got)
	}
	recovered, err := n.RecoverResult(ctx, v)
	if err != nil || !bytes.Equal(raw, recovered) {
		t.Fatal("signed record recovery", err)
	}
	if testutil.ToFloat64(metrics.Signed.WithLabelValues("normal")) != 1 || testutil.CollectAndCount(metrics.Installed) != 0 || testutil.CollectAndCount(metrics.LastAdvance) != 0 {
		t.Fatal("signature recovery advanced or recounted a result")
	}
	if _, err = n.ReplayBundle(ctx, storage.ReplayBundle{Record: raw}, nil, nil); err == nil {
		t.Fatal("missing witness accepted")
	}
	if testutil.CollectAndCount(metrics.Installed) != 0 {
		t.Fatal("failed replay counted as installed")
	}
	for range 2 {
		if err = n.Import(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}
	if testutil.ToFloat64(metrics.Installed.WithLabelValues("normal")) != 1 || testutil.ToFloat64(metrics.Publications.WithLabelValues("inherit")) != 1 || testutil.CollectAndCount(metrics.LastAdvance) != 1 {
		t.Fatal("installation telemetry differs from the one committed height")
	}
}

type refusingSelectionKey struct {
	signing.Key
	refuse bool
}

func (*refusingSelectionKey) Deterministic() bool { return false }
func (k *refusingSelectionKey) SignDigest(ctx context.Context, a signing.Algorithm, d common.Hash) ([]byte, error) {
	if k.refuse {
		return nil, signing.ErrSigningRefused
	}
	return k.Key.SignDigest(ctx, a, d)
}

func TestSelectionRetryTelemetry(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	fixture := fixtureFor(f.val)
	backend := &refusingSelectionKey{Key: testkeys.Key{Private: fixture.key}.Backend()}
	dir := t.TempDir()
	v, err := rolesigner.Open(dir, backend, f.val.Key(), fixture, f.n.image.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	metrics, err := telemetry.New(t.Context(), telemetry.Config{}, "validator", &logs)
	if err != nil {
		t.Fatal(err)
	}
	ctx := metrics.Context(t.Context())
	v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		backend.refuse = p == protocol.SelectionSigning && stage == "intent"
	}
	offers := []consensus.Offer{{Index: 0, Signer: f.seq}, {Index: 1, Signer: f.other}}
	if _, err := f.n.ProduceBlock(ctx, &f.clock, v, Production{Offers: offers}); !errors.Is(err, signing.ErrSigningRefused) || f.n.Halted() {
		t.Fatal("refusal", err)
	}
	if testutil.CollectAndCount(metrics.WinningBids) != 0 || bytes.Contains(logs.Bytes(), []byte("winning bid")) {
		t.Fatal("counted refused signature")
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	backend.refuse = false
	v, err = rolesigner.Open(dir, backend, f.val.Key(), fixture, f.n.image.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = v.Close() }()
	// Retry without bidders so the recovered Selection is durable but delivery must wait.
	if _, err := f.n.ProduceBlock(ctx, &f.clock, v, Production{}); err == nil || err.Error() != "selected delivery service unavailable" || f.n.Halted() {
		t.Fatal("delivery outage", err)
	}
	check := func() {
		t.Helper()
		if got := testutil.ToFloat64(metrics.WinningBids.WithLabelValues("true", "true", "false")); got != 1 || testutil.CollectAndCount(metrics.WinningBids) != 1 || bytes.Count(logs.Bytes(), []byte("winning bid")) != 1 {
			t.Fatal("selection count or log", got, logs.String())
		}
	}
	check()
	if _, err := f.n.ProduceBlock(ctx, &f.clock, v, Production{Offers: offers}); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestProductionTelemetry(t *testing.T) {
	t.Parallel()
	img, _ := auctionGenesis(t, 2)
	f := newRequestNodes(t, img)
	f.outcome(protocol.NoReveal, 0, f.seq)
	f.outcome(protocol.InvalidPayload, 1, f.other)
	coinbase := common.Address(f.n.native.Validator)
	before := f.el().GetBalance(coinbase).ToBig()
	f.selfBuild(f.tx(3, common.HexToAddress("0xbeef"), 1, ""))
	credited := f.el().GetBalance(coinbase).ToBig()
	credited.Sub(credited, before)
	metrics, err := telemetry.New(t.Context(), telemetry.Config{}, "gateway", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer metrics.Close()
	ctx := metrics.Context(t.Context())
	n := installed(t, t.TempDir(), img)
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	for i, step := range f.steps {
		for range 2 {
			if err := n.Import(ctx, step.Record); err != nil {
				t.Fatal(err)
			}
		}
		if got := testutil.ToFloat64(metrics.PendingPenalty.WithLabelValues()); got != []float64{1, 3, 0}[i] {
			t.Fatalf("H%d pending %v", i+1, got)
		}
	}
	if testutil.CollectAndCount(metrics.BidSpent) != 0 || testutil.ToFloat64(metrics.PenaltyCharges.WithLabelValues("no_reveal", "bid")) != 1 || testutil.ToFloat64(metrics.PenaltyCharges.WithLabelValues("invalid_payload", "bid")) != 1 || testutil.ToFloat64(metrics.PenaltyCharges.WithLabelValues("invalid_payload", "bond")) != 1 || testutil.ToFloat64(metrics.TreasuryPaid.WithLabelValues()) != 3 {
		t.Fatal("penalty counted as revenue or settled more than once")
	}
	if testutil.ToFloat64(metrics.Production.WithLabelValues("validator")) != 1 || testutil.ToFloat64(metrics.Production.WithLabelValues("auction")) != 2 || testutil.ToFloat64(metrics.LastEligible.WithLabelValues()) != 0 {
		t.Fatal("incorrect installed sources")
	}
	verifier, proof, load := installedTestRange(t, n, 1, 3)
	for cut := 0; cut <= len(f.steps); cut++ {
		t.Run(fmt.Sprintf("interrupt_after_%d", cut), func(t *testing.T) {
			dir := t.TempDir()
			dst := installed(t, dir, img)
			m, err := telemetry.New(t.Context(), telemetry.Config{}, "observer", io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			ctx := m.Context(t.Context())
			install := func() {
				t.Helper()
				if err := dst.InstallSignatureRange(ctx, verifier, &proof, load); err != nil {
					t.Fatal(err)
				}
			}
			if cut == 0 {
				install()
			} else {
				staged := 0
				dst.afterSync = func(stage string) {
					if stage == "signature-height" {
						staged++
						if staged == cut {
							panic(stage)
						}
					}
				}
				func() {
					defer func() {
						if recover() != "signature-height" {
							t.Fatal("missed interruption")
						}
					}()
					install()
				}()
				if dst.Head().H != 0 || testutil.CollectAndCount(m.Installed) != 0 || testutil.CollectAndCount(m.Production) != 0 ||
					testutil.CollectAndCount(m.PenaltyCharges) != 0 || testutil.CollectAndCount(m.LastAdvance) != 0 {
					t.Fatal("staging published a height or counters")
				}
				if err := dst.Close(); err != nil {
					t.Fatal(err)
				}
				dst, err = OpenNodeContext(ctx, dir, img)
				if err != nil {
					t.Fatal(err)
				}
			}
			defer func() { _ = dst.Close() }()
			advanced := dst.History().LastAdvance()
			for pass := range 2 {
				if pass == 1 {
					install()
				}
				value := testutil.ToFloat64
				if dst.Head() != n.Head() || value(m.Production.WithLabelValues("validator")) != 1 ||
					value(m.Production.WithLabelValues("auction")) != 2 || value(m.TreasuryPaid.WithLabelValues()) != 3 ||
					value(m.ValidatorTips.WithLabelValues("priority")) != float64(credited.Uint64()) ||
					value(m.PenaltyCharges.WithLabelValues("no_reveal", "bid")) != 1 ||
					value(m.PenaltyCharges.WithLabelValues("invalid_payload", "bid")) != 1 ||
					value(m.PenaltyCharges.WithLabelValues("invalid_payload", "bond")) != 1 {
					t.Fatal("range lost or duplicated published production accounting")
				}
				for _, kind := range []string{"normal", "no_reveal", "invalid_payload"} {
					if value(m.Installed.WithLabelValues(kind)) != 1 {
						t.Fatalf("expected one published %s height", kind)
					}
				}
				if advanced.IsZero() || dst.History().LastAdvance() != advanced {
					t.Fatal("missing or repeated range advance time")
				}
				if value(m.Publications.WithLabelValues("inherit")) != 1 || testutil.CollectAndCount(m.LastAdvance) != 1 {
					t.Fatal("missing or repeated publication")
				}
			}
		})
	}
	if got := testutil.ToFloat64(metrics.ValidatorTips.WithLabelValues("priority")); credited.Sign() <= 0 || got != float64(credited.Uint64()) {
		t.Fatalf("reported priority fee %v, credited %v, block gas %d", got, credited, n.CurrentHeader().GasUsed)
	}
}

func TestInstalledGaugesAfterRestart(t *testing.T) {
	t.Parallel()
	img, _ := auctionGenesis(t, 2)
	f := newRequestNodes(t, img)
	f.normal(f.creationTransactions(1, 1000)...)
	f.outcome(protocol.NoReveal, 0, f.seq)
	dir := t.TempDir()
	n := installed(t, dir, img)
	for _, step := range f.steps {
		if err := n.Import(t.Context(), step.Record); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	m, err := telemetry.New(t.Context(), telemetry.Config{}, "observer", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	n, err = OpenNodeContext(m.Context(t.Context()), dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	if n.Head() != f.n.Head() || testutil.CollectAndCount(m.Production) != 0 ||
		testutil.CollectAndCount(m.Installed) != 0 || testutil.CollectAndCount(m.LastAdvance) != 0 {
		t.Fatal("reopening an installed head counted a new installation")
	}
	// The penalty jailed one member. The last build had two eligible
	// members and the Hub cursors still belong to the preceding NORMAL.
	for _, tc := range []struct {
		name  string
		gauge *prometheus.GaugeVec
		want  float64
	}{
		{"penalty", m.PendingPenalty, 1},
		{"eligible", m.LastEligible, 2},
		{"queued", m.HubQueued, 0},
		{"exported", m.HubExported, 1},
		{"pending", m.PendingKeys, 1},
		{"expiry", m.EarliestKeyExpiry, 257},
	} {
		if testutil.CollectAndCount(tc.gauge) != 1 {
			t.Errorf("missing %s gauge", tc.name)
		} else if got := testutil.ToFloat64(tc.gauge.WithLabelValues()); got != tc.want {
			t.Errorf("%s = %g, want %g", tc.name, got, tc.want)
		}
	}
}

func TestDAPriceTelemetry(t *testing.T) {
	source := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, source)
	for _, level := range []string{"error", "warn"} {
		t.Run(level, func(t *testing.T) {
			dir := t.TempDir()
			seed := installed(t, dir, image)
			if err := seed.ReplayDirectory(t.Context(), source, 1, nil); err != nil {
				t.Fatal(err)
			}
			fees := captureFeeHistory(t, seed, seed.GetHeaderByNumber(1))
			want, err := metisrpc.ReadReceipt(t.Context(), seed.ExecutionChain(), fees.receipts[0].tx)
			if err != nil || want == nil {
				t.Fatal("baseline receipt", err)
			}
			key := archivedDAPriceKey(fees.hash)
			if err := errors.Join(seed.cl.Delete(key), seed.Close()); err != nil {
				t.Fatal(err)
			}

			var logs bytes.Buffer
			m, err := telemetry.New(t.Context(), telemetry.Config{Format: "json", Level: level}, "observer", &logs)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(m.Close)
			n, err := OpenNodeContext(m.Context(t.Context()), dir, image)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = n.Close() })
			fees.assertBlock(t, n)
			client := (&requestHistory{t: t, replica: n}).rpcClient()
			checkAttempts := func(count int) {
				t.Helper()
				expected := fmt.Sprintf(`# HELP metis_da_price_fallbacks_total Receipt price lookups that fall back to installed NORMAL history.
# TYPE metis_da_price_fallbacks_total counter
metis_da_price_fallbacks_total %d
`, count)
				if err := testutil.GatherAndCompare(m.Registry, strings.NewReader(expected), "metis_da_price_fallbacks_total"); err != nil {
					t.Fatal(err)
				}
			}
			assertSingleTxReceipts(t, client, want, "repaired index")
			checkAttempts(0)
			replayKey := storage.ReplayKey(1)
			record, err := n.cl.Get(replayKey)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(n.cl.Delete(key), n.cl.Delete(replayKey)); err != nil {
				t.Fatal(err)
			}
			assertReceiptRPCError(t, client, want, -32001, "historical DA price unavailable")
			checkAttempts(2)
			if err := n.cl.Put(replayKey, record); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				assertSingleTxReceipts(t, client, want, "missing index")
			}
			checkAttempts(6)
			if exists, err := n.cl.Has(key); err != nil || exists {
				t.Fatal("receipt fallback changed the price index", err)
			}
			var messages []string
			decoder := json.NewDecoder(&logs)
			for decoder.More() {
				var event struct {
					Level, Role, Msg string
					Block            common.Hash
				}
				if err := decoder.Decode(&event); err != nil || event.Level != "WARN" || event.Role != "observer" || event.Block != fees.hash {
					t.Fatalf("unexpected DA price log: %+v, %v", event, err)
				}
				messages = append(messages, event.Msg)
			}
			var expected []string
			if level == "warn" {
				expected = []string{"Staging DA price index repair from verified NORMAL", "Missing or malformed DA price index, checking installed NORMAL"}
			}
			if !slices.Equal(messages, expected) {
				t.Errorf("node log messages %q, want %q", messages, expected)
			}
		})
	}
}

// Each endpoint gets a fresh observer because only the first fallback logs.
func TestDAPriceFallbackTrace(t *testing.T) {
	defer otel.SetTracerProvider(otel.GetTracerProvider())
	otel.SetTracerProvider(telemetry.RPCProvider{})
	source := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, source)
	for _, method := range []string{"eth_getTransactionReceipt", "eth_getBlockReceipts"} {
		t.Run(method, func(t *testing.T) {
			dir := t.TempDir()
			if err := image.Install(dir); err != nil {
				t.Fatal(err)
			}
			endpoint, collected := testtrace.Collect(t)
			var logs bytes.Buffer
			cfg := telemetry.Config{Format: "json", Level: "warn", Endpoint: endpoint, SampleRatio: 1}
			m, err := telemetry.New(t.Context(), cfg, "observer", &logs)
			if err != nil {
				t.Fatal(err)
			}
			n, err := OpenNodeContext(m.Context(t.Context()), dir, image)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = n.Close() })
			if err := n.ReplayDirectory(t.Context(), source, 1, nil); err != nil {
				t.Fatal(err)
			}
			fees := captureFeeHistory(t, n, n.GetHeaderByNumber(1))
			if err := n.cl.Delete(archivedDAPriceKey(fees.hash)); err != nil {
				t.Fatal(err)
			}
			rpcServer, err := metisrpc.NewServer(n.InstalledView, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(rpcServer.Stop)
			server := httptest.NewServer(m.ObserveHTTP(rpcServer))
			t.Cleanup(server.Close)
			client, err := gethrpc.DialContext(t.Context(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.Close)
			var got []*metisrpc.FeeReceipt
			if method == "eth_getTransactionReceipt" {
				var one *metisrpc.FeeReceipt
				err = client.CallContext(t.Context(), &one, method, fees.receipts[0].tx)
				got = []*metisrpc.FeeReceipt{one}
			} else {
				err = client.CallContext(t.Context(), &got, method, fees.hash)
			}
			// Wait for the HTTP handler to end its parent span before flushing.
			server.Close()
			m.Close()
			if err != nil || len(got) != 1 || got[0] == nil || got[0].DAGasPrice != 875_001 {
				t.Fatalf("recovered receipt %v: %v", got, err)
			}
			spans := collected()
			root, call := spans["node.rpc"], spans["rpc.chain"]
			if root == nil || call == nil || !bytes.Equal(root.TraceId, call.TraceId) || !bytes.Equal(root.SpanId, call.ParentSpanId) {
				t.Fatal("missing RPC trace or wrong parent")
			}
			var event struct {
				TraceID string `json:"trace_id"`
				SpanID  string `json:"span_id"`
				Block   common.Hash
			}
			if err := json.Unmarshal(logs.Bytes(), &event); err != nil || event.Block != fees.hash ||
				event.TraceID != hex.EncodeToString(call.TraceId) || event.SpanID != hex.EncodeToString(call.SpanId) {
				t.Fatalf("fallback warning does not identify the sampled RPC call: %s, %v", logs.String(), err)
			}
		})
	}
}
