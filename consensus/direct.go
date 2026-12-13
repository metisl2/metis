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
	"github.com/ethereum/go-ethereum/params"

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
		body, raw, err := s.Intent(o.Height, protocol.BidSigning, o.Attempt, quote)
		if err != nil {
			return zero, err
		}
		var bid protocol.Bid
		if protocol.UnmarshalSSZ(&bid, body) != nil || bid.Amount != quote || bid.SequencerIndex != index {
			return zero, errors.New("invalid reserved bid")
		}
		auctionID, err := o.AuctionID()
		if err != nil {
			return zero, err
		}
		if bid.AuctionID != auctionID || bid.SequencerKeyID != m.Key.KeyID {
			return zero, errors.New("reserved bid differs from Open or signer")
		}
		var original protocol.CandidateDelivery
		if err := protocol.UnmarshalSSZ(&original, raw); err != nil {
			return zero, err
		}
		d := protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, original.OriginalInput)
		if err := n.validateBid(&o, auctionID, bid, d); err != nil {
			return zero, err
		}
		highest, found = max(highest, quote), true
	}
	if found {
		if err := n.SignBid(ctx, clock, s, &r, index, protocol.Input{BidGwei: highest}); err != nil {
			return zero, err
		}
		return r.Winner, nil
	}
	return n.buildFreshPoolBid(ctx, clock, s, p, &r, index, prices)
}

func (n *Auction) buildFreshPoolBid(ctx context.Context, clock Clock, s *rolesigner.Signer, p TransactionSource, r *protocol.AuctionRecord, index uint64, prices PoolBidPrices) (protocol.SignedBid, error) {
	var zero protocol.SignedBid
	o := r.Open
	_, h, err := n.CandidateHeaders(o, index)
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
	request, err := n.keyRequestContext(reveals, witnesses)
	if err != nil {
		return zero, err
	}
	lenSelected := len(txs)
	for retries := 0; clock.Now() <= o.BidDeadline; retries++ {
		input := protocol.Input{Transactions: txs, KeyReveals: reveals}
		transition, err := n.preExecuteNormal(ctx, &o, index, &input, request, &prices)
		if err == nil {
			if clock.Now() > o.BidDeadline {
				return zero, errors.New("bid build deadline passed")
			}
			if err = n.signCandidate(ctx, clock, s, r, index, input, witnesses, transition, true); err != nil {
				return zero, err
			}
			logCandidate(ctx, o.Height, transition.Execution, lenSelected, retries)
			return r.Winner, nil
		}
		if size, ok := errors.AsType[*execution.BlockSizeError](err); ok && len(txs) > 0 {
			remaining := size.Excess
			for len(txs) > 0 {
				last := len(txs) - 1
				removed := uint64(len(txs[last]))
				txs = txs[:last]
				if removed >= remaining {
					break
				}
				remaining -= removed
			}
			continue
		}
		var invalid *execution.TransactionError
		if !errors.As(err, &invalid) {
			return zero, err
		}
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
func logCandidate(ctx context.Context, height uint64, c *execution.Candidate, selected, retries int) {
	if telemetry.From(ctx) == nil {
		return
	}
	txs := c.Block.Transactions()
	var declared uint64
	for _, tx := range txs {
		declared += tx.Gas()
	}
	level := slog.LevelInfo
	if len(txs) < selected && c.Header.GasLimit-c.Header.GasUsed >= params.TxGas {
		level = slog.LevelWarn
	}
	telemetry.Log(ctx, level, "signed candidate", "height", height, "retries", retries, "transactions", len(txs), "declared_gas", declared, "execution_gas", c.ExecutionGas, "state_gas", c.StateGas, "gas_used", c.Header.GasUsed, "gas_remaining", c.Header.GasLimit-c.Header.GasUsed)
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
	kept := txs[:index]

	account, err := envelopeSender(signer, txs[index])
	if err != nil {
		return nil, err
	}
	for _, raw := range txs[index+1:] {
		next, err := envelopeSender(signer, raw)
		if err != nil {
			return nil, err
		}
		if next != account {
			kept = append(kept, raw)
		}
	}
	clear(txs[len(kept):])
	return kept, nil
}

type TransactionSource interface {
	Select(protocol.Head, *types.Header, uint64) ([][]byte, error)
}

func (n *Auction) Transactions(pool TransactionSource, o protocol.Open, index uint64) ([][]byte, error) {
	_, h, err := n.CandidateHeaders(o, index)
	if err != nil {
		return nil, err
	}
	return pool.Select(o.Parent, h, o.MaxCandidateBytes)
}
