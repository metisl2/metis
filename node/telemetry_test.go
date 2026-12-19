package node

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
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
	raw, err := n.Produce(ctx, &clock, v, s, protocol.Input{BidGwei: 20})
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
	if _, err := f.n.ProduceAuction(ctx, &f.clock, v, offers); !errors.Is(err, signing.ErrSigningRefused) || f.n.Halted() {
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
	if _, err := f.n.ProduceAuction(ctx, &f.clock, v, nil); err == nil || err.Error() != "selected delivery service unavailable" || f.n.Halted() {
		t.Fatal("delivery outage", err)
	}
	check := func() {
		t.Helper()
		if got := testutil.ToFloat64(metrics.WinningBids.WithLabelValues("true", "true", "false")); got != 1 || testutil.CollectAndCount(metrics.WinningBids) != 1 || bytes.Count(logs.Bytes(), []byte("winning bid")) != 1 {
			t.Fatal("selection count or log", got, logs.String())
		}
	}
	check()
	if _, err := f.n.ProduceAuction(ctx, &f.clock, v, offers); err != nil {
		t.Fatal(err)
	}
	check()
}
