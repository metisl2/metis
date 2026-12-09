package node

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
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
		{"unreliable-late", true, false, false, protocol.Normal, 1},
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
			first := consensus.Offer{Index: 1, Signer: s, Input: protocol.Input{BidGwei: 10}, Deliver: func(context.Context, protocol.SignedSelection, protocol.DecisionRecovery) (consensus.Delivery, error) {
				t.Fatal("delivered superseded bid")
				return consensus.Delivery{}, nil
			}}
			interrupted := errors.New("delivery interrupted")
			retry := tc.retry
			winner := consensus.Offer{Index: 1, Signer: s, Input: protocol.Input{BidGwei: 20}, Deliver: func(_ context.Context, sel protocol.SignedSelection, _ protocol.DecisionRecovery) (consensus.Delivery, error) {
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
				return consensus.Delivery{OriginalInput: delivery.OriginalInput, WindowClosed: tc.closed}, err
			}}
			data, err := n.ProduceAuction(t.Context(), &clock, v, []consensus.Offer{first, winner})
			if tc.retry {
				if !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				if _, err = n.ProduceAuction(t.Context(), &clock, v, []consensus.Offer{first}); err == nil || err.Error() != "selected delivery service unavailable" {
					t.Fatalf("superseded delivery service: %v", err)
				}
				data, err = n.ProduceAuction(t.Context(), &clock, v, []consensus.Offer{first, winner})
			}
			if tc.round != 0 {
				if err == nil || err.Error() != "delivery outside frozen window" {
					t.Fatalf("late delivery without reliable closure: %v", err)
				}
				data, err = n.ProduceAuction(t.Context(), &clock, v, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(data)
			if err != nil {
				t.Fatal(err)
			}
			if r.Header.Kind != uint8(tc.kind) || r.Body.Recovery.DecisionRecoveryRound != tc.round {
				t.Fatalf("kind %d round %d", r.Header.Kind, r.Body.Recovery.DecisionRecoveryRound)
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
		offer := consensus.Offer{Index: 1, Signer: s, Input: protocol.Input{BidGwei: 10}, Deliver: func(context.Context, protocol.SignedSelection, protocol.DecisionRecovery) (consensus.Delivery, error) {
			return consensus.Delivery{}, outage
		}}
		if _, err := n.ProduceAuction(t.Context(), &clock, v, []consensus.Offer{offer}); !errors.Is(err, outage) {
			t.Fatal(err)
		}
		clock.testClock += 10
		offer.Deliver = func(_ context.Context, _ protocol.SignedSelection, d protocol.DecisionRecovery) (consensus.Delivery, error) {
			if d.DecisionRecoveryRound != 1 {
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
		_, err := n.ProduceAuction(t.Context(), &clock, v, []consensus.Offer{offer})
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
	data, err := n.ProduceAuction(t.Context(), &clock, v, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		t.Fatal(err)
	}
	if r.Body.Recovery.DecisionRecoveryRound != 1 || r.Header.Time != r.Body.Recovery.ActualRecoveryNotice.Notice.WindowStart {
		t.Fatal("did not recover in the authorized window")
	}
	if err = n.Import(t.Context(), data); err != nil {
		t.Fatal(err)
	}
	data, err = n.Produce(t.Context(), &clock, v, s, protocol.Input{BidGwei: 10})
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
	offer := consensus.Offer{Index: 1, Signer: s, Input: protocol.Input{BidGwei: 10}, Deliver: func(context.Context, protocol.SignedSelection, protocol.DecisionRecovery) (consensus.Delivery, error) {
		return consensus.Delivery{}, outage
	}}
	if _, err := n.ProduceAuction(t.Context(), &clock, v, []consensus.Offer{offer}); !errors.Is(err, outage) {
		t.Fatal(err)
	}
	clock += 10
	offer.Deliver = nil
	data, err := n.ProduceAuction(t.Context(), &clock, v, []consensus.Offer{offer})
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
	if err = v.StoreReceivedDelivery(1, 0, r.Selection.SignedTime, receipt); err != nil {
		t.Fatal(err)
	}
	if _, err = n.RecoverResult(t.Context(), v); err == nil || err.Error() != "recovery intent conflicts with prior delivery judgment" {
		t.Fatalf("recover result with conflicting receipt: %v", err)
	}
	if err = n.Import(t.Context(), data); err != nil {
		t.Fatal(err)
	}
	if _, err = n.Produce(t.Context(), &clock, v, s, protocol.Input{BidGwei: 10}); err == nil || err.Error() != "recovery intent conflicts with prior delivery judgment" {
		t.Fatalf("sign on conflicting history: %v", err)
	}
	if pending, _, err := v.Intent(2, protocol.OpenSigning, protocol.FirstAttempt); err != nil || pending != nil {
		t.Fatal("created intent above conflict", err)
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
			offer := consensus.Offer{Index: 1, Signer: s, Input: protocol.Input{BidGwei: 10}, Deliver: func(_ context.Context, sel protocol.SignedSelection, _ protocol.DecisionRecovery) (consensus.Delivery, error) {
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
			if _, err := n.ProduceAuction(t.Context(), &clock, v, []consensus.Offer{offer}); err == nil || err.Error() != want {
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
			data, err := n.ProduceAuction(t.Context(), &healthy, v, nil)
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(data)
			if err != nil {
				t.Fatal(err)
			}
			if r.Body.Recovery.DecisionRecoveryRound != 0 || r.Header.Kind != uint8(protocol.NoReveal) || r.Header.Time != healthy.Now() {
				t.Fatal("lost reliable no-reveal judgment")
			}
			if err = n.Import(t.Context(), data); err != nil {
				t.Fatal(err)
			}
			if n.native.Members[1].JailUntil != healthy.Now()+n.native.JailSeconds {
				t.Fatal("jail ignored final time")
			}
		})
	}
}
