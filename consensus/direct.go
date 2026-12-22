package consensus

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

// BidRead calls complete once at the last payload byte, before accounting,
// decoding or route verification. A failed partial read never calls complete.
type BidRead func(complete func() uint64) (protocol.SignedBid, error)

// BidReceiver registers the read before the transport can consume the frame.
type BidReceiver func(provider string, read BidRead) error

// The Validator shares one update stream handler across every eligible route.
// The intake seals registration before removing the listener.
type BidUpdateListener interface {
	ListenBidUpdates(context.Context, protocol.Open, BidReceiver) (closeWindow func())
}

// Each Direct bidder owns one bounded worker. Linearize complete receptions before
// signature validation; join all workers before freezing the receipt set.
func (n *Auction) collectDirect(ctx context.Context, clock Clock, s *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord) ([]protocol.SignedBid, error) {
	o := r.Open
	active := n.Native.ActiveSequencerIndices(o.OpenTime)
	entries, err := restoreBids(s, o, active)
	if err != nil {
		return nil, err
	}
	counts := make(map[uint64]uint64)
	seen := make(map[rolesigner.BidReceiptKey]bool, len(entries))
	for _, e := range entries {
		seen[rolesigner.ReceiptKey(e)] = true
		counts[e.Bid.SequencerIndex]++
	}
	auctionID, err := o.AuctionID()
	if err != nil {
		return nil, err
	}
	intake := bidIntake{auctionID: auctionID, eligible: active, metrics: telemetry.From(ctx), clock: clock, s: s, o: o, seen: seen, entries: entries, counts: counts}
	var workers sync.WaitGroup
	for _, offer := range offers {
		if offer.Direct == nil {
			return nil, errors.New("mixed direct and local auction services")
		}
	}
	var closeWindow func()
	if host, ok := offers[0].Direct.(BidUpdateListener); ok {
		closeWindow = host.ListenBidUpdates(ctx, o, intake.receive)
	}
	for _, offer := range offers {
		if _, ok := slices.BinarySearch(active, offer.Index); !ok {
			continue
		}
		workers.Go(func() {
			// A lost connection is a missing response; a journal failure invalidates the intake.
			err := offer.Direct.Bid(ctx, o, r.OpenSignature, func(provider string, read BidRead) error {
				return intake.receive(provider, func(complete func() uint64) (protocol.SignedBid, error) {
					b, err := read(complete)
					if err == nil && b.Bid.SequencerIndex != offer.Index {
						return protocol.SignedBid{}, errors.New("unexpected bidder")
					}
					return b, err
				})
			})
			if err != nil {
				telemetry.Log(ctx, slog.LevelWarn, "incomplete remote bid", "height", o.Height, "attempt", o.Attempt, "result", telemetry.Result(err))
			}
		})
	}
	if closeWindow != nil {
		err = clock.WaitUntil(ctx, o.BidDeadline+1)
		intake.close(closeWindow)
	}
	workers.Wait()
	if intake.metrics != nil {
		intake.metrics.BidWork.WithLabelValues("handoffs_peak").Set(float64(intake.peak))
	}
	if intake.intakeErr != nil {
		return nil, errors.Join(intake.intakeErr, err)
	}
	if err != nil {
		return nil, err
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
	if !ok || m.Key != s.Key().Record(protocol.NetworkInstanceID(o.NetworkInstanceID)) {
		return zero, errors.New("wrong sequencer key")
	}
	if err := verifyRoundSignature(n.Round, o.ExecutionTime, protocol.OpenSigning, &o, sig, n.Native.ValidatorKey); err != nil {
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
		if err := n.SignBid(ctx, clock, s, &r, index, protocol.Quote{BidGwei: highest}); err != nil {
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
	request, err := n.keyRequestContext(o.ExecutionTime, reveals, witnesses)
	if err != nil {
		return zero, err
	}
	lenSelected := len(txs)
	for retries := 0; clock.Now() <= o.BidDeadline; retries++ {
		input := protocol.Quote{Transactions: txs, KeyReveals: reveals}
		bid := BidTerms{index: index, prices: &prices}
		transition, err := n.preExecuteNormal(ctx, o.Context(), &bid, &input.CandidateInput, request)
		if err == nil {
			input.BidGwei = transition.Execution.Rewards.BidGwei
			if clock.Now() > o.BidDeadline {
				return zero, errors.New("bid build deadline passed")
			}
			if err = n.signCandidate(ctx, clock, s, r, index, input, witnesses, transition); err != nil {
				return zero, err
			}
			logCandidate(ctx, o.Height, transition.Execution, lenSelected, retries)
			return r.Winner, nil
		}
		txs, err = n.trimDraft(txs, err)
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
	fixedBytes, err := protocol.SizeSSZ(&protocol.CandidateInput{})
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
	if err := s.CheckBidOpen(&r.Open, plan); err != nil {
		return nil, err
	}
	if err = n.AcceptWindow(s, r); err != nil {
		return nil, err
	}
	delivery, err := protocol.DecodeCandidateDelivery(raw, r.Winner.Descriptor)
	if err != nil {
		return nil, err
	}
	if err = n.verifyDeliveryWitnesses(r.Open.ExecutionTime, delivery); err != nil {
		return nil, err
	}
	return raw, nil
}

type bidIntake struct {
	auctionID     common.Hash
	eligible      []uint64
	metrics       *telemetry.Node
	mu            sync.Mutex
	closed        bool
	reads         sync.WaitGroup
	received      atomic.Uint64
	next          uint64
	ready         map[uint64]*pendingBid
	counts        map[uint64]uint64
	clock         Clock
	s             *rolesigner.Signer
	o             protocol.Open
	seen          map[rolesigner.BidReceiptKey]bool
	entries       []protocol.SignedBid
	intakeErr     error
	pending, peak int
}

type pendingBid struct {
	receipt storage.BidReceipt
	done    chan struct{}
	err     error
}

// Registration and closure share one lock. Only the payload read is subject
// to the wire cutoff. Already complete events keep their original timestamp.
func (in *bidIntake) close(removeListener func()) {
	in.mu.Lock()
	in.closed = true
	in.mu.Unlock()
	removeListener()
	in.reads.Wait()
}

func (in *bidIntake) receive(provider string, read BidRead) error {
	in.mu.Lock()
	if in.closed {
		in.mu.Unlock()
		return errors.New("auction closed")
	}
	in.reads.Add(1)
	in.mu.Unlock()
	defer in.reads.Done()

	var order, at uint64
	bid, err := read(func() uint64 {
		order = in.received.Add(1)
		at = in.clock.Now()
		in.mu.Lock()
		in.pending++
		in.peak = max(in.peak, in.pending)
		in.mu.Unlock()
		return at
	})
	if order == 0 {
		if err == nil {
			return errors.New("missing complete bid frame")
		}
		return err
	}
	event := &pendingBid{receipt: storage.BidReceipt{At: at, Peer: []byte(provider), Bid: bid}, done: make(chan struct{}), err: err}
	in.mu.Lock()
	if in.ready == nil {
		in.ready = make(map[uint64]*pendingBid)
	}
	in.ready[order] = event
	head := order == in.next+1
	in.mu.Unlock()
	if head {
		go in.drain()
	}
	<-event.done
	return event.err
}

// Only the next complete frame starts a writer. Hold its position across
// the sync so successors cannot overtake it or start another writer.
func (in *bidIntake) drain() {
	in.mu.Lock()
	defer in.mu.Unlock()
	for {
		var group []*pendingBid
		for len(group) < protocol.MaxSequencers {
			e := in.ready[in.next+uint64(len(group))+1]
			if e == nil {
				break
			}
			group = append(group, e)
		}
		if len(group) == 0 {
			return
		}
		in.mu.Unlock()
		if in.intakeErr == nil {
			in.commit(group)
		}
		in.mu.Lock()
		for _, e := range group {
			in.next++
			delete(in.ready, in.next)
			if e.err == nil {
				e.err = in.intakeErr
			}
			close(e.done)
		}
		in.pending -= len(group)
	}
}

func (in *bidIntake) commit(group []*pendingBid) {
	receipts := make([]storage.BidReceipt, 0, len(group))
	for _, event := range group {
		if event.err != nil {
			// A timely frame with an unresolved route cannot be discarded
			// like a bad signature. The journal prefix cannot decide this Open.
			if errors.Is(event.err, protocol.ErrPublicKeyUnavailable) && event.receipt.At >= in.o.OpenTime && event.receipt.At <= in.o.BidDeadline {
				in.intakeErr = event.err
				return
			}
			continue
		}
		at, e := event.receipt.At, event.receipt.Bid
		index := e.Bid.SequencerIndex
		if _, ok := slices.BinarySearch(in.eligible, index); !ok || e.Bid.AuctionID != in.auctionID {
			event.err = errors.New("unexpected bidder or auction")
			continue
		}
		if at < in.o.OpenTime || at > in.o.BidDeadline {
			if in.metrics != nil && at > in.o.BidDeadline {
				in.metrics.Deadlines.WithLabelValues("bid").Inc()
			}
			event.err = errors.New("bid outside intake window")
			continue
		}
		key := rolesigner.ReceiptKey(e)
		if in.seen[key] {
			continue
		}
		if in.counts[index] >= rolesigner.MaxProposalChecksPerMember {
			event.err = rolesigner.ErrProposalLimit
			continue
		}
		in.seen[key] = true
		in.counts[index]++
		receipts = append(receipts, event.receipt)
	}
	if len(receipts) == 0 {
		return
	}
	started := time.Now()
	in.intakeErr = in.s.RecordBids(in.o, uint64(len(in.entries)), receipts)
	if in.metrics != nil {
		in.metrics.AuctionStage.WithLabelValues("bid_persist", telemetry.Result(in.intakeErr)).Observe(time.Since(started).Seconds())
	}
	if in.intakeErr == nil {
		for _, r := range receipts {
			in.entries = append(in.entries, r.Bid)
		}
	}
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

func (n Round) trimDraft(txs [][]byte, err error) ([][]byte, error) {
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
		return txs, nil
	}
	var invalid *execution.TransactionError
	if !errors.As(err, &invalid) {
		return nil, err
	}
	// Skip this invalid nonce and its successors while preserving other senders.
	if invalid.Index < 0 || invalid.Index >= len(txs) {
		return nil, err
	}
	txs, err = skipAccountSuffix(types.LatestSigner(n.Chain.Config()), txs, invalid.Index)
	if err != nil {
		return nil, err
	}
	return txs, nil
}
