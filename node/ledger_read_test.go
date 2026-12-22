package node

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
)

// Compare the predecessor available to an RPC reader against the full ledger
// captured while that exact H was current, then force the older replay path.
func TestLedgerReadLifetime(t *testing.T) {
	img := testgenesis.Approved(t)
	f := newRequestNodes(t, img)
	f.normal()
	one := f.n.Head()
	f.normal()
	two := f.n.Head()
	f.normal()
	three := f.n.Head()
	metrics, err := telemetry.New(t.Context(), telemetry.Config{}, "observer", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer metrics.Close()
	ctx := metrics.Context(t.Context())
	read := func(n *Node, want protocol.Head, steps float64) {
		t.Helper()
		counter := metrics.LedgerHeights.WithLabelValues()
		before := testutil.ToFloat64(counter)
		view := n.InstalledView()
		h, ledger, err := view.LedgerStateAt(ctx, want.H)
		if err != nil || h != want || protocol.Hash(ledger.Tree.Root()) != protocol.Hash(want.ConsensusRoot) {
			t.Fatalf("historical ledger H%d: got %+v, %v", want.H, h, err)
		}
		if got := testutil.ToFloat64(counter) - before; got != steps {
			t.Errorf("H%d at H%d replayed %.0f heights, want %.0f", want.H, n.Head().H, got, steps)
		}
		delete(ledger.Members, 0)
		if len(ledger.Registered) > 0 {
			ledger.Registered[0] = 99
		}
		_, again, err := view.LedgerStateAt(ctx, want.H)
		if _, ok := again.Members[0]; err != nil || !ok || again.Registered[0] != 0 {
			t.Fatal("shared mutable role state", err)
		}
	}
	read(f.n, three, 0)
	read(f.n, two, 0)
	read(f.n, one, 1)
	verifier, proof, load := installedTestRange(t, f.n, 1, 3)
	dir := t.TempDir()
	n := installed(t, dir, img)
	if err := n.InstallSignatureRange(ctx, verifier, &proof, load); err != nil {
		t.Fatal(err)
	}
	read(n, two, 0)
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	read(n, two, 0)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for _, h := range []uint64{1, 2, 3} {
		if _, _, err := n.InstalledView().LedgerStateAt(cancelled, h); !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled H%d read: %v", h, err)
		}
	}
}
