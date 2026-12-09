package consensus

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
)

// Keep the exact signed packet identity for receipt deduplication.
type bidReceiptKey struct {
	bid        protocol.Bid
	descriptor protocol.ObjectDescriptor
	signature  string
}

func receiptKey(b protocol.SignedBid) bidReceiptKey {
	return bidReceiptKey{b.Bid, b.Descriptor, string(b.Signature)}
}

func (n *Auction) collectBids(ctx context.Context, clock Clock, s *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord, services map[bidReceiptKey]*Offer) ([]protocol.SignedBid, error) {
	o := r.Open
	entries, err := s.BidReceipts(o)
	if err != nil {
		return nil, err
	}
	seen := make(map[bidReceiptKey]struct{}, len(entries))
	for _, entry := range entries {
		seen[receiptKey(entry)] = struct{}{}
	}
	exhausted := make(map[uint64]bool)
	for _, offer := range offers {
		if clock.Now() > o.BidDeadline {
			break
		}
		entry, ok, err := n.collectProposal(ctx, clock, s, offer, r, exhausted)
		if err != nil {
			return nil, err
		}
		at := clock.Now()
		if !ok || at < o.OpenTime || at > o.BidDeadline {
			continue
		}
		if _, known := services[receiptKey(entry)]; !known {
			services[receiptKey(entry)] = &offer
		}
		if _, duplicate := seen[receiptKey(entry)]; duplicate {
			continue
		}
		seen[receiptKey(entry)] = struct{}{}
		if err := s.StoreBidReceipt(o.Height, o.Attempt, uint64(len(entries)), at, entry); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// A bidder's source or execution failure leaves other members eligible.
func (n *Auction) collectProposal(ctx context.Context, clock Clock, s *rolesigner.Signer, offer Offer, r *protocol.AuctionRecord, exhausted map[uint64]bool) (protocol.SignedBid, bool, error) {
	if _, known := n.Native.Members[offer.Index]; !known || exhausted[offer.Index] {
		return protocol.SignedBid{}, false, nil
	}
	allowed, err := s.ReserveProposal(r.Open, offer.Index)
	if err != nil {
		return protocol.SignedBid{}, false, err
	}
	if !allowed {
		exhausted[offer.Index] = true
		return protocol.SignedBid{}, false, nil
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
	member, ok := n.Native.Members[offer.Index]
	if !ok || offer.Signer == nil || offer.Signer.Key().Record(protocol.NetworkInstanceID(r.Open.Instance)) != member.Key {
		return protocol.SignedBid{}, false, errors.New("wrong sequencer signer")
	}
	eligible := member.JailUntil <= r.Open.OpenTime && n.Native.ValidateBid(offer.Index, offer.Input.BidGwei) == nil
	if !eligible {
		return protocol.SignedBid{}, false, nil
	}
	trial := protocol.AuctionRecord{Open: r.Open, OpenSignature: r.OpenSignature}
	if err := n.SignBid(ctx, clock, offer.Signer, &trial, offer.Index, offer.Input, offer.KeyRevealWitnesses...); err != nil {
		return protocol.SignedBid{}, false, err
	}
	return trial.Winner, true, nil
}
func freezeBids(entries []protocol.SignedBid, validate func(protocol.SignedBid) bool) []protocol.SignedBid {
	valid := make([]bool, len(entries))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(2, len(entries)) {
		workers.Go(func() {
			for i := range jobs {
				valid[i] = validate(entries[i])
			}
		})
	}
	for i := range entries {
		jobs <- i
	}
	close(jobs)
	workers.Wait()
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
	ordered := make([]protocol.SignedBid, 0, len(highest))
	for _, entry := range highest {
		ordered = append(ordered, entry)
	}
	sort.Slice(ordered, func(i, j int) bool { return Better(ordered[i], ordered[j]) })
	return ordered
}
