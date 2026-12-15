package consensus

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"sync"

	"github.com/holiman/uint256"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/state"
)

// ErrBidIntakeUnresolved stops production when an incomplete intake could
// not be durably closed. The pending journal blocks reuse after restart.
var ErrBidIntakeUnresolved = errors.New("cannot confirm closure of incomplete bid intake")

func (n *Auction) collectAttempt(ctx context.Context, clock Clock, s *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord, services map[rolesigner.BidReceiptKey]*Offer) ([]protocol.SignedBid, error) {
	o := r.Open
	var entries []protocol.SignedBid
	err := s.SetBidIntakePending(o, true)
	if err == nil {
		if len(offers) > 0 && offers[0].Direct != nil {
			entries, err = n.collectDirect(ctx, clock, s, offers, r)
		} else {
			entries, err = n.collectBids(ctx, clock, s, offers, r, services)
		}
	}
	if err == nil {
		err = s.SetBidIntakePending(o, false)
	}
	if err != nil {
		return nil, closeIncompleteAttempt(s, o.Height, o.Attempt, err)
	}
	return entries, nil
}

func closeIncompleteAttempt(s *rolesigner.Signer, height, attempt uint64, cause error) error {
	closed := s.CloseAttempt(height, attempt)
	if !errors.Is(closed, rolesigner.ErrAttemptClosed) {
		return errors.Join(ErrBidIntakeUnresolved, cause, closed)
	}
	return errors.Join(cause, closed)
}

// Only the authenticated parent can establish eligibility for a restored Open.
func restoreBids(s *rolesigner.Signer, o protocol.Open, active []uint64) ([]protocol.SignedBid, error) {
	entries, err := s.BidReceipts(o)
	if err == nil {
		for _, e := range entries {
			if _, ok := slices.BinarySearch(active, e.Bid.SequencerIndex); !ok {
				err = fmt.Errorf("ineligible member %d in bid journal", e.Bid.SequencerIndex)
				break
			}
		}
	}
	if err != nil {
		id, _ := o.AuctionID()
		return nil, fmt.Errorf("restore bids at height %d attempt %d auction %x: %w", o.Height, o.Attempt, id, err)
	}
	return entries, nil
}

func (n *Auction) collectBids(ctx context.Context, clock Clock, s *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord, services map[rolesigner.BidReceiptKey]*Offer) ([]protocol.SignedBid, error) {
	o := r.Open
	entries, err := restoreBids(s, o, n.Native.ActiveSequencerIndices(o.OpenTime))
	if err != nil {
		return nil, err
	}
	seen := make(map[rolesigner.BidReceiptKey]struct{}, len(entries))
	for _, entry := range entries {
		seen[rolesigner.ReceiptKey(entry)] = struct{}{}
	}
	id, err := o.AuctionID()
	if err != nil {
		return nil, err
	}
	exhausted := make(map[uint64]bool)
	for _, offer := range offers {
		if clock.Now() > o.BidDeadline {
			break
		}
		entry, ok, err := n.collectProposal(ctx, clock, offer, r, exhausted)
		if err != nil {
			return nil, err
		}
		at := clock.Now()
		if !ok || entry.Bid.AuctionID != id || at < o.OpenTime || at > o.BidDeadline {
			continue
		}
		if _, known := services[rolesigner.ReceiptKey(entry)]; !known {
			services[rolesigner.ReceiptKey(entry)] = &offer
		}
		if _, duplicate := seen[rolesigner.ReceiptKey(entry)]; duplicate {
			continue
		}
		seen[rolesigner.ReceiptKey(entry)] = struct{}{}
		if err := s.RecordBid(o, uint64(len(entries)), at, entry, ""); err != nil {
			if errors.Is(err, rolesigner.ErrProposalLimit) {
				exhausted[offer.Index] = true
				continue
			}
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// A bidder's source or execution failure leaves other members eligible.
func (n *Auction) collectProposal(ctx context.Context, clock Clock, offer Offer, r *protocol.AuctionRecord, exhausted map[uint64]bool) (protocol.SignedBid, bool, error) {
	if _, err := n.Native.SequencerBeneficiary(offer.Index, r.Open.OpenTime); err != nil || exhausted[offer.Index] {
		return protocol.SignedBid{}, false, ctx.Err()
	}
	entry, ok, err := n.proposal(ctx, clock, offer, r)
	if err != nil {
		telemetry.Log(ctx, slog.LevelWarn, "incomplete bid", "height", r.Open.Height, "attempt", r.Open.Attempt, "result", telemetry.Result(err))
		return protocol.SignedBid{}, false, ctx.Err()
	}
	return entry, ok, ctx.Err()
}

func (n *Auction) proposal(ctx context.Context, clock Clock, offer Offer, r *protocol.AuctionRecord) (protocol.SignedBid, bool, error) {
	if offer.Submit != nil {
		entry, err := offer.Submit(ctx, r.Open, r.OpenSignature)
		return entry, entry.Bid.SequencerIndex == offer.Index, err
	}
	eligible := n.Native.Members[offer.Index].JailUntil <= r.Open.OpenTime && n.Native.ValidateBid(offer.Index, offer.Input.BidGwei) == nil
	if !eligible {
		return protocol.SignedBid{}, false, nil
	}
	trial := protocol.AuctionRecord{Open: r.Open, OpenSignature: r.OpenSignature}
	if err := n.SignBid(ctx, clock, offer.Signer, &trial, offer.Index, offer.Input, offer.KeyRevealWitnesses...); err != nil {
		return protocol.SignedBid{}, false, err
	}
	return trial.Winner, true, nil
}

// The validated price and span are at most 64 bits each. The boost is at
// most 2000 bps, so even the largest product fits in 142 bits.
func weightedScore(parent *state.BidState, b protocol.Bid) uint256.Int {
	var base, extra uint256.Int
	base.SetUint64(parent.MaxBondGwei - parent.MinBond)
	base.Mul(&base, uint256.NewInt(basisPoints))
	extra.SetUint64(min(parent.Members[b.SequencerIndex].ActiveGwei, parent.MaxBondGwei) - parent.MinBond)
	extra.Mul(&extra, uint256.NewInt(parent.MaxBondBoostBPS))
	base.Add(&base, &extra)
	base.Mul(&base, uint256.NewInt(b.Amount))
	return base
}

type frozenBids struct {
	winner                               protocol.SignedBid
	found                                bool
	comparisons, scoreCount, amountCount int
}

// Every member gets its first check before anyone gets a second. Preserve
// local receipt order within each member, including when resuming a journal.
func bidChecks(entries []protocol.SignedBid) iter.Seq[int] {
	return func(yield func(int) bool) {
		queues := make(map[uint64][]int)
		var pending []uint64
		for i, e := range entries {
			member := e.Bid.SequencerIndex
			if queues[member] == nil {
				pending = append(pending, member)
			}
			queues[member] = append(queues[member], i)
		}
		for len(pending) > 0 {
			next := pending[:0]
			for _, member := range pending {
				q := queues[member]
				if !yield(q[0]) {
					return
				}
				if len(q) > 1 {
					queues[member] = q[1:]
					next = append(next, member)
				}
			}
			pending = next
		}
	}
}

const maxBidVerificationWorkers = 8

func freezeBids(ctx context.Context, o protocol.Open, parent *state.BidState, entries []protocol.SignedBid, validate func(protocol.SignedBid) bool) frozenBids {
	_, verified := telemetry.Start(ctx, "auction", "bid_verify")
	valid := make([]bool, len(entries))
	jobs := make(chan int)
	var workers sync.WaitGroup
	count := min(maxBidVerificationWorkers, len(entries))
	for range count {
		workers.Go(func() {
			for i := range jobs {
				valid[i] = validate(entries[i])
			}
		})
	}
	for i := range bidChecks(entries) {
		jobs <- i
	}
	close(jobs)
	workers.Wait()
	verified("ok")
	_, frozen := telemetry.Start(ctx, "auction", "freeze")
	highest := make(map[uint64]protocol.SignedBid)
	for i, entry := range entries {
		if !valid[i] {
			continue
		}
		prior, ok := highest[entry.Bid.SequencerIndex]
		if !ok || entry.Bid.Amount > prior.Bid.Amount {
			highest[entry.Bid.SequencerIndex] = entry
		}
	}
	var result frozenBids
	var best uint256.Int
	for i, entry := range highest {
		score := weightedScore(parent, entry.Bid)
		if result.found {
			result.comparisons++
		}
		cmp := score.Cmp(&best)
		if !result.found || cmp > 0 {
			result.winner, result.found, best = entry, true, score
			result.scoreCount, result.amountCount = 1, 1
			continue
		}
		if cmp < 0 {
			continue
		}
		result.scoreCount++
		prior := result.winner.Bid
		if entry.Bid.Amount > prior.Amount {
			result.winner = entry
			result.amountCount = 1
			continue
		}
		if entry.Bid.Amount == prior.Amount {
			result.amountCount++
			j := prior.SequencerIndex
			if winsTie(i, j, tieScore(o.Parent.BlockID, o.Height, i), tieScore(o.Parent.BlockID, o.Height, j)) {
				result.winner = entry
			}
		}
	}
	frozen("ok")
	if metrics := telemetry.From(ctx); metrics != nil {
		metrics.BidWork.WithLabelValues("admitted").Set(float64(len(entries)))
		metrics.BidWork.WithLabelValues("workers").Set(float64(count))
		metrics.BidWork.WithLabelValues("frozen").Set(float64(len(highest)))
		metrics.BidWork.WithLabelValues("comparisons").Set(float64(result.comparisons))
		telemetry.Log(ctx, slog.LevelInfo, "bid set frozen", "height", o.Height, "attempt", o.Attempt, "admitted", len(entries), "workers", count, "frozen", len(highest), "comparisons", result.comparisons)
	}
	return result
}
