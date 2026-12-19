package consensus

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

func TestBidCheckDispatch(t *testing.T) {
	var entries []protocol.SignedBid
	for _, index := range []uint64{0, 0, 0, 0, 64, 257, 64, 2} {
		entries = append(entries, protocol.SignedBid{Bid: protocol.Bid{SequencerIndex: index}})
	}
	if got := slices.Collect(bidChecks(entries)); !slices.Equal(got, []int{0, 4, 5, 7, 1, 6, 2, 3}) {
		t.Fatal("unfair verification order", got)
	}
}

func TestBidIntakeBindingAndRestart(t *testing.T) {
	dir := t.TempDir()
	s := validatorSigner(t, dir, 1)
	defer func() { _ = s.Close() }()
	o := protocol.Open{Height: 1, Attempt: 1, OpenTime: 2, BidDeadline: 4}
	reserveTestOpen(t, s, &o)
	id, err := o.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	clock := testClock(4)
	in := bidIntake{auctionID: id, eligible: []uint64{0, 64}, s: s, o: o, clock: &clock, seen: make(map[rolesigner.BidReceiptKey]bool), counts: make(map[uint64]uint64)}
	submit := func(peer string, b protocol.SignedBid) error {
		return in.receive(peer, func(complete func() uint64) (protocol.SignedBid, error) { complete(); return b, nil })
	}
	bid := protocol.SignedBid{Bid: protocol.Bid{AuctionID: id, Amount: 12}}
	for _, other := range []protocol.Open{
		{Height: 1, Attempt: 2, OpenTime: 2, BidDeadline: 4},
		{Height: 1, Attempt: 1, OpenTime: 2, BidDeadline: 4, Parent: protocol.Head{BlockID: common.Hash{1}}},
		{Height: 1, Attempt: 1, OpenTime: 2, BidDeadline: 4, NetworkInstanceID: common.Hash{1}},
	} {
		wrong := bid
		wrong.Bid.AuctionID, err = other.AuctionID()
		if err != nil || submit("peer", wrong) == nil {
			t.Fatal("accepted stale auction", err)
		}
	}
	wrong := bid
	wrong.Bid.SequencerIndex = 1
	if submit("peer", wrong) == nil {
		t.Fatal("accepted ineligible member")
	}
	if err = submit("updated", bid); err != nil {
		t.Fatal(err)
	}
	if err = submit("duplicate", bid); err != nil {
		t.Fatal(err)
	}
	initial := bid
	initial.Bid.Amount = 10
	if err = submit("initial", initial); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = validatorSigner(t, dir, 1)
	replayed, err := s.BidReceipts(o)
	if err != nil || len(replayed) != 2 || replayed[0].Bid != bid.Bid || replayed[1].Bid != initial.Bid {
		t.Fatal("wrong restored intake", err)
	}
	result := freezeBids(t.Context(), o, &state.BidState{MaxBondGwei: 1}, replayed, func(protocol.SignedBid) bool { return true })
	provider, err := s.BidProvider(o, result.winner)
	if err != nil || provider != "updated" {
		t.Fatal("winning provider lost after restart", provider, err)
	}
}

func TestSelectionAndCloseAreExclusive(t *testing.T) {
	for _, closeFirst := range []bool{true, false} {
		s := validatorSigner(t, t.TempDir(), 1)
		o := protocol.Open{Height: 1, Attempt: 1, SelectionDeadline: 7, ProtocolVersion: testkeys.Version}
		o.ValidatorKeyID = s.Key().ID(protocol.NetworkInstanceID{})
		if _, err := s.SignOpen(t.Context(), &o, nil); err != nil {
			t.Fatal(err)
		}
		for _, pending := range []bool{true, false} {
			if err := s.SetBidIntakePending(o, pending); err != nil {
				t.Fatal(err)
			}
		}
		id, err := o.AuctionID()
		if err != nil {
			t.Fatal(err)
		}
		r := protocol.Record{Open: o}
		r.Winner.Bid.AuctionID = id
		r.Selection, err = selection(&o, &r.Winner.Bid, 7)
		if err != nil {
			t.Fatal(err)
		}
		materials, err := protocol.MarshalSSZ(&rolesigner.SelectionMaterials{Record: r})
		if err != nil {
			t.Fatal(err)
		}
		clock := testClock(7)
		sign := func() error {
			_, _, err := s.SignSelection(t.Context(), &o, &r.Selection, materials, &clock)
			return err
		}
		if closeFirst {
			if !errors.Is(s.CloseAttempt(1, 1), rolesigner.ErrAttemptClosed) || sign() == nil {
				t.Fatal("issued selection after closure")
			}
		} else {
			if err := sign(); err != nil {
				t.Fatal(err)
			}
			if err := s.CloseAttempt(1, 1); err == nil || errors.Is(err, rolesigner.ErrAttemptClosed) {
				t.Fatal("advanced a signed attempt", err)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Independent capacity run. The injected receipt clock exercises all 256
// journal slots even on disks that cannot sync that many batches in two seconds.
// It does not measure whether a live auction can admit this load.
func TestBidUpdateCapacity(t *testing.T) {
	if os.Getenv("METIS_BID_PRESSURE") != "1" {
		t.Skip("set METIS_BID_PRESSURE=1 for the full synchronous journal run")
	}
	dir := t.TempDir()
	s := validatorSigner(t, dir, 1)
	defer func() { _ = s.Close() }()
	o := protocol.Open{Height: 1, Attempt: 1, OpenTime: 1, BidDeadline: 3, SelectionDeadline: 4, ProtocolVersion: testkeys.Version, MaxCandidateBytes: protocol.MaxCandidateBytes}
	reserveTestOpen(t, s, &o)
	id, err := o.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	clock := testClock(3)
	p := &state.BidState{MinBond: 1, MaxBid: 300, MaxBondGwei: 10, Members: map[uint64]state.Member{}}
	keys := make(map[uint64]protocol.SigningKey)
	in := bidIntake{auctionID: id, s: s, o: o, clock: &clock, seen: make(map[rolesigner.BidReceiptKey]bool), counts: make(map[uint64]uint64)}
	begin := time.Now()
	for i := range 64 {
		index := uint64(i)
		if i == 63 {
			index = 64
		}
		in.eligible = append(in.eligible, index)
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(i + 2)}, 32))
		if err != nil {
			t.Fatal(err)
		}
		k := testkeys.Key{Private: key}
		keys[index] = k.PublicKey()
		p.Members[index] = state.Member{Permission: true, ActiveGwei: 10, Key: keys[index].Record(protocol.NetworkInstanceID(o.NetworkInstanceID)), BidBalanceGwei: 300}
		const firstRejectedAmountGwei = 5
		for amount := uint64(1); amount <= firstRejectedAmountGwei; amount++ {
			input, err := protocol.MarshalSSZ(&protocol.Input{BidGwei: amount})
			if err != nil {
				t.Fatal(err)
			}
			d := protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, input)
			bid := protocol.SignedBid{Descriptor: d, Bid: protocol.Bid{AuctionID: id, SequencerIndex: index, SequencerKeyID: p.Members[index].Key.KeyID, Amount: amount, Payload: protocol.PayloadCommitment(protocol.Hash(id), d, nil)}}
			digest, err := protocol.SigningDigest(protocol.BidSigning, &bid.Bid)
			if err != nil {
				t.Fatal(err)
			}
			bid.Signature, err = testkeys.Sign(digest[:], key)
			if err != nil {
				t.Fatal(err)
			}
			send := func(peer string) error {
				return in.receive(peer, func(complete func() uint64) (protocol.SignedBid, error) { complete(); return bid, nil })
			}
			if amount == firstRejectedAmountGwei {
				if !errors.Is(send("peer"), rolesigner.ErrProposalLimit) {
					t.Fatal("member exceeded budget", index)
				}
			} else if err := errors.Join(send("peer"), send("retransmission")); err != nil {
				t.Fatal(index, amount, err)
			}
		}
	}
	durable := time.Now()
	if len(in.entries) != 256 {
		t.Fatal(len(in.entries))
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = validatorSigner(t, dir, 1)
	bids, err := s.BidReceipts(o)
	if err != nil || len(bids) != 256 {
		t.Fatal("restart lost receipts", len(bids), err)
	}
	round := Round{Native: p}
	policy := protocol.SignaturePolicyFor(o.ProtocolVersion)
	var checks, valid atomic.Uint64
	verification := time.Now()
	result := freezeBids(context.Background(), o, p, bids, func(e protocol.SignedBid) bool {
		checks.Add(1)
		if round.validateBid(&o, id, e.Bid, e.Descriptor) != nil || protocol.VerifySignature(policy, protocol.BidSigning, &e.Bid, e.Signature, keys[e.Bid.SequencerIndex]) != nil {
			return false
		}
		valid.Add(1)
		return true
	})
	if checks.Load() != 256 || valid.Load() != 256 || result.comparisons != 63 || result.scoreCount != 64 || result.amountCount != 64 || result.winner.Bid.Amount != 4 {
		t.Fatal("incomplete check set", checks.Load(), valid.Load(), result.comparisons, result.scoreCount, result.amountCount)
	}
	size, err := storage.DatabaseFileBytes(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("signed and persisted %d originals in %s, verified in %s, journal %d bytes", len(bids), durable.Sub(begin), time.Since(verification), size)
}

// Force a journal encoding failure after a complete first response by injecting
// an oversized provider at the storage boundary. Cancel at the same time to
// verify that an interrupted wait cannot conceal a failed persistence barrier.
type failedUpdateJournal struct {
	DirectOffer
	cancel context.CancelFunc
}

func (d failedUpdateJournal) ListenBidUpdates(context.Context, protocol.Open, BidReceiver) func() {
	return func() {}
}

func (d failedUpdateJournal) Bid(_ context.Context, o protocol.Open, _ protocol.NativeSignature, receive BidReceiver) error {
	id, err := o.AuctionID()
	if err != nil {
		return err
	}
	send := func(peer string, amount uint64) error {
		return receive(peer, func(complete func() uint64) (protocol.SignedBid, error) {
			complete()
			return protocol.SignedBid{Bid: protocol.Bid{AuctionID: id, Amount: amount}}, nil
		})
	}
	if err = send("first", 10); err != nil {
		return err
	}
	err = send(string(make([]byte, 65)), 12)
	d.cancel()
	return err
}

type cancelWaitClock struct{ testClock }

func (c *cancelWaitClock) WaitUntil(ctx context.Context, _ uint64) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestAuctionDeadlineRecovery(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := validatorSigner(t, t.TempDir(), 1)
	defer func() { _ = s.Close() }()
	o := protocol.Open{Height: 1, Attempt: 1, OpenTime: 1, BidDeadline: 3, SelectionDeadline: 4}
	reserveTestOpen(t, s, &o)
	clock := cancelWaitClock{testClock(o.BidDeadline)}
	n := Auction{Native: &state.BidState{Registered: []uint64{0}, Members: map[uint64]state.Member{0: {Permission: true}}}}
	r := protocol.AuctionRecord{Open: o}
	entries, err := n.collectAttempt(ctx, &clock, s, []Offer{{Direct: failedUpdateJournal{cancel: cancel}}}, &r, nil)
	if len(entries) != 0 || !errors.Is(err, context.Canceled) || !errors.Is(err, rolesigner.ErrAttemptClosed) {
		t.Fatalf("failed intake returned %d entries and %v", len(entries), err)
	}
	saved, err := s.BidReceipts(o)
	if err != nil || len(saved) != 1 || saved[0].Bid.Amount != 10 {
		t.Fatal("incorrect journal prefix", len(saved), err)
	}
	attempt, err := s.ActiveAttempt(o.Height, 1)
	if err != nil || attempt != 2 {
		t.Fatal("reused unsigned attempt despite missing receipt", attempt, err)
	}
}
