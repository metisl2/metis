package consensus

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/state"
)

func TestDirectDecodeOrder(t *testing.T) {
	s := validatorSigner(t, t.TempDir(), 1)
	defer func() { _ = s.Close() }()
	clock := testClock(5)
	o := protocol.Open{Height: 1, Attempt: 1, OpenTime: 1, BidDeadline: 5}
	reserveTestOpen(t, s, &o)
	id, err := o.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	intake := bidIntake{auctionID: id, eligible: []uint64{1}, s: s, o: o, clock: &clock, seen: make(map[rolesigner.BidReceiptKey]bool), counts: make(map[uint64]uint64)}
	first := protocol.SignedBid{Bid: protocol.Bid{AuctionID: id, Amount: 4, SequencerIndex: 1}}
	second := first
	second.Signature = protocol.NativeSignature{1}
	firstReading, secondReading := make(chan struct{}), make(chan struct{})
	results := make(chan error, 2)
	go func() {
		results <- intake.receive("peer", func(complete func() uint64) (protocol.SignedBid, error) {
			complete()
			close(firstReading)
			<-secondReading
			return first, nil
		})
	}()
	<-firstReading
	go func() {
		results <- intake.receive("peer", func(complete func() uint64) (protocol.SignedBid, error) {
			complete()
			clock = 6
			close(secondReading)
			return second, nil
		})
	}()
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := intake.receive("peer", func(complete func() uint64) (protocol.SignedBid, error) {
		complete()
		return protocol.SignedBid{Bid: protocol.Bid{AuctionID: id, Amount: 5, SequencerIndex: 1}}, nil
	}); err == nil {
		t.Fatal("late bid entered closed intake")
	}
	entries, err := s.BidReceipts(o)
	if err != nil || len(entries) != 2 || rolesigner.ReceiptKey(entries[0]) != rolesigner.ReceiptKey(first) || rolesigner.ReceiptKey(entries[1]) != rolesigner.ReceiptKey(second) {
		t.Fatalf("receipt sequence: %v %v", entries, err)
	}
	if winners := freezeBids(t.Context(), protocol.Open{}, &state.BidState{MaxBondGwei: 1}, entries, func(protocol.SignedBid) bool { return true }); !winners.found || winners.comparisons != 0 || rolesigner.ReceiptKey(winners.winner) != rolesigner.ReceiptKey(first) {
		t.Fatal("later equal bid replaced first receipt")
	}
}

type retryReveal struct {
	DirectOffer
	clock   *testClock
	raw     []byte
	retryAt uint64
}

func (d retryReveal) Reveal(_ context.Context, delivery DirectDelivery) (*protocol.CircuitWindow, error) {
	read := func() ([]byte, error) { return d.raw, nil }
	if err := delivery.Receive(read); err != nil {
		return nil, err
	}
	*d.clock = testClock(d.retryAt)
	return nil, delivery.Receive(read)
}

func TestDirectRevealLostACK(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name             string
		firstAt, retryAt uint64
	}{
		{"within-window", 10, 11}, {"after-deadline", 10, 13}, {"late-retransmission", 13, 14}, {"rollback-after-late-receipt", 13, 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := validatorSigner(t, t.TempDir(), 1)
			defer func() { _ = s.Close() }()
			raw := []byte("selected input")
			wire, err := protocol.MarshalSSZ(&protocol.CandidateDelivery{OriginalInput: raw})
			if err != nil {
				t.Fatal(err)
			}
			r := protocol.Record{Open: protocol.Open{Height: 1}, Selection: protocol.Selection{SignedTime: 10, RevealDeadline: 12},
				Winner: protocol.SignedBid{Descriptor: protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, raw)}}
			clock := testClock(tc.firstAt)
			winner := Offer{Direct: retryReveal{clock: &clock, raw: wire, retryAt: tc.retryAt}}
			got, err := new(Auction).receiveDirect(t.Context(), &clock, s, &winner, &protocol.AuctionRecord{Record: r}, nil, 10)
			if err != nil || got.durable != (tc.firstAt <= 12) || got.at != tc.firstAt {
				t.Fatalf("first timely receipt lost: %+v, %v", got, err)
			}
			at, saved, err := s.ReceivedDelivery(1, 0)
			if !got.durable {
				if err != nil || saved != nil {
					t.Fatal("late duplicate produced timely judgment", err)
				}
				preparedAt, prepared, err := s.PreparedDelivery(r.Open.Height)
				if err != nil || preparedAt != tc.firstAt || !bytes.Equal(prepared, wire) {
					t.Fatal("first complete receipt lost", err)
				}
				return
			}
			if err != nil || at != tc.firstAt || !bytes.Equal(saved, wire) {
				t.Fatalf("durable receipt: %d, %x, %v", at, saved, err)
			}
		})
	}
}

type observedWindow struct {
	DirectOffer
	clock       *testClock
	end         uint64
	err         error
	interrupted bool
}

func (d observedWindow) Reveal(_ context.Context, delivery DirectDelivery) (*protocol.CircuitWindow, error) {
	if d.err != nil {
		return nil, d.err
	}
	if d.interrupted {
		if err := delivery.RecordExchange(nil, true); err != nil {
			return nil, err
		}
	}
	*d.clock = testClock(d.end)
	const second = uint64(time.Second)
	start := delivery.Record.Selection.SignedTime
	return &protocol.CircuitWindow{Gateway: []byte("gateway"), Winner: []byte("winner"), SentNanos: start * second, ReadyNanos: start * second, ClosedNanos: d.end * second, ElapsedNanos: (d.end - start) * second, Probes: 20}, nil
}

func TestDirectCircuitFailoverCannotAttestAbsence(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		interrupted bool
	}{
		{"continuous stream", false},
		{"reconnected stream", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := validatorSigner(t, t.TempDir(), 1)
			defer func() { _ = s.Close() }()
			clock := testClock(10)
			r := protocol.Record{Open: protocol.Open{Height: 1}, Selection: protocol.Selection{SignedTime: 10, RevealDeadline: 12}}
			d := observedWindow{clock: &clock, end: 13, interrupted: tc.interrupted}
			got, err := new(Auction).receiveDirect(t.Context(), &clock, s, &Offer{Direct: d}, &protocol.AuctionRecord{Record: r}, nil, 10)
			if (err != nil) != tc.interrupted || got.fullService == tc.interrupted {
				t.Fatalf("full service %v, interrupted %v, err %v", got.fullService, tc.interrupted, err)
			}
		})
	}
}

func TestInterruptedCircuitCannotCloseSameRound(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	s := validatorSigner(t, dir, 1)
	r := protocol.Record{Open: protocol.Open{Height: 1}, Selection: protocol.Selection{SignedTime: 10, RevealDeadline: 12}}
	clock := testClock(10)
	dropped := errors.New("circuit interrupted")
	d := observedWindow{clock: &clock, end: 13, err: dropped}
	receive := func() (deliveryReceipt, error) {
		return new(Auction).receiveDirect(t.Context(), &clock, s, &Offer{Direct: d}, &protocol.AuctionRecord{Record: r}, nil, 10)
	}
	if _, err := receive(); !errors.Is(err, dropped) {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = validatorSigner(t, dir, 1)
	defer func() { _ = s.Close() }()
	d.err = nil
	if _, err := receive(); err == nil {
		t.Fatal("reconnected stream established absence for interrupted window")
	}
	if _, raw, err := s.ReceivedDelivery(1, 0); err != nil || raw != nil {
		t.Fatal("unexpected judgment", err)
	}
}

func TestDeliveryTimingBoundaries(t *testing.T) {
	const second = uint64(time.Second)
	const halfSecond = second / 2
	valid := protocol.CircuitWindow{
		Gateway: []byte("gateway"), Winner: []byte("winner"), SentNanos: 10 * second,
		ReadyNanos: 10*second + halfSecond, ClosedNanos: 14 * second, ElapsedNanos: 2 * second,
		MaxGapNanos: halfSecond, Probes: 10,
	}
	for _, tc := range []struct {
		name   string
		change func(*protocol.CircuitWindow)
		want   bool
	}{
		{"exact notice lead and maximum gap", func(*protocol.CircuitWindow) {}, true},
		{"short notice lead", func(w *protocol.CircuitWindow) { w.ReadyNanos++ }, false},
		{"inclusive cutoff", func(w *protocol.CircuitWindow) { w.ClosedNanos-- }, false},
		{"before authorization", func(w *protocol.CircuitWindow) { w.SentNanos, w.ReadyNanos = 9*second, 10*second-1 }, false},
		{"elapsed too short despite wall time", func(w *protocol.CircuitWindow) { w.ElapsedNanos-- }, false},
		{"excessive gap", func(w *protocol.CircuitWindow) { w.MaxGapNanos++ }, false},
		{"rollback", func(w *protocol.CircuitWindow) { w.ClockRollback = true }, false},
		{"no completed probe", func(w *protocol.CircuitWindow) { w.Probes = 0 }, false},
		{"future close", func(w *protocol.CircuitWindow) { w.ClosedNanos += second }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			window := valid
			tc.change(&window)
			if got := coversDeliveryWindow(&window, 10, 11, 13, 14); got != tc.want {
				t.Fatalf("covered %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBidReceiptOrder(t *testing.T) {
	t.Parallel()

	bid := func(index, amount uint64) protocol.SignedBid {
		return protocol.SignedBid{Bid: protocol.Bid{SequencerIndex: index, Amount: amount}}
	}
	first, raise, lower, invalid := bid(1, 10), bid(1, 12), bid(1, 11), bid(1, 13)
	samePrice := raise
	samePrice.Bid.ExecutionHash[0] = 1
	tied, higher := bid(2, 12), bid(2, 14)
	var full []protocol.SignedBid
	for index := uint64(1); index <= protocol.MaxSequencers; index++ {
		full = append(full, bid(index, index))
	}
	descending := slices.Clone(full)
	slices.Reverse(descending)
	for _, tc := range []struct {
		name          string
		entries, want []protocol.SignedBid
	}{
		{"tie after revisions", []protocol.SignedBid{first, tied, raise, samePrice, raise, lower, invalid}, []protocol.SignedBid{raise, tied}},
		{"opposite same-price arrival", []protocol.SignedBid{samePrice, raise, tied}, []protocol.SignedBid{samePrice, tied}},
		{"price precedes index", []protocol.SignedBid{first, higher, raise}, []protocol.SignedBid{higher, raise}},
		{"all timely entities at capacity", full, descending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			laterFinished := make(chan struct{})
			result := freezeBids(t.Context(), protocol.Open{}, &state.BidState{MaxBondGwei: 1}, tc.entries, func(b protocol.SignedBid) bool {
				// In the first case force the earlier conflicting quote to complete last.
				if tc.name == "tie after revisions" {
					switch rolesigner.ReceiptKey(b) {
					case rolesigner.ReceiptKey(raise):
						<-laterFinished
					case rolesigner.ReceiptKey(samePrice):
						close(laterFinished)
					}
				}
				return rolesigner.ReceiptKey(b) != rolesigner.ReceiptKey(invalid)
			})
			if !result.found || result.comparisons != len(tc.want)-1 || rolesigner.ReceiptKey(result.winner) != rolesigner.ReceiptKey(tc.want[0]) {
				t.Fatalf("frozen winner %v, want %v", result, tc.want[0])
			}
		})
	}
}

type testClock uint64

func (c *testClock) Now() uint64 { return uint64(*c) }
func (c *testClock) WaitUntil(ctx context.Context, t uint64) error {
	*c = max(*c, testClock(t))
	return ctx.Err()
}
func validatorSigner(t *testing.T, dir string, b byte) *rolesigner.Signer {
	t.Helper()
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	s, err := testkeys.Open(dir, key, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCandidateByteLimit(t *testing.T) {
	var m state.Member
	m.Permission, m.ActiveGwei, m.BidBalanceGwei, m.Beneficiary[0] = true, 3, 2, 1
	r := Round{Native: &state.BidState{Members: map[uint64]state.Member{1: m}}}
	r.Native.MinBond, r.Native.MaxBid = 1, 2
	open := protocol.Open{MaxCandidateBytes: protocol.MaxCandidateBytes}
	id := common.Hash{1}
	bid := protocol.Bid{SequencerIndex: 1, Amount: 1, AuctionID: id}
	for _, size := range []int{protocol.MaxCandidateBytes, protocol.MaxCandidateBytes + 1} {
		txs := make([][]byte, 8)
		for i := range txs {
			txs[i] = make([]byte, protocol.MaxEncodedTxBytes)
		}
		txs[0] = txs[0][:protocol.MaxEncodedTxBytes-16-4*len(txs)+size-protocol.MaxCandidateBytes]
		raw, err := protocol.MarshalSSZ(&protocol.Input{BidGwei: 1, Transactions: txs})
		if err != nil || len(raw) != size {
			t.Fatalf("candidate length %d: %v", len(raw), err)
		}
		d := protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, raw)
		bid.Payload = protocol.PayloadCommitment(protocol.Hash(id), d, nil)
		if err := r.validateBid(&open, id, bid, d); (err == nil) != (size == protocol.MaxCandidateBytes) {
			t.Fatalf("candidate %d: %v", size, err)
		}
		if size == protocol.MaxCandidateBytes {
			raw[len(raw)-1]++
			if err := r.validateBid(&open, id, bid, protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, raw)); err == nil {
				t.Fatal("accepted stale commitment")
			}
		}
	}
}

func TestBidHandoffDrain(t *testing.T) {
	for _, tc := range []struct {
		name          string
		late, invalid bool
		count         int
		want          uint64
	}{
		{"on time", false, false, 2, 12}, {"last byte late", true, false, 1, 10}, {"decode failure", false, true, 1, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := validatorSigner(t, t.TempDir(), 1)
			defer func() { _ = s.Close() }()
			o := protocol.Open{Height: 1, Attempt: 1, OpenTime: 1, BidDeadline: 5}
			reserveTestOpen(t, s, &o)
			id, err := o.AuctionID()
			if err != nil {
				t.Fatal(err)
			}
			clock := testClock(o.BidDeadline)
			in := bidIntake{auctionID: id, eligible: []uint64{0}, s: s, o: o, clock: &clock, seen: make(map[rolesigner.BidReceiptKey]bool), counts: make(map[uint64]uint64)}
			bid := func(price uint64) protocol.SignedBid {
				return protocol.SignedBid{Bid: protocol.Bid{AuctionID: id, Amount: price}}
			}
			if err := in.receive("prior", func(complete func() uint64) (protocol.SignedBid, error) { complete(); return bid(10), nil }); err != nil {
				t.Fatal(err)
			}
			paused, resume, closed, drained := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			result := make(chan error, 1)
			go func() {
				result <- in.receive(tc.name, func(complete func() uint64) (protocol.SignedBid, error) {
					if !tc.late {
						complete()
					}
					close(paused)
					<-resume
					if tc.late {
						complete()
					}
					if tc.invalid {
						return protocol.SignedBid{}, errors.New("invalid frame")
					}
					return bid(12), nil
				})
			}()
			<-paused
			clock++
			go func() { in.close(func() { close(closed) }); close(drained) }()
			<-closed
			if err := in.receive("closed", func(func() uint64) (protocol.SignedBid, error) { t.Fatal("read after closure"); return bid(14), nil }); err == nil {
				t.Fatal("late registration")
			}
			select {
			case <-drained:
				t.Fatal("returned before handoff")
			default:
			}
			close(resume)
			<-drained
			if err := <-result; (err != nil) != (tc.invalid || tc.late) {
				t.Fatal(err)
			}
			saved, err := s.BidReceipts(o)
			if err != nil || len(saved) != tc.count {
				t.Fatal("receipts", len(saved), err)
			}
			winner := freezeBids(t.Context(), o, &state.BidState{MaxBondGwei: 1}, saved, func(protocol.SignedBid) bool { return true }).winner
			provider, err := s.BidProvider(o, winner)
			if err != nil || winner.Bid.Amount != tc.want || tc.want == 12 && provider != tc.name || tc.want == 10 && provider != "prior" {
				t.Fatal("winner", winner.Bid.Amount, provider, err)
			}
		})
	}
}
func reserveTestOpen(t *testing.T, s *rolesigner.Signer, o *protocol.Open) {
	t.Helper()
	o.ProtocolProfile = testkeys.Profile
	if _, err := s.SignOpen(t.Context(), o, nil); err != nil {
		t.Fatal(err)
	}
}
