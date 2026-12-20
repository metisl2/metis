package node

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/signer"
)

func TestSequencerAvailabilityMetrics(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	f := newRequestNodes(t, img)
	dir := t.TempDir()
	if err := img.Install(dir); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	newMonitor := func() (*Node, *telemetry.Node) {
		t.Helper()
		m, err := telemetry.New(t.Context(), telemetry.Config{}, "validator", &logs)
		if err != nil {
			t.Fatal(err)
		}
		n, err := OpenNodeContext(m.Context(t.Context()), dir, img)
		if err != nil {
			t.Fatal(err)
		}
		return n, m
	}
	n, m := newMonitor()
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	check := func(want int) {
		t.Helper()
		a := m.Availability(n.Head())
		if a == nil || a.Registered != want || a.Recoverable != want || a.Attempt != 0 || n.Head() != f.replica.Head() {
			t.Fatalf("want %d qualified and no Open, got %+v", want, a)
		}
	}
	check(2)
	old := n.Head()
	if _, err := n.ProduceBlock(m.Context(t.Context()), &f.clock, f.val, nil, nil); !errors.Is(err, signer.ErrAttemptClosed) {
		t.Fatal(err)
	}
	a := m.Availability(old)
	if n.Head() != old || a == nil || a.Attempt != protocol.FirstAttempt || a.Eligible != 2 || a.EarliestJailExpiry != 0 {
		t.Fatal("empty auction moved head or lost signed eligibility", a)
	}
	for _, member := range []struct {
		index uint64
		seed  byte
	}{{0, 3}, {1, 9}} {
		seq := f.seq
		var txs [][]byte
		if member.index == 0 {
			txs = append(txs, f.tx(3, common.Address(f.n.native.Members[1].Owner), 30_000_000, ""))
		} else {
			seq = f.other
		}
		txs = append(txs, f.tx(member.seed, f.n.frozen.Hub, 0, "request", protocol.Exit, member.index, common.Address{}, uint64(0)))
		raw, err := n.ProduceBlock(m.Context(t.Context()), &f.clock, f.val, []consensus.Offer{{Index: member.index, Signer: seq, Input: protocol.Quote{Transactions: txs}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = n.Import(m.Context(t.Context()), raw); err != nil {
			t.Fatal(err)
		}
		if err = f.replica.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		if m.Availability(old) != nil {
			t.Fatal("stale head visible")
		}
		old = n.Head()
		check(1 - int(member.index))
		if err = n.Close(); err != nil {
			t.Fatal(err)
		}
		n, m = newMonitor()
		check(1 - int(member.index))
	}
	for _, alert := range []string{"no valid bid from eligible sequencers", "last recoverable sequencer", "no recoverable sequencers"} {
		if !strings.Contains(logs.String(), alert) {
			t.Error("missing alert", alert)
		}
	}
}
