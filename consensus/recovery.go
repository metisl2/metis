package consensus

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

func (n *Auction) deliver(ctx context.Context, clock Clock, s *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord) (judgment uint64, retErr error) {
	ctx, finish := telemetry.Start(ctx, "auction", "reveal")
	defer func() { finish(telemetry.Result(retErr)) }()
	round, err := resumeNotices(ctx, s, r)
	if err != nil {
		return 0, err
	}
	start, end, err := n.RevealWindow(r)
	if err != nil {
		return 0, err
	}
	if round > 0 {
		if err := n.publishRecovery(ctx, r); err != nil {
			return 0, err
		}
	} else if n.AdmitDeliveryWindow != nil {
		if err := n.AdmitDeliveryWindow(r); err != nil {
			return 0, err
		}
	}
	at, saved, err := s.ReceivedDelivery(r.Open.Height, round)
	if err != nil {
		return 0, err
	}
	now := clock.Now()
	if saved != nil {
		return restoreDeliveryJudgment(r, saved, at, start, end, now)
	}
	receipt, err := n.preparedDelivery(s, r)
	if err != nil {
		return 0, err
	}
	if receipt.prepared && now < receipt.at {
		return 0, errors.New("clock precedes prepared delivery")
	}
	if now > end {
		round++
		if err = openRecovery(s, ctx, clock, offers, r, round, end, receipt); err != nil {
			return 0, err
		}
		start, end, err = n.RevealWindow(r)
		if err != nil {
			return 0, err
		}
		if err := n.publishRecovery(ctx, r); err != nil {
			return 0, err
		}
	}
	if !receipt.prepared {
		receipt, err = n.observeDelivery(ctx, clock, s, offers, r)
		if err != nil {
			return 0, err
		}
	} else if t := telemetry.From(ctx); t != nil {
		t.Recovery.WithLabelValues("preimage_reused").Inc()
	}
	return n.receiveDelivery(ctx, clock, s, receipt, r, start, end, round)
}

func restoreDeliveryJudgment(r *protocol.AuctionRecord, saved []byte, at, start, end, now uint64) (uint64, error) {
	if at < start || len(saved) > 0 && at > end || len(saved) == 0 && at < end {
		return 0, errors.Join(storage.ErrConflictingSigningIntent, errors.New("invalid delivery judgment time"))
	}
	if now < at {
		return 0, errors.New("clock precedes saved delivery judgment")
	}
	if err := setDeliveredCandidate(r, saved); err != nil {
		return 0, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	return at, nil
}

func (n *Auction) publishRecovery(ctx context.Context, r *protocol.AuctionRecord) error {
	if n.AdmitDeliveryWindow != nil {
		if err := n.AdmitDeliveryWindow(r); err != nil {
			return err
		}
	}
	if t := telemetry.From(ctx); t != nil {
		t.RecoveryRound.WithLabelValues().Set(float64(r.Recovery.RecoveryRound))
	}
	n.Publish(r)
	return nil
}

func openRecovery(s *rolesigner.Signer, ctx context.Context, clock Clock, offers []Offer, r *protocol.AuctionRecord, round, end uint64, receipt deliveryReceipt) error {
	if !receipt.prepared {
		winner, err := selectedOffer(offers, &r.Winner.Bid)
		if err != nil {
			return err
		}
		if winner.Direct != nil {
			if err := winner.Direct.PrepareRecovery(ctx); err != nil {
				return err
			}
		}
	}
	now := clock.Now()
	if now <= end || now < receipt.at {
		return errors.New("recovery clock moved backwards")
	}
	if round == 0 {
		return errors.New("recovery round exhausted")
	}

	notice, err := RecoveryNotice(&r.Record, round, now)
	if err != nil {
		return err
	}
	sig, err := s.SignNotice(ctx, &notice)
	if err != nil {
		return err
	}
	r.Recovery = protocol.DeliveryRecovery{RecoveryRound: round, Notice: &protocol.SignedRecoveryNotice{Notice: notice, OriginalHeightValidatorSignature: sig[:]}}
	return nil
}

type deliveryReceipt struct {
	raw                            []byte
	at                             uint64
	prepared, fullService, durable bool
}

// Validate retained evidence before reserving a new Notice. A temporary
// parent-state read failure must still allow the same preimage to be retried.
func (n *Auction) preparedDelivery(s *rolesigner.Signer, r *protocol.AuctionRecord) (deliveryReceipt, error) {
	at, raw, err := s.PreparedDelivery(r.Open.Height)
	if err != nil || raw == nil {
		return deliveryReceipt{}, err
	}
	delivery, err := protocol.DecodeCandidateDelivery(raw, r.Winner.Descriptor)
	if err != nil {
		return deliveryReceipt{}, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	if err := n.verifyDeliveryWitnesses(r.Open.ExecutionTime, delivery); err != nil {
		if errors.Is(err, protocol.ErrKeyRevealUnavailable) {
			err = errors.Join(storage.ErrConflictingSigningIntent, err)
		}
		return deliveryReceipt{}, err
	}
	return deliveryReceipt{raw: raw, at: at, prepared: true}, nil
}

func (n *Auction) observeDelivery(ctx context.Context, clock Clock, s *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord) (deliveryReceipt, error) {
	winner, err := n.deliveryService(offers, r)
	if err != nil {
		return deliveryReceipt{}, err
	}
	authorizationTime := deliveryAuthorizedAt(r)
	serviceStart := clock.Now()
	if serviceStart < authorizationTime {
		return deliveryReceipt{}, errors.New("delivery clock precedes authorization")
	}
	if winner.Direct != nil {
		plan, err := n.PublicPlan(r.Open.PublicationPlan)
		if err != nil {
			return deliveryReceipt{}, err
		}
		return n.receiveDirect(ctx, clock, s, winner, r, plan, serviceStart)
	}
	observation, err := winner.selectedDelivery(ctx, r)
	if err != nil {
		return deliveryReceipt{}, err
	}
	received := clock.Now()
	if received < serviceStart {
		return deliveryReceipt{}, errors.New("delivery clock moved backwards")
	}
	var raw []byte
	if len(observation.OriginalInput) > 0 {
		raw, err = protocol.MarshalSSZ(&protocol.CandidateDelivery{OriginalInput: observation.OriginalInput, KeyRevealWitnesses: observation.KeyRevealWitnesses})
		if err != nil {
			return deliveryReceipt{}, err
		}
	}
	return deliveryReceipt{raw: raw, at: received, fullService: observation.WindowClosed && serviceStart == authorizationTime}, nil
}

func (o *Offer) selectedDelivery(ctx context.Context, r *protocol.AuctionRecord) (Delivery, error) {
	if o.Deliver != nil {
		recovery := r.Recovery
		if signed := recovery.Notice; signed != nil {
			copy := *signed
			copy.OriginalHeightValidatorSignature = bytes.Clone(signed.OriginalHeightValidatorSignature)
			recovery.Notice = &copy
		}
		return o.Deliver(ctx, protocol.SignedSelection{Selection: r.Selection, Signature: bytes.Clone(r.SelectionSignature)}, recovery)
	}
	if o.Signer == nil {
		return Delivery{}, errors.New("missing winner delivery service")
	}
	_, raw, err := o.Signer.Intent(r.Open.Height, protocol.BidSigning, r.Open.Attempt, r.Winner.Bid.Amount)
	if err == nil && raw == nil {
		return Delivery{}, errors.New("winner missing original candidate")
	}
	if err != nil {
		return Delivery{}, err
	}
	delivery, err := protocol.DecodeCandidateDelivery(raw, r.Winner.Descriptor)
	return Delivery{OriginalInput: delivery.OriginalInput, KeyRevealWitnesses: delivery.KeyRevealWitnesses}, err
}

func (n *Auction) receiveDelivery(ctx context.Context, clock Clock, s *rolesigner.Signer, receipt deliveryReceipt, r *protocol.AuctionRecord, start, end, round uint64) (uint64, error) {
	var err error
	at, raw := receipt.at, receipt.raw
	// Timely complete bytes, including at the deadline, take precedence.
	if receipt.fullService && at >= end && (len(raw) == 0 || at > end) {
		raw = nil
	} else {
		if !receipt.prepared && !receipt.durable && len(raw) != 0 {
			delivery, err := protocol.DecodeCandidateDelivery(raw, r.Winner.Descriptor)
			if err != nil {
				return 0, err
			}
			if err := n.verifyDeliveryWitnesses(r.Open.ExecutionTime, delivery); err != nil {
				return 0, err
			}
		}
		at, err = receipt.confirmAvailable(ctx, clock, s, r.Open.Height, start, end)
		if err != nil {
			return 0, err
		}
	}
	if !receipt.durable {
		if err := s.StoreReceivedDelivery(r.Open.Height, round, at, raw); err != nil {
			return 0, err
		}
	}
	return at, setDeliveredCandidate(r, raw)
}

func setDeliveredCandidate(r *protocol.AuctionRecord, raw []byte) error {
	if len(raw) == 0 {
		r.OriginalInput, r.KeyRevealWitnesses = nil, nil
		return nil
	}
	delivery, err := protocol.DecodeCandidateDelivery(raw, r.Winner.Descriptor)
	if err != nil {
		return err
	}
	r.OriginalInput, r.KeyRevealWitnesses = delivery.OriginalInput, delivery.KeyRevealWitnesses
	return nil
}

func (receipt deliveryReceipt) confirmAvailable(ctx context.Context, clock Clock, s *rolesigner.Signer, height, start, end uint64) (uint64, error) {
	at, raw := receipt.at, receipt.raw
	if len(raw) == 0 {
		return 0, errors.New("incomplete delivery opportunity")
	}
	// The original receipt time and the later in-window availability
	// judgment are separate durable facts.
	if !receipt.prepared && (at < start || at > end) {
		if err := s.StorePreparedDelivery(height, at, raw); err != nil {
			return 0, err
		}
	}
	if receipt.prepared || at < start {
		if err := clock.WaitUntil(ctx, start); err != nil {
			return 0, err
		}
		at = clock.Now()
	}
	if at < start || at < receipt.at || at > end {
		return 0, errors.New("delivery outside frozen window")
	}
	return at, nil
}

func selectedOffer(offers []Offer, bid *protocol.Bid) (*Offer, error) {
	// Local proposals bind a service to its quote. When the caller supplies
	// the original revisions again, discard superseded quotes just as the
	// initial selection did. A sole reconnected service can still use the
	// durable original input if its caller has since changed the quote.
	hasWinnerQuote := slices.ContainsFunc(offers, func(o Offer) bool {
		return o.Index == bid.SequencerIndex && o.Submit == nil && o.Signer != nil && o.Input.BidGwei == bid.Amount
	})
	var winner *Offer
	for i := range offers {
		next := &offers[i]
		if next.Index != bid.SequencerIndex {
			continue
		}
		if next.Submit == nil && next.Signer != nil && next.Input.BidGwei != bid.Amount && (hasWinnerQuote || next.Deliver != nil) {
			continue
		}
		if winner == nil {
			winner = next
			continue
		}
		if winner.Signer != next.Signer || winner.Deliver != nil || next.Deliver != nil {
			return nil, errors.New("multiple delivery services for recovered selection")
		}
	}
	if winner == nil {
		return nil, errors.New("selected delivery service unavailable")
	}
	return winner, nil
}

func (n *Auction) deliveryService(offers []Offer, r *protocol.AuctionRecord) (*Offer, error) {
	winner, err := selectedOffer(offers, &r.Winner.Bid)
	if err != nil {
		return nil, err
	}
	if winner.Signer != nil {
		member := n.Native.Members[r.Winner.Bid.SequencerIndex]
		if winner.Signer.Key().Record(protocol.NetworkInstanceID(r.Open.NetworkInstanceID)) != member.Key {
			return nil, errors.New("wrong delivery signer")
		}
		if err := n.authenticateDelivery(r); err != nil {
			return nil, err
		}
		if err := n.AcceptWindow(winner.Signer, r); err != nil {
			return nil, err
		}
	}
	return winner, nil
}

func (n *Auction) receiveDirect(ctx context.Context, clock Clock, s *rolesigner.Signer, winner *Offer, r *protocol.AuctionRecord, plan []byte, serviceStart uint64) (deliveryReceipt, error) {
	start, end, err := n.RevealWindow(r)
	if err != nil {
		return deliveryReceipt{}, err
	}
	selection, err := r.Selection.SelectionID()
	if err != nil {
		return deliveryReceipt{}, err
	}
	height, recovery := r.Open.Height, r.Recovery
	resumed, err := s.BeginCircuit(height, r.Selection.AuctionID, selection, recovery, serviceStart)
	if err != nil {
		return deliveryReceipt{}, err
	}
	var received deliveryReceipt
	interrupted := false
	provider, err := s.BidProvider(r.Open, r.Winner)
	if err != nil {
		// Selection already binds the winner. Resolve its authenticated routes
		// without a preferred peer when the local receipt journal is unreadable.
		telemetry.Log(ctx, slog.LevelWarn, "bid provider unavailable", "height", height, "attempt", r.Open.Attempt, "result", telemetry.Result(err))
		provider = ""
	}
	window, exchangeErr := winner.Direct.Reveal(ctx, DirectDelivery{Provider: provider,
		Record: r, Plan: plan, Deadline: end,
		Receive: func(read func() ([]byte, error)) error {
			return n.recordDirect(ctx, &received, clock, s, r, serviceStart, start, end, read)
		},
		RecordExchange: func(window *protocol.CircuitWindow, failed bool) error {
			interrupted = interrupted || failed
			return s.RecordCircuitExchange(height, recovery.RecoveryRound, window, failed)
		},
	})
	if received.raw != nil {
		return received, nil
	}
	if exchangeErr != nil || window == nil {
		return deliveryReceipt{}, exchangeErr
	}
	at := clock.Now()
	authorized := deliveryAuthorizedAt(r)
	if resumed || interrupted || serviceStart != authorized || !window.CoversDeliveryWindow(authorized, start, end, at) {
		return deliveryReceipt{}, errors.New("incomplete circuit window")
	}
	facts := protocol.CircuitJudgment{Auction: r.Selection.AuctionID, Selection: selection, Recovery: recovery, Window: *window}
	if err := s.CloseCircuit(height, &facts, at); err != nil {
		return deliveryReceipt{}, err
	}
	return deliveryReceipt{at: at, fullService: true, durable: true}, nil
}

func (n *Auction) recordDirect(ctx context.Context, received *deliveryReceipt, clock Clock, s *rolesigner.Signer, r *protocol.AuctionRecord, serviceStart, start, end uint64, read func() ([]byte, error)) error {
	at := clock.Now()
	raw, err := read()
	if err != nil {
		return err
	}
	if at < serviceStart || at < received.at {
		return errors.New("delivery clock moved backwards")
	}
	delivery, err := protocol.DecodeCandidateDelivery(raw, r.Winner.Descriptor)
	if err != nil {
		return err
	}
	if err := n.verifyDeliveryWitnesses(r.Open.ExecutionTime, delivery); err != nil {
		return err
	}
	t := telemetry.From(ctx)
	if t != nil && at > end {
		t.Deadlines.WithLabelValues("reveal").Inc()
	}
	timely := at >= start && at <= end
	if received.durable || received.raw != nil && !timely {
		// A lost ACK can deliver the same authenticated input on a second circuit.
		return nil
	}
	if timely {
		err = s.StoreReceivedDelivery(r.Open.Height, r.Recovery.RecoveryRound, at, raw)
	} else {
		err = s.StorePreparedDelivery(r.Open.Height, at, raw)
	}
	if err != nil {
		return err
	}
	if t != nil {
		t.Delivery.WithLabelValues("durable").Inc()
	}
	*received = deliveryReceipt{raw: raw, at: at, durable: timely}
	return nil
}

func deliveryAuthorizedAt(r *protocol.AuctionRecord) uint64 {
	if notice := r.Recovery.Notice; notice != nil {
		return notice.Notice.NoticeTime
	}
	return r.Selection.SignedTime
}
func resumeNotices(ctx context.Context, s *rolesigner.Signer, r *protocol.AuctionRecord) (uint64, error) {
	// An intent may survive without a response. Resume each exact notice before
	// using the highest authorized round, including after an application rollback.
	round := uint64(0)
	previousEnd := r.Selection.RevealDeadline
	for round < math.MaxUint64 {
		notice, err := s.NoticeIntent(r.Open.Height, round+1)
		if err != nil {
			return 0, err
		}
		if notice == nil {
			break
		}
		round++
		if err := s.CheckRecoveryHistory(r.Open.Height, round); err != nil {
			return 0, err
		}
		want, err := RecoveryNotice(&r.Record, round, notice.NoticeTime)
		if err != nil || want != *notice || notice.NoticeTime <= previousEnd {
			return 0, errors.Join(storage.ErrConflictingSigningIntent, errors.New("stored notice differs from selected responsibility"))
		}
		sig, err := s.SignNotice(ctx, notice)
		if err != nil {
			return 0, err
		}
		r.Recovery = protocol.DeliveryRecovery{RecoveryRound: round, Notice: &protocol.SignedRecoveryNotice{Notice: *notice, OriginalHeightValidatorSignature: sig[:]}}
		previousEnd = notice.RevealDeadline
	}
	return round, nil
}

// Data availability is decided before persisting the receipt. A deterministic
// fault is attributable, while a missing or substituted preimage stalls it.
func (n *Auction) verifyDeliveryWitnesses(executionTime uint64, delivery protocol.CandidateDelivery) error {
	input, predicate, err := n.decodeCandidate(delivery.OriginalInput)
	if err != nil || predicate != 0 {
		return err
	}
	_, err = n.keyRequestContext(executionTime, input.KeyReveals, delivery.KeyRevealWitnesses)
	if _, ok := errors.AsType[*state.KeyRevealFault](err); ok {
		return nil
	}
	return err
}
