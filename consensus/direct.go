package consensus

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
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

// BidReceiver takes ownership at the complete frame boundary, before decoding.
type BidReceiver func(provider string, read func() (protocol.SignedBid, error)) error

// The Validator shares one update stream handler across every eligible route.
// Closing the listener drains all complete packets already being handed off.
type BidUpdateListener interface {
	ListenBidUpdates(context.Context, protocol.Open, BidReceiver) (closeWindow func())
}

// Each Direct bidder owns one bounded worker. Linearize complete receptions before
// signature validation; join all workers before freezing the receipt set.
func (n *Auction) collectDirect(ctx context.Context, clock Clock, s *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord) ([]protocol.SignedBid, error) {
	o := r.Open
	entries, err := s.BidReceipts(o)
	if err != nil {
		return nil, err
	}
	counts := make(map[uint64]uint64)
	seen := make(map[bidReceiptKey]bool, len(entries))
	for _, e := range entries {
		seen[receiptKey(e)] = true
		counts[e.Bid.SequencerIndex]++
	}
	auctionID, err := o.AuctionID()
	if err != nil {
		return nil, err
	}
	active := n.Native.ActiveSequencerIndices(o.OpenTime)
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
			err := offer.Direct.Bid(ctx, o, r.OpenSignature, func(provider string, read func() (protocol.SignedBid, error)) error {
				return intake.receive(provider, func() (protocol.SignedBid, error) {
					b, err := read()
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
	workers.Wait()
	if closeWindow != nil {
		err = clock.WaitUntil(ctx, o.BidDeadline+1)
		closeWindow()
	}
	if intake.metrics != nil {
		intake.metrics.BidWork.WithLabelValues("handoffs_peak").Set(float64(intake.peak))
	}
	if intake.storageErr != nil {
		return nil, errors.Join(intake.storageErr, err, s.CloseAttempt(o.Height, o.Attempt))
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
			if err = n.signCandidate(ctx, clock, s, r, index, input, witnesses, transition); err != nil {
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
	auctionID     common.Hash
	eligible      []uint64
	metrics       *telemetry.Node
	mu            sync.Mutex
	queue         []*pendingBid
	counts        map[uint64]uint64
	clock         Clock
	s             *rolesigner.Signer
	o             protocol.Open
	seen          map[bidReceiptKey]bool
	entries       []protocol.SignedBid
	storageErr    error
	pending, peak int
}

type pendingBid struct {
	receipt storage.BidReceipt
	done    chan struct{}
	ready   bool
	err     error
}

// Reserve the receipt order before decoding. The head of each group persists
// all already-decoded successors, never waiting to fill a batch.
func (in *bidIntake) receive(provider string, read func() (protocol.SignedBid, error)) error {
	in.mu.Lock()
	event := &pendingBid{receipt: storage.BidReceipt{At: in.clock.Now(), Peer: []byte(provider)}, done: make(chan struct{})}
	in.queue = append(in.queue, event)
	in.pending++
	in.peak = max(in.peak, in.pending)
	in.mu.Unlock()

	event.receipt.Bid, event.err = read()
	in.mu.Lock()
	event.ready = true
	if in.queue[0] == event {
		go in.drain()
	}
	in.mu.Unlock()
	<-event.done
	return event.err
}

// Keep the current head in the queue during the sync. Exactly one writer owns
// the journal, deduplication table and counters until the ready prefix ends.
func (in *bidIntake) drain() {
	in.mu.Lock()
	for len(in.queue) > 0 && in.queue[0].ready {
		n := 1
		for n < len(in.queue) && n < protocol.MaxSequencers && in.queue[n].ready {
			n++
		}
		group := in.queue[:n]
		in.mu.Unlock()
		if in.storageErr == nil {
			in.commit(group)
		}
		in.mu.Lock()
		for _, e := range group {
			if e.err == nil {
				e.err = in.storageErr
			}
			close(e.done)
		}
		in.pending -= n
		in.queue = in.queue[n:]
	}
	in.mu.Unlock()
}

func (in *bidIntake) commit(group []*pendingBid) {
	receipts := make([]storage.BidReceipt, 0, len(group))
	for _, event := range group {
		if event.err != nil {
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
		key := receiptKey(e)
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
	in.storageErr = in.s.RecordBids(in.o, uint64(len(in.entries)), receipts)
	if in.metrics != nil {
		in.metrics.AuctionStage.WithLabelValues("bid_persist", telemetry.Result(in.storageErr)).Observe(time.Since(started).Seconds())
	}
	if in.storageErr == nil {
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
