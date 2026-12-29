package node

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/pk910/dynamic-ssz/sszutils"

	"github.com/metisl2/metis/consensus"
	sample "github.com/metisl2/metis/internal/testcandidate"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestDeliveryCutoff(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	for _, tc := range []struct {
		name                string
		late, closed, retry bool
		kind                protocol.CommitResult
		round               uint64
	}{
		{"inclusive", false, true, false, protocol.Normal, 0},
		{"retry-revised-winner", false, true, true, protocol.Normal, 0},
		{"closed-late", true, true, false, protocol.NoReveal, 0},
		{"closed-oversized", true, true, false, 0, 0},
		{"unreliable-late", true, false, false, protocol.Normal, 1},
		{"wrong-descriptor", false, true, false, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := installed(t, t.TempDir(), img)
			v, s := validatorSigner(t, t.TempDir(), 1), sequencerSigner(t, t.TempDir(), 2)
			defer func() {
				if err := errors.Join(n.Close(), v.Close(), s.Close()); err != nil {
					t.Error(err)
				}
			}()
			clock := testClock(n.head.Time)
			first := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 10}, Deliver: func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
				t.Fatal("delivered superseded bid")
				return consensus.Delivery{}, nil
			}}
			interrupted := errors.New("delivery interrupted")
			retry := tc.retry
			winner := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 20}, Deliver: func(_ context.Context, sel protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
				if retry {
					retry = false
					return consensus.Delivery{}, interrupted
				}
				clock = testClock(sel.Selection.RevealDeadline)
				if tc.late {
					clock++
				}
				_, raw, err := s.Intent(1, protocol.BidSigning, protocol.FirstAttempt, 20)
				if err != nil {
					return consensus.Delivery{}, err
				}
				var delivery protocol.CandidateDelivery
				err = protocol.UnmarshalSSZ(&delivery, raw)
				if tc.name == "wrong-descriptor" {
					delivery.OriginalInput[0] ^= 1
				}
				if tc.name == "closed-oversized" {
					delivery.OriginalInput = make([]byte, protocol.MaxCandidateBytes+1)
				}
				return consensus.Delivery{OriginalInput: delivery.OriginalInput, WindowClosed: tc.closed}, err
			}}
			id := "cutoff-" + tc.name
			var data []byte
			produce := func() error {
				var e error
				data, e = n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{first, winner}})
				return e
			}
			var err error
			if tc.retry || tc.name == "closed-oversized" {
				err = produce()
			} else {
				err = measureCandidate(t, id, produce)
				sample.Save(t, id, []any{data, n.Head(), n.Halted()})
			}
			if tc.kind == 0 {
				if tc.name == "closed-oversized" {
					if !errors.Is(err, sszutils.ErrListTooBig) {
						t.Fatalf("lost framing error on late delivery: %v", err)
					}
				} else {
					sample.RejectionText(t, id, err, "unattributable delivery")
				}
				at, raw, e := v.ReceivedDelivery(1, 0)
				if data != nil || e != nil || at != 0 || raw != nil || n.Halted() {
					t.Fatal("rejected delivery affected judgment", e)
				}
				return
			}
			if tc.retry {
				if !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				if _, err = n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{first}}); err == nil || err.Error() != "selected delivery service unavailable" {
					t.Fatalf("superseded delivery service: %v", err)
				}
				data, err = n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{first, winner}})
			}
			if tc.round != 0 {
				sample.RejectionText(t, id, err, "delivery outside frozen window")
				if err == nil || err.Error() != "delivery outside frozen window" {
					t.Fatalf("late delivery without reliable closure: %v", err)
				}
				data, err = n.ProduceBlock(t.Context(), &clock, v, Production{})
			}
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(data)
			if err != nil {
				t.Fatal(err)
			}
			if r.Header.Kind != uint8(tc.kind) || (r.Decision.DecisionWindowStart == r.Selection.SignedTime) != (tc.round == 0) {
				t.Fatalf("kind %d window %d", r.Header.Kind, r.Decision.DecisionWindowStart)
			}
			if err = n.Import(t.Context(), data); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type interruptDeliveryClock struct {
	testClock
	onWait func()
	onNow  func()
}

func (c *interruptDeliveryClock) Now() uint64 {
	if c.onNow != nil {
		c.onNow()
	}
	return c.testClock.Now()
}

func (c *interruptDeliveryClock) WaitUntil(ctx context.Context, stamp uint64) error {
	if c.onWait != nil {
		c.onWait()
	}
	return c.testClock.WaitUntil(ctx, stamp)
}

func TestPreparedDeliveryRestart(t *testing.T) {
	t.Parallel()

	const dirVar = "METIS_PREPARED_DELIVERY_DIR"
	const stopped = 75
	img := testgenesis.Approved(t)
	dir := os.Getenv(dirVar)
	if dir != "" {
		n := installed(t, dir, img)
		v, s := validatorSigner(t, filepath.Join(dir, "validator"), 1), sequencerSigner(t, filepath.Join(dir, "sequencer"), 2)
		clock := interruptDeliveryClock{testClock: testClock(n.head.Time)}
		outage := errors.New("delivery unavailable")
		offer := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 10}, Deliver: func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
			return consensus.Delivery{}, outage
		}}
		if _, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}}); !errors.Is(err, outage) {
			t.Fatal(err)
		}
		clock.testClock += 10
		offer.Deliver = func(_ context.Context, _ protocol.SignedSelection, d protocol.DeliveryRecovery) (consensus.Delivery, error) {
			if d.RecoveryRound != 1 {
				t.Fatal("wrong round")
			}
			_, raw, err := s.Intent(1, protocol.BidSigning, protocol.FirstAttempt, 10)
			clock.onWait = func() { os.Exit(stopped) }
			if err != nil {
				return consensus.Delivery{}, err
			}
			var delivery protocol.CandidateDelivery
			err = protocol.UnmarshalSSZ(&delivery, raw)
			return consensus.Delivery{OriginalInput: delivery.OriginalInput}, err
		}
		_, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}})
		t.Fatal("did not exit before WindowStart", err)
	}
	dir = t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPreparedDeliveryRestart$")
	cmd.Env = append(os.Environ(), dirVar+"="+dir)
	output, err := cmd.CombinedOutput()
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != stopped {
		t.Fatalf("unexpected child exit %v %s", err, output)
	}
	n, err := OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	v := validatorSigner(t, filepath.Join(dir, "validator"), 1)
	s := sequencerSigner(t, filepath.Join(dir, "sequencer"), 2)
	defer func() {
		if err := errors.Join(n.Close(), v.Close(), s.Close()); err != nil {
			t.Error(err)
		}
	}()
	clock := testClock(n.head.Time + 12)
	data, err := n.ProduceBlock(t.Context(), &clock, v, Production{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision.DecisionWindowStart <= r.Selection.RevealDeadline || r.Header.Time != r.Decision.DecisionWindowStart {
		t.Fatal("did not recover in the authorized window")
	}
	// Re-evaluate the selected input on the original parent. A later Notice
	// supersedes the old deadline for both delivery and absence decisions.
	start := r.Decision.DecisionWindowStart
	end := start + r.Open.RevealWindow
	for _, tc := range []struct {
		at     uint64
		absent bool
		want   string
	}{
		{start - 1, false, "result before authorized window"},
		{r.Selection.RevealDeadline, true, "result before authorized window"},
		{end - 1, true, "missing timely delivery judgment"},
		{end, true, ""},
	} {
		trial := *r
		trial.Header.Time = tc.at
		if tc.absent {
			trial.Header.Kind = uint8(protocol.NoReveal)
			trial.OriginalInput = nil
		}
		_, _, _, got := n.round().Evaluate(t.Context(), &trial)
		if (got == nil) != (tc.want == "") || got != nil && got.Error() != tc.want {
			t.Fatalf("recovered result at %d, absent=%v: got %v, want %q", tc.at, tc.absent, got, tc.want)
		}
	}
	if err = n.Import(t.Context(), data); err != nil {
		t.Fatal(err)
	}
	data, err = n.Produce(t.Context(), &clock, v, s, protocol.Quote{BidGwei: 10})
	if err != nil {
		t.Fatal(err)
	}
	if err = n.Import(t.Context(), data); err != nil || n.head.E != 2 {
		t.Fatal("next height", err)
	}
}

func TestRecoveryConflictsWithDurableJudgment(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	n := installed(t, t.TempDir(), img)
	v, s := validatorSigner(t, t.TempDir(), 1), sequencerSigner(t, t.TempDir(), 2)
	defer func() {
		if err := errors.Join(n.Close(), v.Close(), s.Close()); err != nil {
			t.Error(err)
		}
	}()
	clock := testClock(n.head.Time)
	outage := errors.New("service unavailable")
	offer := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 10}, Deliver: func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
		return consensus.Delivery{}, outage
	}}
	if _, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}}); !errors.Is(err, outage) {
		t.Fatal(err)
	}
	clock += 10
	offer.Deliver = nil
	data, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		t.Fatal(err)
	}
	// A prior-round receipt and a later notice are mutually exclusive durable facts.
	receipt, err := protocol.MarshalSSZ(&protocol.CandidateDelivery{OriginalInput: r.OriginalInput, KeyRevealWitnesses: r.KeyRevealWitnesses})
	if err != nil {
		t.Fatal(err)
	}
	if err = v.StoreReceivedDelivery(1, 0, r.Selection.SignedTime, receipt); err == nil || err.Error() != "delivery judgment uses superseded or unauthorized window" {
		t.Fatalf("obsolete worker wrote a final receipt: %v", err)
	}
	if resumed, err := n.RecoverResult(t.Context(), v); err != nil || !bytes.Equal(resumed, data) {
		t.Fatalf("obsolete worker affected sealed Result: %v", err)
	}
	if err = n.Import(t.Context(), data); err != nil {
		t.Fatal(err)
	}

}

func TestDeliveryDecisionClockRollback(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	for _, stage := range []string{"before-evaluation", "after-evaluation"} {
		t.Run(stage, func(t *testing.T) {
			n := installed(t, t.TempDir(), img)
			vdir := t.TempDir()
			v, s := validatorSigner(t, vdir, 1), sequencerSigner(t, t.TempDir(), 2)
			defer func() {
				if err := errors.Join(n.Close(), v.Close(), s.Close()); err != nil {
					t.Error(err)
				}
			}()
			clock := interruptDeliveryClock{testClock: testClock(n.head.Time)}
			var observed uint64
			offer := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 10}, Deliver: func(_ context.Context, sel protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
				observed = sel.Selection.RevealDeadline + 5
				clock.testClock = testClock(observed)
				clock.onWait = func() {
					if stage == "before-evaluation" {
						clock.testClock--
						return
					}
					clock.onNow = func() { clock.onNow = func() { clock.testClock-- } }
				}
				return consensus.Delivery{WindowClosed: true}, nil
			}}
			want := "result clock precedes delivery judgment"
			if stage == "after-evaluation" {
				want = "clock moved backwards during decision verification"
			}
			if _, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}}); err == nil || err.Error() != want {
				t.Fatalf("clock rollback: got %v, want %q", err, want)
			}
			if intent, _, err := v.Intent(1, protocol.ResultSigning); err != nil || intent != nil {
				t.Fatal("result reserved despite clock fault", err)
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			v = validatorSigner(t, vdir, 1)
			healthy := testClock(observed + 10)
			data, err := n.ProduceBlock(t.Context(), &healthy, v, Production{})
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(data)
			if err != nil {
				t.Fatal(err)
			}
			if r.Decision.DecisionWindowStart != r.Selection.SignedTime || r.Header.Kind != uint8(protocol.NoReveal) || r.Header.Time != healthy.Now() {
				t.Fatal("lost reliable no-reveal judgment")
			}
			if err = n.Import(t.Context(), data); err != nil {
				t.Fatal(err)
			}
			if n.native.Members[0].JailUntil != healthy.Now()+n.native.JailSeconds {
				t.Fatal("jail ignored final time")
			}
		})
	}
}

func TestTruncatedTimelyDeliveryCannotBecomeNoReveal(t *testing.T) {
	img := testgenesis.Approved(t)
	for _, mode := range []string{"deadline", "truncated", "clock rollback"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			n := installed(t, t.TempDir(), img)
			dir := t.TempDir()
			v, s := validatorSigner(t, dir, 1), sequencerSigner(t, t.TempDir(), 2)
			defer func() { _ = n.Close(); _ = s.Close(); _ = v.Close() }()
			head := n.Head()
			clock := interruptDeliveryClock{testClock: testClock(head.Time)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var deadline uint64
			input := protocol.Quote{BidGwei: 10}
			raw, err := protocol.MarshalSSZ(&input.CandidateInput)
			if err != nil {
				t.Fatal(err)
			}
			offer := consensus.Offer{Index: 0, Signer: s, Input: input, Deliver: func(_ context.Context, sel protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
				deadline = sel.Selection.RevealDeadline
				clock.testClock = testClock(deadline)
				if mode == "clock rollback" {
					clock.testClock += 8
				} else {
					clock.onWait = cancel
				}
				return consensus.Delivery{OriginalInput: raw}, nil
			}}
			_, err = n.ProduceBlock(ctx, &clock, v, Production{Offers: []consensus.Offer{offer}})
			if mode == "clock rollback" {
				at, saved, readErr := v.PreparedDelivery(1)
				if err == nil || readErr != nil || at != deadline+8 || len(saved) == 0 {
					t.Fatal("missing prepared candidate", err, readErr)
				}
			} else {
				at, saved, readErr := v.ReceivedDelivery(1, 0)
				if !errors.Is(err, context.Canceled) || readErr != nil || at != deadline || len(saved) == 0 {
					t.Fatal("missing timely candidate", err, readErr)
				}
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			if mode == "truncated" {
				db, err := storage.OpenSignerJournal(dir)
				if err != nil {
					t.Fatal(err)
				}
				key := receivedDeliveryKey(1, 0)
				row, err := db.Get(key)
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(db.Put(key, row[:8]), db.Close()); err != nil {
					t.Fatal(err)
				}
			}
			v = validatorSigner(t, dir, 1)
			now := testClock(deadline + 1)
			result, err := n.ProduceBlock(t.Context(), &now, v, Production{})
			if mode == "truncated" {
				if !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != head || len(result) != 0 {
					t.Errorf("unsafe deadline recovery: %v, result bytes %d", err, len(result))
				}
				if intent, _, err := v.Intent(1, protocol.ResultSigning); err != nil || intent != nil {
					t.Fatal("reserved Result", err)
				}
				return
			}
			if mode == "clock rollback" {
				if err == nil || len(result) != 0 || n.Halted() {
					t.Fatal("expected retryable rollback", err)
				}
				if intent, _, err := v.Intent(1, protocol.NoticeSigning, 1); err != nil || intent != nil {
					t.Fatal("reserved premature Notice", err)
				}
				now = testClock(deadline + 8)
				result, err = n.ProduceBlock(t.Context(), &now, v, Production{})
			}
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(result)
			if err != nil || r.Header.Kind != uint8(protocol.Normal) || !bytes.Equal(r.OriginalInput, raw) {
				t.Fatal("lost candidate", err)
			}
		})
	}
}

func receivedDeliveryKey(height, round uint64) []byte {
	key := binary.BigEndian.AppendUint64([]byte("received/"), height)
	return binary.BigEndian.AppendUint64(append(key, byte(protocol.SelectionSigning)), round)
}
