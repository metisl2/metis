package consensus

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
)

// Each Direct bidder owns one bounded worker. Linearize complete receptions before
// signature validation; join all workers before freezing the receipt set.
func collectDirect(ctx context.Context, clock Clock, s *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord) ([]protocol.SignedBid, error) {
	o := r.Open
	entries, err := s.BidReceipts(o)
	if err != nil {
		return nil, err
	}
	seen := make(map[bidReceiptKey]bool, len(entries))
	for _, e := range entries {
		seen[receiptKey(e)] = true
	}
	intake := bidIntake{metrics: telemetry.From(ctx), clock: clock, s: s, o: o, seen: seen, entries: entries, tail: make(chan struct{})}
	close(intake.tail)
	var workers sync.WaitGroup
	for _, offer := range offers {
		if offer.Direct == nil {
			return nil, errors.New("mixed direct and local auction services")
		}
	}
	for _, offer := range offers {
		workers.Go(func() {
			// A lost connection is a missing response; a journal failure invalidates the intake.
			err := offer.Direct.Bid(ctx, o, r.OpenSignature, func(read func() (protocol.SignedBid, error)) error {
				return intake.receive(offer.Index, read)
			})
			if err != nil {
				telemetry.Log(ctx, slog.LevelWarn, "incomplete remote bid", "height", o.Height, "attempt", o.Attempt, "result", telemetry.Result(err))
			}
		})
	}
	workers.Wait()
	if intake.storageErr != nil {
		return nil, intake.storageErr
	}
	return intake.entries, ctx.Err()
}

type PoolBidPrices struct {
	EmptyGwei, FundedGwei uint64
}

func (n *Auction) BuildPoolBid(ctx context.Context, clock Clock, s *rolesigner.Signer, p TransactionSource, o protocol.Open, sig protocol.NativeSignature, index uint64, prices PoolBidPrices) (protocol.SignedBid, error) {
	var zero protocol.SignedBid
	if n.Halted {
		return zero, ErrSafetyHalt
	}
	if err := n.CheckSigningHistory(s); err != nil {
		return zero, err
	}
	m, ok := n.Native.Members[index]
	if !ok || m.Key != s.Key().Record(protocol.NetworkInstanceID(o.Instance)) {
		return zero, errors.New("wrong sequencer key")
	}
	if err := verifyRoundSignature(n.Round, protocol.OpenSigning, &o, sig, n.Native.ValidatorKey); err != nil {
		return zero, err
	}
	r := protocol.AuctionRecord{Open: o, OpenSignature: sig}
	// Resume the durable quote even if the transaction pool was lost.
	var highest uint64
	found := false
	for quote, err := range s.BidIntentQuotes(o.Height, o.Attempt) {
		if err != nil {
			return zero, err
		}
		highest, found = max(highest, quote), true
	}
	if found {
		return n.poolBid(ctx, clock, s, &r, index, protocol.Input{BidGwei: highest})
	}
	return n.buildFreshPoolBid(ctx, clock, s, p, &r, index, prices)
}

func (n *Auction) poolBid(ctx context.Context, clock Clock, s *rolesigner.Signer, r *protocol.AuctionRecord, index uint64, input protocol.Input, witnesses ...protocol.KeyRevealSidecar) (protocol.SignedBid, error) {
	if err := n.SignBid(ctx, clock, s, r, index, input, witnesses...); err != nil {
		return protocol.SignedBid{}, err
	}
	return r.Winner, nil
}
func (n *Auction) buildFreshPoolBid(ctx context.Context, clock Clock, s *rolesigner.Signer, p TransactionSource, r *protocol.AuctionRecord, index uint64, prices PoolBidPrices) (protocol.SignedBid, error) {
	var zero protocol.SignedBid
	o := r.Open
	if err := n.ValidateOpen(o); err != nil {
		return zero, err
	}
	h, err := execution.NormalHeader(n.Chain.Config(), n.Chain.CurrentHeader(), protocol.ConsensusHeight(n.Head.H), n.Head.BlockID, o.ExecutionTime, common.Hash{}, s.Address())
	if err != nil {
		return zero, err
	}
	reveals, witnesses, revealBytes, err := fitKeyReveals(n.KeyReveals, o.MaxCandidateBytes)
	if err != nil {
		return zero, err
	}
	txs, err := p.Select(o.Parent, h, o.MaxCandidateBytes-revealBytes)
	if err != nil {
		return zero, err
	}
	for clock.Now() <= o.BidDeadline {
		amount := prices.EmptyGwei
		if len(txs) > 0 {
			amount = prices.FundedGwei
		}
		bid, err := n.poolBid(ctx, clock, s, r, index, protocol.Input{Coinbase: s.Address(), BidGwei: amount, Transactions: txs, KeyReveals: reveals}, witnesses...)
		if err == nil {
			return bid, nil
		}
		var invalid *execution.TransactionError
		if !errors.As(err, &invalid) {
			return zero, err
		}
		// Transactions from each account are contiguous in the pool selection.
		// Skip this invalid nonce and its successors while preserving other senders.
		if invalid.Index < 0 || invalid.Index >= len(txs) {
			return zero, err
		}
		txs, err = skipAccountSuffix(types.LatestSigner(n.Chain.Config()), txs, invalid.Index)
		if err != nil {
			return zero, err
		}
	}
	return zero, errors.New("bid build deadline passed")
}
func fitKeyReveals(witnesses []protocol.KeyRevealSidecar, maxBytes uint64) ([]protocol.KeyRevealCommitment, []protocol.KeyRevealSidecar, uint64, error) {
	fixedBytes, err := protocol.SizeSSZ(&protocol.Input{})
	if err != nil {
		return nil, nil, 0, err
	}
	var revealBytes uint64
	var count int
	for range witnesses {
		next := revealBytes + protocol.KeyRevealCommitmentBytes
		if uint64(fixedBytes)+next > maxBytes { // #nosec G115 -- SizeSSZ succeeded.
			break
		}
		count++
		revealBytes = next
	}
	selected := slices.Clone(witnesses[:count])
	slices.SortFunc(selected, func(a, b protocol.KeyRevealSidecar) int {
		return protocol.CompareKeyRevealCommitments(a.Reveal, b.Reveal)
	})
	reveals := make([]protocol.KeyRevealCommitment, len(selected))
	for i, witness := range selected {
		reveals[i] = witness.Reveal
	}
	return reveals, selected, revealBytes, nil
}
func envelopeSender(signer types.Signer, raw []byte) (common.Address, error) {
	var tx types.Transaction
	if err := tx.UnmarshalBinary(raw); err != nil {
		return common.Address{}, err
	}
	return types.Sender(signer, &tx)
}

func (n *Auction) SelectedInput(s *rolesigner.Signer, r *protocol.AuctionRecord, plan []byte, index uint64) ([]byte, error) {
	if n.Halted {
		return nil, ErrSafetyHalt
	}
	verified, err := n.PublicPlan(r.Open.PublicationPlan)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(verified, plan) {
		return nil, errors.New("selected plan differs from verified source")
	}
	if r.Winner.Bid.SequencerIndex != index {
		return nil, errors.New("not the selected sequencer")
	}
	if err := n.authenticateDelivery(r); err != nil {
		return nil, err
	}
	bid, raw, err := s.Intent(r.Open.Height, protocol.BidSigning, r.Open.Attempt, r.Winner.Bid.Amount)
	if err != nil {
		return nil, err
	}
	expected, err := protocol.MarshalSSZ(&r.Winner.Bid)
	if err != nil || !bytes.Equal(bid, expected) {
		return nil, errors.New("selection differs from durable bid")
	}
	if err = n.AcceptWindow(s, r); err != nil {
		return nil, err
	}
	return raw, nil
}

type bidIntake struct {
	metrics    *telemetry.Node
	mu         sync.Mutex
	tail       chan struct{}
	clock      Clock
	s          *rolesigner.Signer
	o          protocol.Open
	seen       map[bidReceiptKey]bool
	entries    []protocol.SignedBid
	storageErr error
}

func (in *bidIntake) receive(index uint64, read func() (protocol.SignedBid, error)) error {
	in.mu.Lock()
	at := in.clock.Now()
	before := in.tail
	done := make(chan struct{})
	in.tail = done
	in.mu.Unlock()
	e, err := read()
	<-before
	defer close(done)
	if err != nil {
		return err
	}
	if in.storageErr != nil {
		return in.storageErr
	}
	if e.Bid.SequencerIndex != index {
		return errors.New("unexpected bidder")
	}
	if in.seen[receiptKey(e)] {
		return nil
	}
	if at < in.o.OpenTime || at > in.o.BidDeadline {
		if in.metrics != nil && at > in.o.BidDeadline {
			in.metrics.Deadlines.WithLabelValues("bid").Inc()
		}
		return errors.New("bid outside intake window")
	}
	allowed, err := in.s.ReserveProposal(in.o, index)
	if err != nil {
		in.storageErr = err
		return err
	}
	if !allowed {
		return errors.New("bid work limit")
	}
	if err = in.s.StoreBidReceipt(in.o.Height, in.o.Attempt, uint64(len(in.entries)), at, e); err != nil {
		in.storageErr = err
		return err
	}
	in.seen[receiptKey(e)] = true
	in.entries = append(in.entries, e)
	return nil
}

func skipAccountSuffix(signer types.Signer, txs [][]byte, index int) ([][]byte, error) {
	end := index + 1

	account, err := envelopeSender(signer, txs[index])
	if err != nil {
		return nil, err
	}
	for end < len(txs) {
		next, err := envelopeSender(signer, txs[end])
		if err != nil {
			return nil, err
		}
		if next != account {
			break
		}
		end++
	}
	return slices.Delete(txs, index, end), nil
}

type TransactionSource interface {
	Select(protocol.Head, *types.Header, uint64) ([][]byte, error)
}

func (n *Auction) Transactions(pool TransactionSource, o protocol.Open, beneficiary common.Address) ([][]byte, error) {
	if err := n.ValidateOpen(o); err != nil {
		return nil, err
	}
	h, err := execution.NormalHeader(n.Chain.Config(), n.Chain.CurrentHeader(), protocol.ConsensusHeight(n.Head.H), n.Head.BlockID, o.ExecutionTime, common.Hash{}, beneficiary)
	if err != nil {
		return nil, err
	}
	return pool.Select(o.Parent, h, o.MaxCandidateBytes)
}
