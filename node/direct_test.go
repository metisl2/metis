package node

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

type interruptDirect struct {
	n                  *Node
	s                  *rolesigner.Signer
	clock              consensus.Clock
	mode               string
	used               bool
	provider           string
	selectionSignature protocol.NativeSignature
}

func (d *interruptDirect) PrepareRecovery(context.Context) error { return nil }

func (d *interruptDirect) Bid(ctx context.Context, o protocol.Open, sig protocol.NativeSignature, receive consensus.BidReceiver) error {
	r := protocol.AuctionRecord{Open: o, OpenSignature: sig}
	amounts := []uint64{1}
	if d.mode == "signed-gap" {
		amounts = []uint64{10, 11, 12}
	}
	for _, amount := range amounts {
		if err := d.n.auction().SignBid(ctx, d.clock, d.s, &r, 0, protocol.Quote{BidGwei: amount}); err != nil {
			return err
		}
		if d.mode == "bid-before" {
			os.Exit(74)
		}
		if err := receive("bidder", func(complete func() uint64) (protocol.SignedBid, error) {
			complete()
			return r.Winner, nil
		}); err != nil {
			return err
		}
		if d.mode == "bid-after" {
			os.Exit(74)
		}
	}
	return nil
}
func (d *interruptDirect) Reveal(_ context.Context, delivery consensus.DirectDelivery) (*protocol.CircuitWindow, error) {
	d.used = true
	d.provider = delivery.Provider
	d.selectionSignature = delivery.Record.SelectionSignature
	raw, err := d.n.SelectedInput(d.s, delivery.Record, delivery.Plan, 0)
	if err != nil {
		return nil, err
	}
	if d.mode == "reveal-before" || d.mode == "signed-gap" {
		os.Exit(74)
	}
	err = delivery.Receive(func() ([]byte, error) { return raw, nil })
	if err == nil && d.mode == "reveal-after" {
		os.Exit(74)
	}
	return nil, err
}
func TestDirectReceiptRestart(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"bid-before", "bid-after", "reveal-before", "reveal-after", "signed-gap"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := os.Getenv("METIS_RECEIPT_CHILD")
			child := dir != ""
			img := testgenesis.Approved(t)
			if !child {
				dir = t.TempDir()
				if err := img.Install(dir); err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDirectReceiptRestart$/^"+mode+"$")
				cmd.Env = append(os.Environ(), "METIS_RECEIPT_CHILD="+dir)
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 74 {
					t.Fatalf("interruption: %v %s", err, out)
				}
			}
			n, err := OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = n.Close() }()
			validatorDir := filepath.Join(dir, "validator")
			var savedSelection *protocol.Record
			var savedSignature *protocol.NativeSignature
			if !child && mode == "signed-gap" {
				db, err := storage.OpenSignerJournal(validatorDir)
				if err != nil {
					t.Fatal(err)
				}
				rows, err := storage.BidReceipts(db, 1, 1)
				if err != nil || len(rows) != 3 || rows[2].Bid.Bid.Amount != 12 {
					t.Fatal("expected three durable bids", err)
				}
				slot := storage.NewSigningSlot(protocol.SelectionSigning, 1)
				body, materials, err := slot.ReadIntent(db)
				if err != nil {
					t.Fatal(err)
				}
				selected, err := rolesigner.DecodeSelectionMaterials(body, materials)
				if err != nil {
					t.Fatal(err)
				}
				savedSelection = &selected.Record
				savedSignature, err = slot.ReadSignature(db)
				if err != nil || savedSignature == nil {
					t.Fatal("missing Selection signature", err)
				}
				key := []byte("bids/")
				for _, field := range []uint64{1, 1, 1} { // height, attempt, sequence
					key = binary.BigEndian.AppendUint64(key, field)
				}
				if err := db.Delete(key); err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			v := validatorSigner(t, validatorDir, 1)
			defer func() { _ = v.Close() }()
			s := sequencerSigner(t, filepath.Join(dir, "sequencer"), 2)
			defer func() { _ = s.Close() }()
			clock := testClock(n.head.Time + 1)
			d := &interruptDirect{n: n, s: s, clock: &clock}
			if child {
				d.mode = mode
			}
			if !child {
				_, saved, err := v.ReceivedDelivery(1, 0)
				if err != nil || (saved != nil) != (mode == "reveal-after") {
					t.Fatalf("durable reveal %v %v", saved != nil, err)
				}
				o, err := n.open(clock.Now(), 1)
				if err != nil {
					t.Fatal(err)
				}
				entries, err := v.BidReceipts(o)
				if mode == "signed-gap" {
					if err == nil {
						t.Fatal("accepted incomplete journal")
					}
					v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
						if p == protocol.SelectionSigning && stage == "signed" {
							t.Fatal("signed another Selection")
						}
					}
				} else if err != nil || (len(entries) == 0) != (mode == "bid-before") {
					t.Fatalf("durable bids %d %v", len(entries), err)
				}
				switch mode {
				case "reveal-after":
					clock = testClock(o.SelectionDeadline + o.RevealWindow + 20)
				case "reveal-before", "signed-gap":
					clock = testClock(o.BidDeadline)
				}
			}
			raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{{Index: 0, Direct: d}}})
			if !child && (mode == "bid-before" || mode == "bid-after") {
				if !errors.Is(err, rolesigner.ErrAttemptClosed) || len(raw) != 0 || d.used {
					t.Fatal("reused interrupted intake", err)
				}
				raw, err = n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{{Index: 0, Direct: d}}})
			}
			if err != nil {
				t.Fatal(err)
			}
			if savedSelection != nil {
				r, err := protocol.DecodeRecord(raw)
				if err != nil || r.Selection != savedSelection.Selection || d.provider != "" || !bytes.Equal(d.selectionSignature, *savedSignature) ||
					rolesigner.ReceiptKey(r.Winner) != rolesigner.ReceiptKey(savedSelection.Winner) || r.Winner.Bid.Amount != 12 {
					t.Fatal("changed signed winner", err)
				}
			}
			if err = n.Import(t.Context(), raw); err != nil {
				t.Fatal(err)
			}
			if !child && (n.head.E != 1 || d.used == (mode == "reveal-after")) {
				t.Fatal("receipt recovery requested wrong delivery")
			}
		})
	}
}

func TestResultAndRecoveryShareSigner(t *testing.T) {
	t.Parallel()

	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	v, s := validatorSigner(t, t.TempDir(), 1), sequencerSigner(t, t.TempDir(), 2)
	defer func() { _ = n.Close(); _ = v.Close(); _ = s.Close() }()
	clock := testClock(n.Head().Time)
	entered, resume := make(chan struct{}), make(chan struct{})
	offer := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 2}, Deliver: func(ctx context.Context, sel protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
		clock = testClock(sel.Selection.RevealDeadline)
		close(entered)
		<-resume
		return consensus.Delivery{WindowClosed: true}, nil
	}}
	type result struct {
		raw []byte
		err error
	}
	done := make(chan result, 2)
	go func() {
		raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}})
		done <- result{raw, err}
	}()
	<-entered
	later := testClock(clock.Now() + 10)
	competing := make(chan struct{})
	go func() {
		close(competing)
		raw, err := n.ProduceBlock(t.Context(), &later, v, Production{})
		done <- result{raw, err}
	}()
	<-competing
	close(resume)
	a, b := <-done, <-done
	if a.err != nil || b.err != nil || !bytes.Equal(a.raw, b.raw) {
		t.Fatal("competing recovery changed sealed result", a.err, b.err)
	}
	if notice, _, err := v.Intent(1, protocol.NoticeSigning, 1); err != nil || notice != nil {
		t.Fatal("notice issued after result", err)
	}
}

// Cross-check the live validator's private journal with records exported by a
// different process, after all decisions have been installed and the signer stopped.
func TestArchivedCircuitJudgment(t *testing.T) {
	dir := os.Getenv("METIS_AUCTION_ARCHIVE")
	if dir == "" {
		t.Skip("requires the seven-process auction export")
	}
	db, err := pebble.New(filepath.Join(dir, "validator", "signer"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, h := range []uint64{3, 4, 5} {
		archived, err := os.ReadFile(filepath.Join(dir, "export", strconv.FormatUint(h, 10)+".ssz"))
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(archived)
		if err != nil {
			t.Fatal(err)
		}
		if _, prior, err := storage.ReceivedDelivery(db, h, 0); err != nil || prior != nil {
			t.Fatal("interrupted original round produced a judgment", h, err)
		}
		round, err := storage.LatestNoticeRound(db, h)
		if err != nil || round == 0 {
			t.Fatal("missing live Notice", err)
		}
		at, input, err := storage.ReceivedDelivery(db, h, round)
		if err != nil || input == nil || !deliveryMatchesRecord(input, r) {
			t.Fatal("local judgment differs from exported result", h, err)
		}
		if h != 5 {
			continue
		}
		facts, err := storage.ReadCircuitJudgment(db, h, round)
		if err != nil {
			t.Fatal(err)
		}
		selected, err := r.Selection.SelectionID()
		if err != nil {
			t.Fatal(err)
		}
		if facts.Recovery.Notice == nil || facts.Recovery.WindowStart(r.Selection) != r.Decision.DecisionWindowStart || facts.Selection != selected || facts.Auction != r.Selection.AuctionID {
			t.Fatal("window bound to wrong authorization")
		}
		notice := facts.Recovery.Notice.Notice
		w := facts.Window
		if len(w.Gateway) == 0 || len(w.Winner) == 0 || w.SentNanos > w.ReadyNanos || w.ReadyNanos/uint64(time.Second) != notice.NoticeTime ||
			w.ReadyNanos+uint64(500*time.Millisecond) > notice.WindowStart*uint64(time.Second) || w.ClosedNanos/uint64(time.Second) <= notice.RevealDeadline || w.ClosedNanos/uint64(time.Second) > at ||
			w.ElapsedNanos < r.Open.RevealWindow*uint64(time.Second) || w.Probes == 0 || w.ClockRollback || w.MaxGapNanos > uint64(500*time.Millisecond) || at > r.Header.Time {
			t.Fatal("incomplete local service evidence")
		}
	}
}

func TestLoadedAuctionReceipts(t *testing.T) {
	dir := os.Getenv("METIS_LOAD_ARCHIVE")
	if dir == "" {
		t.Skip("requires background devnet acceptance")
	}
	db, err := pebble.New(filepath.Join(dir, "validator", "signer"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	img := testgenesis.Approved(t)
	initial, err := img.BidState()
	if err != nil {
		t.Fatal(err)
	}
	var manifest genesis.Manifest
	if data, err := os.ReadFile("../spec/genesis/manifest.json"); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	key, err := initial.ValidatorKey.Resolve(protocol.NetworkInstanceID(img.NetworkInstanceID()), func(protocol.KeyRecord) ([]byte, error) {
		return manifest.Validator.Key, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for h := 3; h <= 5; h++ {
		t.Run(strconv.Itoa(h), func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(dir, "export", strconv.Itoa(h)+".ssz"))
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(raw)
			if err != nil {
				t.Fatal(err)
			}
			first, err := os.ReadFile(filepath.Join(dir, "first-open-"+strconv.Itoa(h)))
			if err != nil {
				t.Fatal(err)
			}
			if r.Header.Kind != uint8(protocol.Normal) || r.Decision.DecisionWindowStart != r.Selection.SignedTime || protocol.VerifySignature(protocol.SignaturePolicyFor(r.Open.ProtocolVersion), protocol.OpenSigning, &r.Open, first, key) != nil {
				t.Fatal("expected NORMAL for the first eligible signed Open under load")
			}
			receipts, err := storage.BidReceipts(db, r.Open.Height, r.Open.Attempt)
			if err != nil {
				t.Fatal(err)
			}
			for _, receipt := range receipts {
				if receipt.At < r.Open.OpenTime || receipt.At > r.Open.BidDeadline {
					t.Fatal("bid receipt outside attempt")
				}
			}
			for _, receipt := range receipts {
				bid, bidAt := receipt.Bid, receipt.At
				if bid.Bid != r.Winner.Bid || !bytes.Equal(bid.Signature, r.Winner.Signature) {
					continue
				}
				at, input, err := storage.ReceivedDelivery(db, r.Open.Height, 0)
				if err != nil || len(input) == 0 || !deliveryMatchesRecord(input, r) || at < r.Selection.SignedTime || at > r.Selection.RevealDeadline {
					t.Fatal("missing timely winning reveal", err)
				}
				t.Logf("H=%d bid=%d cutoff=%d reveal=%d cutoff=%d", r.Open.Height, bidAt, r.Open.BidDeadline, at, r.Selection.RevealDeadline)
				return
			}
			t.Fatal("missing durable winning bid")
		})
	}
}

func deliveryMatchesRecord(input []byte, r *protocol.Record) bool {
	if len(input) == 0 {
		return len(r.OriginalInput) == 0
	}
	delivery, err := protocol.DecodeCandidateDelivery(input, r.Winner.Descriptor)
	return err == nil && bytes.Equal(delivery.OriginalInput, r.OriginalInput)
}

// The clock crosses the receipt boundary only after the higher offer is
// complete. The transport withholds its decoder result until listener removal.
type handoffCircuit struct {
	*interruptDirect
	testClock
	updates           consensus.BidReceiver
	complete, removed chan struct{}
	update, expire    bool
	beforeRaise       func()
	routeFailure      error
	bidErr            error
}

func (d *handoffCircuit) ListenBidUpdates(_ context.Context, _ protocol.Open, receive consensus.BidReceiver) func() {
	d.updates = receive
	return func() { close(d.removed) }
}

func (d *handoffCircuit) WaitUntil(ctx context.Context, at uint64) error {
	<-d.complete
	return d.testClock.WaitUntil(ctx, at)
}

func (d *handoffCircuit) Bid(ctx context.Context, o protocol.Open, sig protocol.NativeSignature, first consensus.BidReceiver) (err error) {
	defer func() {
		d.bidErr = err
		if err != nil {
			select {
			case <-d.complete:
			default:
				close(d.complete)
			}
		}
	}()
	prior, higher := first, d.updates
	if !d.update {
		prior, higher = higher, prior
	}
	r := protocol.AuctionRecord{Open: o, OpenSignature: sig}
	if err = d.n.auction().SignBid(ctx, d, d.s, &r, 0, protocol.Quote{BidGwei: 10}); err != nil {
		return err
	}
	if err = prior("lower", func(complete func() uint64) (protocol.SignedBid, error) {
		complete()
		return r.Winner, nil
	}); err != nil {
		return err
	}
	if err = d.n.auction().SignBid(ctx, d, d.s, &r, 0, protocol.Quote{BidGwei: 12}); err != nil {
		return err
	}
	d.testClock = testClock(o.BidDeadline)
	return higher("higher", func(complete func() uint64) (protocol.SignedBid, error) {
		at := complete()
		close(d.complete)
		<-d.removed
		if at != o.BidDeadline {
			return protocol.SignedBid{}, errors.New("lost receipt time")
		}
		if d.beforeRaise != nil {
			d.beforeRaise()
		}
		if d.routeFailure != nil {
			a := d.n.RouteAuthority()
			route, err := a.Sign(ctx, d.s, protocol.SequencerRoute(0), []byte("higher"), at)
			if err != nil {
				return protocol.SignedBid{}, err
			}
			get := a.PublicKey
			a.PublicKey = func(protocol.KeyRecord) ([]byte, error) {
				a.PublicKey = get
				return nil, d.routeFailure
			}
			err = a.VerifyRoute(route, []byte("higher"), at)
			if retry := a.VerifyRoute(route, []byte("higher"), at); retry != nil {
				return protocol.SignedBid{}, retry
			}
			return protocol.SignedBid{}, err
		}
		if d.expire {
			d.testClock = testClock(o.SelectionDeadline + 1)
		}
		return r.Winner, nil
	})
}

func TestBidHandoffSelection(t *testing.T) {
	img := testgenesis.Approved(t)
	for _, tc := range []struct {
		name           string
		update, expire bool
		routeFailure   error
	}{
		{name: "first response"}, {name: "update", update: true}, {name: "selection expired", update: true, expire: true},
		{name: "route read failed once", update: true, routeFailure: errors.New("temporary route key read failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRequestNodes(t, img)
			d := &handoffCircuit{interruptDirect: &interruptDirect{n: f.n, s: f.seq}, testClock: f.clock, complete: make(chan struct{}), removed: make(chan struct{}), update: tc.update, expire: tc.expire, routeFailure: tc.routeFailure}
			signed := 0
			f.val.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == protocol.SelectionSigning && stage == "signed" {
					signed++
				}
			}
			raw, err := f.n.ProduceBlock(t.Context(), d, f.val, Production{Offers: []consensus.Offer{{Direct: d}}})
			if tc.routeFailure != nil {
				if !errors.Is(d.bidErr, tc.routeFailure) || !errors.Is(err, tc.routeFailure) || !errors.Is(err, rolesigner.ErrAttemptClosed) || signed != 0 || len(raw) != 0 || d.used {
					t.Fatal("selected from an incomplete intake", signed, d.bidErr, err)
				}
				height := f.n.Head().H + 1
				if attempt, err := f.val.ActiveAttempt(height, protocol.FirstAttempt); err != nil || attempt != 2 {
					t.Fatal("attempt", attempt, err)
				}
				if body, _, err := f.val.Intent(height, protocol.SelectionSigning); err != nil || body != nil {
					t.Fatal("reserved stale selection", err)
				}
				return
			}
			if d.bidErr != nil {
				t.Fatal(d.bidErr)
			}
			if tc.expire {
				if !errors.Is(err, rolesigner.ErrAttemptClosed) || signed != 0 || len(raw) != 0 {
					t.Fatal("signed after deadline", signed, err)
				}
				return
			}
			if err != nil || signed != 1 || !d.used {
				t.Fatal("selection or delivery", signed, err)
			}
			r, err := protocol.DecodeRecord(raw)
			if err != nil || r.Winner.Bid.Amount != 12 || r.Selection.SignedTime > r.Open.SelectionDeadline {
				t.Fatal("unexpected winner", err)
			}
			if peer, err := f.val.BidProvider(r.Open, r.Winner); err != nil || peer != "higher" {
				t.Fatal("provider", peer, err)
			}
			f.installRecord(raw)
			if f.replica.native.Members[0].BidBalanceGwei != 19988 {
				t.Fatal("wrong winner debit")
			}
		})
	}
}

// Lose access to the journal after the timely raise is complete. Both its
// persistence and the subsequent attempt advance must fail before any write.
func TestBidIntakeClosureFailure(t *testing.T) {
	img := testgenesis.Approved(t)
	dir, journal := t.TempDir(), t.TempDir()
	n := installed(t, dir, img)
	v := validatorSigner(t, journal, 1)
	seq := sequencerSigner(t, t.TempDir(), 2)
	defer func() { _ = seq.Close() }()
	parent := n.Head()
	d := &handoffCircuit{interruptDirect: &interruptDirect{n: n, s: seq}, testClock: testClock(parent.Time), complete: make(chan struct{}), removed: make(chan struct{}), update: true}
	var closeErr error
	d.beforeRaise = func() { closeErr = v.Close() }
	raw, err := n.ProduceBlock(t.Context(), d, v, Production{Offers: []consensus.Offer{{Direct: d}}})
	if closeErr != nil || d.bidErr == nil || !errors.Is(err, consensus.ErrBidIntakeUnresolved) || len(raw) != 0 || errors.Is(err, rolesigner.ErrAttemptClosed) || !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != parent {
		t.Errorf("unconfirmed closure: halted=%v close=%v raise=%v production=%v", n.Halted(), closeErr, d.bidErr, err)
	}
	v = validatorSigner(t, journal, 1)
	defer func() { _ = v.Close() }()
	open, _, err := v.Intent(parent.H+1, protocol.OpenSigning, protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	var o protocol.Open
	if err := protocol.UnmarshalSSZ(&o, open); err != nil {
		t.Fatal(err)
	}
	if rows, err := v.BidReceipts(o); err != nil || len(rows) != 1 || rows[0].Bid.Amount != 10 {
		t.Fatal("expected intact lower quote", len(rows), err)
	}
	if attempt, err := v.ActiveAttempt(o.Height, protocol.FirstAttempt); err != nil || attempt != 1 {
		t.Fatal("unexpected advance", attempt, err)
	}
	clock := testClock(o.SelectionDeadline)
	if raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{}); !errors.Is(err, consensus.ErrSafetyHalt) || len(raw) != 0 {
		t.Error("live retry", err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	publish := func(a protocol.PublicAuction) { t.Fatalf("republished interrupted attempt %d", a.Open.Attempt) }
	raw, err = n.ProduceBlock(t.Context(), &clock, v, Production{OnPublicAuction: publish})
	if !errors.Is(err, rolesigner.ErrAttemptClosed) || len(raw) != 0 || n.Halted() || n.Head() != parent {
		t.Errorf("restart selected stale prefix: %v", err)
	}
	if body, _, err := v.Intent(o.Height, protocol.SelectionSigning); err != nil || body != nil {
		t.Fatal("selected the lower quote", err)
	}
	if attempt, err := v.ActiveAttempt(o.Height, protocol.FirstAttempt); err != nil || attempt != 2 {
		t.Fatal("unresolved attempt", attempt, err)
	}
	raw, err = n.Produce(t.Context(), &clock, v, seq, protocol.Quote{BidGwei: 12})
	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil || record.Open.Attempt != 2 || record.Winner.Bid.Amount != 12 || record.Open.Parent != parent {
		t.Fatal("wrong replacement decision", err)
	}
}

type emptyDirect struct {
	*interruptDirect
	clock  *interruptDeliveryClock
	cancel context.CancelFunc
}

func (d emptyDirect) Reveal(_ context.Context, delivery consensus.DirectDelivery) (*protocol.CircuitWindow, error) {
	start := delivery.Record.Selection.SignedTime
	if notice := delivery.Record.Recovery.Notice; notice != nil {
		start = notice.Notice.NoticeTime
	}
	end := delivery.Deadline + 1
	d.clock.testClock = testClock(end)
	d.clock.onWait = d.cancel
	const second = uint64(time.Second)
	return &protocol.CircuitWindow{Gateway: []byte("gateway"), Winner: []byte("winner"), SentNanos: start * second, ReadyNanos: start * second, ClosedNanos: end * second, ElapsedNanos: (end - start) * second, Probes: 20}, nil
}

func TestDirectAbsenceRecovery(t *testing.T) {
	img := testgenesis.Approved(t)
	for _, mode := range []string{"intact", "recovery", "missing", "missing receipt", "wrong selection", "short window", "missing after signing"} {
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
			d := &emptyDirect{interruptDirect: &interruptDirect{n: n, s: s, clock: &clock}, clock: &clock}
			signed := mode == "missing after signing"
			if !signed {
				d.cancel = cancel
			}
			var round uint64
			if mode == "recovery" {
				round = 1
				outage := errors.New("service interrupted")
				offer := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 1}, Deliver: func(_ context.Context, sel protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
					clock.testClock = testClock(sel.Selection.RevealDeadline + 1)
					return consensus.Delivery{}, outage
				}}
				if _, err := n.ProduceBlock(ctx, &clock, v, Production{Offers: []consensus.Offer{offer}}); !errors.Is(err, outage) {
					t.Fatal(err)
				}
			}
			_, err := n.ProduceBlock(ctx, &clock, v, Production{Offers: []consensus.Offer{{Index: 0, Direct: d}}})
			if signed && err != nil || !signed && !errors.Is(err, context.Canceled) {
				t.Fatal("unexpected production outcome", err)
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			facts, err := storage.ReadCircuitJudgment(db, 1, round)
			if err != nil {
				t.Fatal(err)
			}
			key := binary.BigEndian.AppendUint64([]byte("circuit/received/"), 1)
			key = binary.BigEndian.AppendUint64(append(key, byte(protocol.SelectionSigning)), round)
			switch mode {
			case "missing", "missing after signing":
				err = db.Delete(key)
			case "missing receipt":
				err = db.Delete(bytes.TrimPrefix(key, []byte("circuit/")))
			case "wrong selection", "short window":
				if mode == "wrong selection" {
					facts.Selection[0] ^= 1
				} else {
					facts.Window.ElapsedNanos = 0
				}
				raw, encodeErr := protocol.MarshalSSZ(&facts)
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				err = db.Put(key, raw)
			}
			if err := errors.Join(err, db.Close()); err != nil {
				t.Fatal(err)
			}
			v = validatorSigner(t, dir, 1)
			var offers []consensus.Offer
			if mode == "missing receipt" {
				duty, err := v.AuctionDuty(1, protocol.FirstAttempt)
				if err != nil || duty.Selection == nil {
					t.Fatal("missing original Selection", err)
				}
				selected := &duty.Selection.Record
				notice, err := protocol.NewRecoveryNotice(selected.Open, selected.Selection, 1, clock.Now())
				if err != nil {
					t.Fatal(err)
				}
				if sig, err := v.SignNotice(t.Context(), &notice); !errors.Is(err, storage.ErrConflictingSigningIntent) || len(sig) != 0 {
					t.Fatal("orphan judgment allowed Notice reservation", err)
				}
				offers = []consensus.Offer{{Index: 0, Direct: d}}
			}
			result, err := n.ProduceBlock(t.Context(), &clock.testClock, v, Production{Offers: offers})
			if mode == "missing receipt" {
				if body, _, err := v.Intent(1, protocol.NoticeSigning, 1); err != nil || body != nil {
					t.Error("reopened closed delivery round", err)
				}
			}
			if mode == "intact" || mode == "recovery" {
				if err != nil {
					t.Fatal(err)
				}
				r, err := protocol.DecodeRecord(result)
				if err != nil || r.Header.Kind != uint8(protocol.NoReveal) {
					t.Fatal("lost absence judgment", err)
				}
				return
			}
			if !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != head || len(result) != 0 {
				t.Fatal("unsafe absence recovery", err)
			}
			if body, _, err := v.Intent(1, protocol.ResultSigning); err != nil || (body != nil) != signed {
				t.Fatal("changed Result duty", err)
			}
		})
	}
}

func TestSealedNoRevealMissingNoticeSignature(t *testing.T) {
	img := testgenesis.Approved(t)
	for _, stage := range []string{"intent", "signature", "malformed notice", "missing slot"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			n := installed(t, t.TempDir(), img)
			dir := t.TempDir()
			v, s := validatorSigner(t, dir, 1), sequencerSigner(t, t.TempDir(), 2)
			defer func() { _ = n.Close(); _ = s.Close(); _ = v.Close() }()
			head := n.Head()
			clock := testClock(head.Time)
			offer := interruptFirstDelivery(t, n, nil, &clock, v, s)
			if stage == "intent" {
				interruptResultReservation(t, n, nil, &clock, v, offer)
			} else if _, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}}); err != nil {
				t.Fatal(err)
			}
			header, materials, err := v.Intent(1, protocol.ResultSigning)
			if err != nil {
				t.Fatal(err)
			}
			sealed, err := rolesigner.DecodeResultMaterials(header, materials)
			if err != nil || sealed.Record.Header.Kind != uint8(protocol.NoReveal) || sealed.Recovery.RecoveryRound != 1 {
				t.Fatal("wrong sealed duty", err)
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			if auth, err := storage.ReadAuthorization(db, 1, 1); err != nil || auth != nil {
				t.Fatal("unexpected authorization copy", err)
			}
			key := binary.BigEndian.AppendUint64([]byte{byte(protocol.NoticeSigning)}, 1)
			key = binary.BigEndian.AppendUint64(key, 1)
			if stage == "malformed notice" {
				key = append(key, 0)
				row, err := db.Get(key)
				if err != nil {
					t.Fatal(err)
				}
				// Keep a well-framed intent whose Notice SSZ is incomplete.
				binary.LittleEndian.PutUint64(row[32:], 1)
				if err := db.Put(key, row); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := db.Delete(append(key, 1)); err != nil {
					t.Fatal(err)
				}
				if stage == "missing slot" {
					if err := db.Delete(append(key, 0)); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			v = validatorSigner(t, dir, 1)
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) { t.Errorf("unexpected %s %s", p, stage) }
			if sig, err := v.SignResult(t.Context(), protocol.SnapshotSignedRecord(&sealed.Record), 1); !errors.Is(err, storage.ErrConflictingSigningIntent) || len(sig) != 0 {
				t.Fatal("signer reused a Result with missing or corrupt Notice", err)
			}
			result, err := n.ProduceBlock(t.Context(), &clock, v, Production{})
			if !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || len(result) != 0 || n.Head() != head {
				t.Fatal("unsafe sealed absence recovery", err)
			}
			if h, m, err := v.Intent(1, protocol.ResultSigning); err != nil || !bytes.Equal(h, header) || !bytes.Equal(m, materials) {
				t.Fatal("changed sealed Result", err)
			}
		})
	}
}

func interruptResultReservation(t *testing.T, n *Node, publish func(protocol.PublicAuction), clock *testClock, v *rolesigner.Signer, offer consensus.Offer) {
	t.Helper()
	const stop = "Result reserved"
	v.OnSigningStage = func(p protocol.SigningPurpose, step string) {
		if p == protocol.ResultSigning && step == "intent" {
			panic(stop)
		}
	}
	defer func() {
		if recover() != stop {
			t.Fatal("did not interrupt Result reservation")
		}
	}()
	_, _ = n.ProduceBlock(t.Context(), clock, v, Production{OnPublicAuction: publish, Offers: []consensus.Offer{offer}})
}

func interruptFirstDelivery(t *testing.T, n *Node, publish func(protocol.PublicAuction), clock *testClock, v, s *rolesigner.Signer) consensus.Offer {
	t.Helper()
	outage := errors.New("service interrupted")
	offer := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 1}, Deliver: func(ctx context.Context, sel protocol.SignedSelection, recovery protocol.DeliveryRecovery) (consensus.Delivery, error) {
		if recovery.Notice == nil {
			*clock = testClock(sel.Selection.RevealDeadline + 1)
			return consensus.Delivery{}, outage
		}
		return consensus.Delivery{WindowClosed: true}, clock.WaitUntil(ctx, recovery.Notice.Notice.RevealDeadline)
	}}
	if _, err := n.ProduceBlock(t.Context(), clock, v, Production{OnPublicAuction: publish, Offers: []consensus.Offer{offer}}); !errors.Is(err, outage) {
		t.Fatal(err)
	}
	return offer
}

func TestInstalledNoRevealMissingNoticeSignature(t *testing.T) {
	img := testgenesis.Approved(t)
	for _, phase := range []string{"pending", "installed"} {
		for _, damage := range []string{"missing", "changed"} {
			t.Run(phase+"/"+damage, func(t *testing.T) {
				t.Parallel()
				n := installed(t, t.TempDir(), img)
				dir := t.TempDir()
				v, s := validatorSigner(t, dir, 1), sequencerSigner(t, t.TempDir(), 2)
				defer func() { _ = n.Close(); _ = s.Close(); _ = v.Close() }()
				clock := testClock(n.Head().Time)
				offer := interruptFirstDelivery(t, n, nil, &clock, v, s)
				raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}})
				if err != nil {
					t.Fatal(err)
				}
				r, err := protocol.DecodeRecord(raw)
				if err != nil || r.Header.Kind != uint8(protocol.NoReveal) || r.Decision.DecisionWindowStart <= r.Selection.RevealDeadline {
					t.Fatal("wrong recovery Result", err)
				}
				if err := checkInstalledDecision(v, r); err != nil {
					t.Fatal("intact decision", err)
				}
				if phase == "pending" {
					if err := n.prepareRecord(raw, r.Open.PublicationPlan, n.Head().ExecutionRoot); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := n.Import(t.Context(), raw); err != nil {
						t.Fatal(err)
					}
					if err := n.CheckSigningHistory(v); err != nil {
						t.Fatal("intact history", err)
					}
				}
				head := n.Head()
				if err := v.Close(); err != nil {
					t.Fatal(err)
				}
				db, err := storage.OpenSignerJournal(dir)
				if err != nil {
					t.Fatal(err)
				}
				key := binary.BigEndian.AppendUint64([]byte{byte(protocol.NoticeSigning)}, 1)
				key = append(binary.BigEndian.AppendUint64(key, 1), 1)
				sig, err := db.Get(key)
				if err != nil {
					t.Fatal(err)
				}
				if damage == "missing" {
					err = db.Delete(key)
				} else {
					sig[0] ^= 1
					err = db.Put(key, sig)
				}
				if err := errors.Join(err, db.Close()); err != nil {
					t.Fatal(err)
				}
				v = validatorSigner(t, dir, 1)
				if phase == "pending" {
					err = checkInstalledDecision(v, r)
				} else {
					err = n.CheckSigningHistory(v)
				}
				if !errors.Is(err, storage.ErrConflictingSigningIntent) {
					t.Error("missed Notice conflict", err)
				}
				result, err := n.ProduceBlock(t.Context(), &clock, v, Production{})
				if !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || len(result) != 0 || n.Head() != head {
					t.Fatal("unsafe history recovery", err)
				}
			})
		}
	}
}
