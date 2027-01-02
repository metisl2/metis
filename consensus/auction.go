package consensus

import (
	"context"
	"errors"
	"log/slog"
	"strconv"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

// Clock supplies monotonic local observations and the wait used at the auction deadline.
type Clock interface {
	Now() uint64
	WaitUntil(context.Context, uint64) error
}

// Offer is one sequencer's candidate, in coordinator arrival order.
// Submit supplies a signed packet from an independently operated sequencer.
type Submit func(context.Context, protocol.Open, protocol.NativeSignature) (protocol.SignedBid, error)

// Delivery is the trusted local delivery service's observation. WindowClosed
// attests continuous service from authorization through the deadline and that
// all complete arrivals through the inclusive cutoff have been accounted for.
type Delivery struct {
	OriginalInput      []byte
	KeyRevealWitnesses []protocol.KeyRevealSidecar
	WindowClosed       bool
}
type Deliver func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (Delivery, error)

// DirectDelivery supplies the authenticated plan, service window and durable receipt handlers.
type DirectDelivery struct {
	Provider       string
	Record         *protocol.AuctionRecord
	Plan           []byte
	Deadline       uint64
	Receive        func(func() ([]byte, error)) error
	RecordExchange func(*protocol.CircuitWindow, bool) error
}

// DirectOffer exchanges signed objects with a remote signer. The receive callback
// completes the durable write before the transport acknowledges the object.
type DirectOffer interface {
	PrepareRecovery(context.Context) error
	Bid(context.Context, protocol.Open, protocol.NativeSignature, BidReceiver) error
	Reveal(context.Context, DirectDelivery) (*protocol.CircuitWindow, error)
}
type Offer struct {
	Direct             DirectOffer
	Submit             Submit
	Deliver            Deliver
	Index              uint64
	Signer             *rolesigner.Signer
	Input              protocol.Quote
	KeyRevealWitnesses []protocol.KeyRevealSidecar
}

// Auction binds a round to the node operations needed for active signing and delivery.
type Auction struct {
	KeyReveals []protocol.KeyRevealSidecar
	Round
	PrepareBuild        func(context.Context, Clock, *rolesigner.Signer) (protocol.BuildContext, error)
	Pool                TransactionSource
	LocalReveals        func(protocol.ProtocolVersion) []protocol.KeyRevealSidecar
	PinValidator        func(protocol.BuildContext) error
	RequireAuctionKeys  func() error
	PublicPlan          func(common.Hash) ([]byte, error)
	PinSource           func(protocol.Open) error
	OnRecovery          func(protocol.SigningPurpose)
	Publish             func(*protocol.AuctionRecord)
	AdmitDeliveryWindow func(*protocol.AuctionRecord) error
	HaltOnConflict      func([]byte) error
	CheckSigningHistory func(*rolesigner.Signer) error
	Halted              bool
}

func (n *Auction) SignBid(ctx context.Context, clock Clock, sequencer *rolesigner.Signer, r *protocol.AuctionRecord, index uint64, input protocol.Quote, witnesses ...protocol.KeyRevealSidecar) error {
	o := r.Open
	member, ok := n.Native.Members[index]
	if !ok || sequencer == nil || sequencer.Key().Record(protocol.NetworkInstanceID(o.NetworkInstanceID)) != member.Key {
		return errors.New("wrong sequencer signer")
	}
	if err := verifyRoundSignature(n.Round, o.ExecutionTime, protocol.OpenSigning, &o, r.OpenSignature, n.Native.ValidatorKey); err != nil {
		return err
	}
	stored, original, err := sequencer.Intent(o.Height, protocol.BidSigning, o.Attempt, input.BidGwei)
	if err != nil {
		return err
	}
	if stored != nil {
		// Recover the exact preimage and sealed response. A retry does not
		// depend on the transaction pool or another execution of the block.
		if _, err := n.ValidateOpen(o); err != nil {
			return err
		}
		var delivery protocol.CandidateDelivery
		if err = protocol.UnmarshalSSZ(&delivery, original); err != nil {
			return err
		}
		b := &r.Winner.Bid
		if err = protocol.UnmarshalSSZ(b, stored); err != nil {
			return err
		}
		if b.Amount != input.BidGwei || b.SequencerIndex != index {
			return errors.New("reserved bid differs from amount or bidder")
		}
		r.OriginalInput = delivery.OriginalInput
		r.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, r.OriginalInput)
		id, err := o.AuctionID()
		if err != nil {
			return err
		}
		if err = n.validateBid(&o, id, *b, r.Winner.Descriptor); err != nil {
			return err
		}
		var candidate protocol.CandidateInput
		if err = protocol.UnmarshalSSZ(&candidate, delivery.OriginalInput); err != nil {
			return err
		}
		if _, err = n.keyRequestContext(o.ExecutionTime, candidate.KeyReveals, delivery.KeyRevealWitnesses); err != nil {
			return err
		}
		if n.PinSource != nil {
			if err = n.PinSource(o); err != nil {
				return err
			}
		}
		plan, err := n.PublicPlan(o.PublicationPlan)
		if err != nil {
			return err
		}
		r.Winner.Signature, err = sequencer.SignBid(ctx, &o, plan, b, original, clock)
		return err
	}
	transition, err := n.PreExecuteNormal(ctx, &o, index, &input, witnesses...)
	if err != nil {
		return err
	}
	return n.signCandidate(ctx, clock, sequencer, r, index, input, witnesses, transition)
}

func (n *Auction) signCandidate(ctx context.Context, clock Clock, sequencer *rolesigner.Signer, r *protocol.AuctionRecord, index uint64, input protocol.Quote, witnesses []protocol.KeyRevealSidecar, transition *CandidateTransition) error {
	o := r.Open
	member := n.Native.Members[index]
	raw, err := protocol.MarshalSSZ(&input.CandidateInput)
	if err != nil {
		return err
	}
	r.OriginalInput = raw
	auctionID, err := o.AuctionID()
	if err != nil {
		return err
	}
	r.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, r.OriginalInput)
	r.Winner.Bid = protocol.Bid{SequencerKeyID: member.Key.KeyID, AuctionID: auctionID, SequencerIndex: index, Amount: input.BidGwei, Payload: protocol.PayloadCommitment(protocol.Hash(auctionID), r.Winner.Descriptor, nil), ExecutionHash: transition.Execution.Block.Hash()}
	a, err := n.Planned(o.PublicationPlan)
	if err != nil {
		return err
	}
	if err = sequencer.Confirm(ctx, a); err != nil {
		return err
	}
	if n.PinSource != nil {
		if err := n.PinSource(o); err != nil {
			return err
		}
	}
	original, err := protocol.MarshalSSZ(&protocol.CandidateDelivery{OriginalInput: r.OriginalInput, KeyRevealWitnesses: witnesses})
	if err != nil {
		return err
	}
	plan, err := n.PublicPlan(o.PublicationPlan)
	if err != nil {
		return err
	}
	r.Winner.Signature, err = sequencer.SignBid(ctx, &o, plan, &r.Winner.Bid, original, clock)
	if err != nil {
		return err
	}
	return nil
}

func (n *Auction) run(ctx context.Context, clock Clock, validator *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord, attempt uint64, duty rolesigner.AuctionDuty) (uint64, error) {
	openCtx, end := telemetry.Start(ctx, "auction", "open")
	var err error
	r.Open, r.OpenSignature, err = n.signOpen(openCtx, clock, validator, attempt, duty.Open)
	end(telemetry.Result(err))
	if err != nil {
		return 0, auctionSigningError(err)
	}
	telemetry.From(ctx).ObserveOpen(r.Open)
	telemetry.Auction(ctx, r.Open.Height, r.Open.Attempt)
	o := r.Open
	var scoreTie, amountTie bool
	materials := duty.Materials
	if selected := duty.Selection; selected != nil {
		if err := n.recoverSelection(o, &selected.Record); err != nil {
			return 0, err
		}
		r.Record = selected.Record
		scoreTie, amountTie = selected.ScoreTie, selected.AmountTie
	} else {
		n.Publish(r)
		bidCtx, finish := telemetry.Start(ctx, "auction", "bid")
		selectedOffer, frozen, err := n.freezeAttempt(bidCtx, clock, validator, offers, r)
		result := telemetry.Result(err)
		if errors.Is(err, rolesigner.ErrAttemptClosed) {
			result = "rejected"
		}
		finish(result)
		if err != nil {
			return 0, err
		}
		scoreTie, amountTie = frozen.scoreCount > 1, frozen.amountCount > 1
		if selectedOffer != nil {
			offers = []Offer{*selectedOffer}
		}
		if err := n.Admit(&r.Record); err != nil {
			return 0, err
		}
		now := clock.Now()
		if now > o.SelectionDeadline {
			return 0, validator.CloseAttempt(o.Height, o.Attempt)
		}
		r.Selection, err = n.Selection(&r.Record, now)
		if err != nil {
			return 0, err
		}
		materials, err = protocol.MarshalSSZ(&rolesigner.SelectionMaterials{Record: r.Record, ScoreTie: scoreTie, AmountTie: amountTie})
		if err != nil {
			return 0, err
		}
	}
	selectionCtx, end := telemetry.Start(ctx, "auction", "selection")
	sig, newlySigned, err := validator.SignSelection(selectionCtx, &o, &r.Selection, materials, clock)
	end(telemetry.Result(err))
	if metrics := telemetry.From(ctx); metrics != nil && newlySigned {
		w := r.Winner.Bid
		metrics.WinningBids.WithLabelValues(strconv.FormatBool(scoreTie), strconv.FormatBool(amountTie), strconv.FormatBool(w.Amount == n.Native.MaxBid)).Inc()
		telemetry.Log(ctx, slog.LevelInfo, "winning bid", "height", o.Height, "attempt", o.Attempt, "index", w.SequencerIndex, "bid_gwei", w.Amount, "score_tie", scoreTie, "amount_tie", amountTie)
	}
	if err != nil {
		return 0, auctionSigningError(err)
	}
	r.SelectionSignature = sig
	n.Publish(r)
	return n.deliver(ctx, clock, validator, offers, r)
}

func auctionSigningError(err error) error {
	if errors.Is(err, storage.ErrInvalidStoredSignature) || errors.Is(err, storage.ErrConflictingSigningIntent) {
		return errors.Join(ErrSelectionRecovery, err)
	}
	return err
}

// SignOpen has validated the saved Open against the parent and local plan.
// Check the original winner and signed commitment before resuming the duty.
func (n *Auction) recoverSelection(o protocol.Open, r *protocol.Record) error {
	if r.Open != o {
		return errors.Join(ErrSelectionRecovery, storage.ErrConflictingSigningIntent)
	}
	if err := VerifySelection(o, r.Winner.Bid, r.Selection); err != nil {
		return errors.Join(ErrSelectionRecovery, err)
	}
	if err := n.validateWinner(r); err != nil {
		if errors.Is(err, protocol.ErrPublicKeyUnavailable) {
			return err
		}
		return errors.Join(ErrSelectionRecovery, err)
	}
	return nil
}

func (n *Auction) freezeAttempt(ctx context.Context, clock Clock, validator *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord) (*Offer, frozenBids, error) {
	services := make(map[rolesigner.BidReceiptKey]*Offer)
	o := r.Open
	attempt := o.Attempt
	entries, err := n.collectAttempt(ctx, clock, validator, offers, r, services)
	if err != nil {
		return nil, frozenBids{}, err
	}
	id, err := o.AuctionID()
	if err != nil {
		return nil, frozenBids{}, err
	}
	// Resolve every required parent key once. A local read failure leaves
	// the decision unknown and must never exclude just that bidder.
	keys := make(map[uint64]protocol.SigningKey)
	for _, e := range entries {
		index := e.Bid.SequencerIndex
		if _, ok := keys[index]; ok {
			continue
		}
		key, err := n.signingKey(n.Native.Members[index].Key)
		if err != nil {
			return nil, frozenBids{}, err
		}
		keys[index] = key
	}
	policy := n.SignaturePolicyAt(o.ExecutionTime)
	result := freezeBids(ctx, o, n.Native, entries, func(entry protocol.SignedBid) bool {
		b := entry.Bid
		return n.validateBid(&o, id, b, entry.Descriptor) == nil && protocol.VerifySignature(policy, protocol.BidSigning, &b, entry.Signature, keys[b.SequencerIndex]) == nil
	})
	if err := clock.WaitUntil(ctx, o.BidDeadline); err != nil {
		return nil, frozenBids{}, err
	}
	if !result.found && len(n.Native.ActiveSequencerIndices(o.OpenTime)) != 0 {
		telemetry.Log(ctx, slog.LevelWarn, "no valid bid from eligible sequencers, check connectivity and pricing", "height", o.Height, "attempt", o.Attempt, "parent", o.Parent.BlockID, "open_time", o.OpenTime)
	}
	if !result.found || clock.Now() > o.SelectionDeadline {
		return nil, frozenBids{}, validator.CloseAttempt(o.Height, attempt)
	}
	r.Winner = result.winner
	return services[rolesigner.ReceiptKey(r.Winner)], result, nil
}

func (n *Auction) SignOpen(ctx context.Context, clock Clock, s *rolesigner.Signer, attempt uint64) (o protocol.Open, sig protocol.NativeSignature, err error) {
	duty, err := s.AuctionDuty(n.Head.H+1, attempt)
	if err != nil {
		return
	}
	return n.signOpen(ctx, clock, s, attempt, duty.Open)
}

func (n *Auction) signOpen(ctx context.Context, clock Clock, s *rolesigner.Signer, attempt uint64, saved *protocol.Open) (o protocol.Open, sig protocol.NativeSignature, err error) {
	if saved != nil {
		o = *saved
		if _, err = n.ValidateOpen(o); err != nil {
			if errors.Is(err, errOpenMismatch) || errors.Is(err, errOpenByteLimit) || errors.Is(err, errOpenTime) {
				err = errors.Join(storage.ErrConflictingSigningIntent, err)
			}
			return
		}
	} else {
		c, buildErr := n.PrepareBuild(ctx, clock, s)
		if buildErr != nil {
			return o, nil, buildErr
		}
		o, err = c.AuctionOpen(attempt)
		if err != nil {
			return
		}
	}

	active, err := n.Native.Eligible(o.OpenTime)
	if err != nil {
		return o, nil, err
	}
	if len(active) == 0 {
		return o, nil, errors.New("auction requires an eligible sequencer")
	}
	if n.RequireAuctionKeys != nil {
		if err = n.RequireAuctionKeys(); err != nil {
			return o, nil, err
		}
	}
	plan, err := n.PublicPlan(o.PublicationPlan)
	if err != nil {
		return
	}
	if n.PinSource != nil {
		if err = n.PinSource(o); err != nil {
			return
		}
	}
	sig, err = s.SignOpen(ctx, &o, plan)
	return
}

// ErrSelectionRecovery prevents a fresh decision when the original duty cannot be reconstructed.
var ErrSelectionRecovery = errors.New("cannot recover stored selection")

var ErrSafetyHalt = errors.New("safety halt: conflicting authenticated history")

// Produce resumes a saved Open or chooses a source at the new context’s OpenTime.
func (n *Auction) Produce(ctx context.Context, clock Clock, validator *rolesigner.Signer, offers []Offer) ([]byte, error) {
	attempt, err := validator.ActiveAttempt(n.Head.H+1, protocol.FirstAttempt)
	if err != nil {
		return nil, err
	}
	duty, err := validator.AuctionDuty(n.Head.H+1, attempt)
	if errors.Is(err, storage.ErrInterruptedBidIntake) {
		return nil, closeIncompleteAttempt(validator, n.Head.H+1, attempt, err)
	}
	if err != nil {
		return nil, auctionSigningError(err)
	}
	if duty.Open == nil {
		buildCtx, end := telemetry.Start(ctx, "production", "context")
		c, err := n.PrepareBuild(buildCtx, clock, validator)
		end(telemetry.Result(err))
		if err != nil {
			return nil, err
		}
		active, err := n.Native.Eligible(c.OpenTime)
		if err != nil {
			return nil, err
		}
		if len(active) == 0 {
			if attempt != protocol.FirstAttempt {
				return nil, errors.New("clock precedes closed auction")
			}
			validatorCtx, finish := telemetry.Start(ctx, "production", "validator")
			raw, err := n.produceValidator(validatorCtx, clock, validator, c)
			finish(telemetry.Result(err))
			if err != nil && ctx.Err() == nil {
				telemetry.Log(ctx, slog.LevelWarn, "validator build failed", "height", c.Height, "open_time", c.OpenTime, "result", telemetry.Result(err))
			}
			return raw, err
		}
		o, err := c.AuctionOpen(attempt)
		if err != nil {
			return nil, err
		}
		duty.Open = &o
	} else if n.OnRecovery != nil {
		purpose := protocol.OpenSigning
		if duty.Selection != nil {
			purpose = protocol.SelectionSigning
		}
		n.OnRecovery(purpose)
	}
	return n.produceAuction(ctx, clock, validator, offers, attempt, duty)
}

func (n *Auction) produceAuction(ctx context.Context, clock Clock, validator *rolesigner.Signer, offers []Offer, attempt uint64, duty rolesigner.AuctionDuty) ([]byte, error) {
	var r protocol.AuctionRecord
	observedAt, err := n.run(ctx, clock, validator, offers, &r, attempt, duty)
	if err != nil {
		return nil, err
	}
	o := r.Open
	if err = clock.WaitUntil(ctx, max(o.ExecutionTime, n.Head.Time+o.Pacing)); err != nil {
		return nil, err
	}
	r.DAGasPrice = n.DAPrice()
	r.Decision.DecisionWindowStart = r.Recovery.WindowStart(r.Selection)
	r.Header.Time = clock.Now()
	if r.Header.Time < observedAt {
		return nil, errors.New("result clock precedes delivery judgment")
	}
	verifyCtx, end := telemetry.Start(ctx, "auction", "verify")
	native, c, body, err := n.Evaluate(verifyCtx, &r.Record)
	end(telemetry.Result(err))
	// Live deliveries must pass the availability check before the receipt
	// is committed. At evaluation the judgment can no longer be replaced.
	if errors.Is(err, protocol.ErrKeyRevealUnavailable) {
		return nil, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	if err != nil {
		return nil, err
	}
	stamped := clock.Now()
	if stamped < r.Header.Time {
		return nil, errors.New("clock moved backwards during decision verification")
	}
	switch {
	case len(r.OriginalInput) == 0:
		r.Header.Kind = uint8(protocol.NoReveal)
		if stamped != r.Header.Time {
			native, err = n.Native.ApplyDiscipline(r.Winner.Bid.SequencerIndex, r.Winner.Bid.Amount, stamped, protocol.NoReveal)
			if err != nil {
				return nil, err
			}
		}
	case body.Predicate != 0:
		r.Header.Kind = uint8(protocol.InvalidPayload)
	default:
		r.Header.Kind = uint8(protocol.Normal)
	}
	r.Decision = body
	if body.Predicate == InvalidCandidateSSZ || body.Predicate == InvalidTransactionCount {
		r.KeyRevealWitnesses = nil
	}
	if fault, _ := body.KeyRevealFault(); fault != nil {
		count := int(fault.Index)
		if fault.Stage >= protocol.KeyRevealFaultPublicKey {
			count++
		}
		r.KeyRevealWitnesses = r.KeyRevealWitnesses[:count]
	}
	r.Header, err = n.Finalize(&r.Record, native, c, body, stamped)
	if err != nil {
		return nil, err
	}
	winningKey, err := n.signingKey(n.Native.Members[r.Winner.Bid.SequencerIndex].Key)
	if err != nil {
		return nil, err
	}
	r.SignerKeys = []protocol.SigningKey{winningKey, validator.Key()}
	r.Signature, err = validator.SignResult(ctx, &r.Record, r.Recovery.RecoveryRound)
	if err != nil {
		return nil, err
	}
	return protocol.MarshalSSZ(&r.Record)
}

// RecoverResult revalidates and completes the exact result reserved in the signer's journal.
func (n *Auction) RecoverResult(ctx context.Context, s *rolesigner.Signer) ([]byte, error) {
	if s.Key().Record(protocol.NetworkInstanceID(n.Image.NetworkInstanceID())) != n.Native.ValidatorKey {
		return nil, errors.New("incorrect result signer")
	}
	sealed, materials, err := s.Intent(n.Head.H+1, protocol.ResultSigning)
	if err != nil || sealed == nil {
		return nil, err
	}
	intent, err := rolesigner.DecodeResultMaterials(sealed, materials)
	if err != nil {
		return nil, err
	}
	r := &intent.Record
	// Replay uses local keys. Check the openings carried in the recovered
	// record too, before returning bytes to peers or installation.
	network := protocol.NetworkInstanceID(n.Image.NetworkInstanceID())
	var bidder protocol.KeyRecord
	if r.Validator == nil {
		if n.RequireAuctionKeys != nil {
			if err := n.RequireAuctionKeys(); err != nil {
				return nil, err
			}
		}
		bidder = n.Native.Members[r.Winner.Bid.SequencerIndex].Key
	}
	if err := r.ValidateSignerKeys(network, bidder, n.Native.ValidatorKey); err != nil {
		return nil, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	native, c, body, err := n.Evaluate(ctx, r)
	if err != nil {
		if _, invalid := errors.AsType[invalidDecision](err); invalid {
			return nil, errors.Join(storage.ErrConflictingSigningIntent, err)
		}
		return nil, err
	}
	h, err := n.Finalize(r, native, c, body, r.Header.Time)
	if err != nil {
		return nil, err
	}
	if h != r.Header || !body.Equal(r.Decision) {
		return nil, errors.Join(storage.ErrConflictingSigningIntent, errors.New("sealed result differs from replay"))
	}
	r.Signature, err = s.SignResult(ctx, r, intent.Recovery.RecoveryRound)
	if err != nil {
		return nil, err
	}
	return protocol.MarshalSSZ(r)
}
