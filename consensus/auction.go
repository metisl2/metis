package consensus

import (
	"bytes"
	"context"
	"errors"
	"math"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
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
type Deliver func(context.Context, protocol.SignedSelection, protocol.DecisionRecovery) (Delivery, error)

// DirectDelivery supplies the authenticated plan, service window and durable receipt handlers.
type DirectDelivery struct {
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
	Bid(context.Context, protocol.Open, protocol.NativeSignature, func(func() (protocol.SignedBid, error)) error) error
	Reveal(context.Context, DirectDelivery) (*protocol.CircuitWindow, error)
}
type Offer struct {
	Direct             DirectOffer
	Submit             Submit
	Deliver            Deliver
	Index              uint64
	Signer             *rolesigner.Signer
	Input              protocol.Input
	KeyRevealWitnesses []protocol.KeyRevealSidecar
}

// Auction binds a round to the node operations needed for active signing and delivery.
type Auction struct {
	KeyReveals []protocol.KeyRevealSidecar
	Round
	PrepareOpen         func(context.Context, Clock, *rolesigner.Signer, uint64) (protocol.Open, error)
	PublicPlan          func(common.Hash) ([]byte, error)
	PinSource           func(protocol.Open) error
	Publish             func(*protocol.AuctionRecord)
	HaltOnConflict      func([]byte) error
	CheckSigningHistory func(*rolesigner.Signer) error
	Halted              bool
}

func (n *Auction) SignBid(ctx context.Context, clock Clock, sequencer *rolesigner.Signer, r *protocol.AuctionRecord, index uint64, input protocol.Input, witnesses ...protocol.KeyRevealSidecar) error {
	o := r.Open
	if err := verifyRoundSignature(n.Round, protocol.OpenSigning, &o, r.OpenSignature, n.Native.ValidatorKey); err != nil {
		return err
	}
	stored, original, err := sequencer.Intent(o.Height, protocol.BidSigning, o.Attempt, input.BidGwei)
	if err != nil {
		return err
	}
	if stored != nil {
		var delivery protocol.CandidateDelivery
		if err = protocol.UnmarshalSSZ(&delivery, original); err != nil {
			return err
		}
		witnesses = delivery.KeyRevealWitnesses
		if err = protocol.UnmarshalSSZ(&input, delivery.OriginalInput); err != nil {
			return err
		}
	}
	size, err := protocol.SizeSSZ(&input)
	if err != nil {
		return err
	}
	if size > MaxCandidateBytes {
		return errors.New("input exceeds frozen bound")
	}
	r.OriginalInput, err = protocol.MarshalSSZ(&input)
	if err != nil {
		return err
	}

	transition, err := n.PreExecuteNormal(ctx, &o, index, &input, witnesses...)
	if err != nil {
		return err
	}
	auctionID, err := o.AuctionID()
	if err != nil {
		return err
	}
	r.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, r.OriginalInput)
	r.Winner.Bid = protocol.Bid{SequencerKeyID: n.Native.Members[index].Key.KeyID, AuctionID: auctionID, SequencerIndex: index, Amount: input.BidGwei, Payload: protocol.PayloadCommitment(protocol.Hash(auctionID), r.Winner.Descriptor, nil), ExecutionHash: transition.Execution.Block.Hash()}
	if stored == nil {
		a, err := n.Planned(o.PublicationPlan)
		if err != nil {
			return err
		}
		if err = sequencer.Confirm(ctx, a); err != nil {
			return err
		}
	}
	if n.PinSource != nil {
		if err := n.PinSource(o); err != nil {
			return err
		}
	}
	original, err = protocol.MarshalSSZ(&protocol.CandidateDelivery{OriginalInput: r.OriginalInput, KeyRevealWitnesses: witnesses})
	if err != nil {
		return err
	}
	r.Winner.Signature, err = sequencer.SignBid(ctx, &o, &r.Winner.Bid, original, clock)
	if err != nil {
		return err
	}
	return nil
}

func (n *Auction) run(ctx context.Context, clock Clock, validator *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord) (uint64, error) {
	attempt, err := validator.ActiveAttempt(n.Head.H+1, protocol.FirstAttempt)
	if err != nil {
		return 0, err
	}
	openCtx, end := telemetry.Start(ctx, "auction", "open")
	r.Open, r.OpenSignature, err = n.SignOpen(openCtx, clock, validator, attempt)
	end(telemetry.Result(err))
	if err != nil {
		return 0, err
	}
	telemetry.Auction(ctx, r.Open.Height, r.Open.Attempt)
	n.Publish(r)
	o := r.Open
	if _, materials, err := validator.Intent(o.Height, protocol.SelectionSigning); err != nil {
		return 0, err
	} else if materials != nil {
		selected, err := protocol.DecodeRecord(materials)
		if err != nil {
			return 0, err
		}
		if selected.Open != r.Open {
			return 0, errors.New("stored selection differs from signed open")
		}
		r.Record = *selected
	} else {
		bidCtx, finish := telemetry.Start(ctx, "auction", "bid")
		selectedOffer, err := n.freezeAttempt(bidCtx, clock, validator, offers, r)
		result := telemetry.Result(err)
		if errors.Is(err, rolesigner.ErrAttemptClosed) {
			result = "rejected"
		}
		finish(result)
		if err != nil {
			return 0, err
		}
		if selectedOffer != nil {
			offers = []Offer{*selectedOffer}
		}
	}
	if err := n.Admit(&r.Record); err != nil {
		return 0, err
	}
	selectionCtx, end := telemetry.Start(ctx, "auction", "selection")
	r.Selection, r.SelectionSignature, err = n.signSelection(selectionCtx, clock, validator, r)
	end(telemetry.Result(err))
	if err != nil {
		return 0, err
	}
	n.Publish(r)
	return n.deliver(ctx, clock, validator, offers, r)
}

func (n *Auction) freezeAttempt(ctx context.Context, clock Clock, validator *rolesigner.Signer, offers []Offer, r *protocol.AuctionRecord) (*Offer, error) {
	services := make(map[bidReceiptKey]*Offer)
	o := r.Open
	attempt := o.Attempt
	var entries []protocol.SignedBid
	var err error
	if len(offers) > 0 && offers[0].Direct != nil {
		entries, err = collectDirect(ctx, clock, validator, offers, r)
	} else {
		entries, err = n.collectBids(ctx, clock, validator, offers, r, services)
	}
	if err != nil {
		return nil, err
	}
	id, err := o.AuctionID()
	if err != nil {
		return nil, err
	}
	ordered := freezeBids(entries, func(entry protocol.SignedBid) bool { return n.ValidateEntry(&o, id, entry) == nil })
	if err := clock.WaitUntil(ctx, o.BidDeadline); err != nil {
		return nil, err
	}
	if len(ordered) == 0 || clock.Now() > o.SelectionDeadline {
		return nil, validator.CloseAttempt(o.Height, attempt)
	}
	w := ordered[0]
	r.Winner = w
	return services[receiptKey(w)], nil
}

func (n *Auction) SignOpen(ctx context.Context, clock Clock, s *rolesigner.Signer, attempt uint64) (o protocol.Open, sig protocol.NativeSignature, err error) {
	saved, _, err := s.Intent(n.Head.H+1, protocol.OpenSigning, attempt)
	if err != nil {
		return
	}
	if saved != nil {
		if err = protocol.UnmarshalSSZ(&o, saved); err != nil {
			return
		}
		if err = n.ValidateOpen(o); err != nil {
			return
		}

	} else {
		o, err = n.PrepareOpen(ctx, clock, s, attempt)
		if err != nil {
			return
		}
	}

	if attempt > protocol.FirstAttempt {
		original, _, readErr := s.Intent(o.Height, protocol.OpenSigning, protocol.FirstAttempt)
		if readErr != nil {
			err = readErr
			return
		}
		var first protocol.Open
		if err = protocol.UnmarshalSSZ(&first, original); err != nil {
			return
		}
		if first.HeightContext != o.HeightContext {
			err = errors.New("attempt differs from frozen height context")
			return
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

func (n *Auction) signSelection(ctx context.Context, clock Clock, s *rolesigner.Signer, r *protocol.AuctionRecord) (sel protocol.Selection, sig protocol.NativeSignature, err error) {
	saved, _, err := s.Intent(r.Open.Height, protocol.SelectionSigning)
	if err != nil {
		return
	}
	now := clock.Now()
	if saved != nil {
		if err = protocol.UnmarshalSSZ(&sel, saved); err != nil {
			return
		}
		now = sel.SignedTime
	} else if now > r.Open.SelectionDeadline {
		// Revalidating the winning bid may have used the remaining window.
		err = s.CloseAttempt(r.Open.Height, r.Open.Attempt)
		return
	}
	sel, err = n.Selection(&r.Record, now)
	if err != nil {
		return
	}
	r.Selection = sel

	materials, err := protocol.MarshalSSZ(&r.Record)
	if err != nil {
		return
	}
	sig, err = s.SignSelection(ctx, &r.Open, &sel, materials, clock)
	return
}

var ErrSafetyHalt = errors.New("safety halt: conflicting authenticated history")

// Produce runs a fresh auction after the node has reconciled pending installation and signed history.
func (n *Auction) Produce(ctx context.Context, clock Clock, validator *rolesigner.Signer, offers []Offer) ([]byte, error) {
	var r protocol.AuctionRecord
	observedAt, err := n.run(ctx, clock, validator, offers, &r)
	if err != nil {
		return nil, err
	}
	o := r.Open
	if err = clock.WaitUntil(ctx, max(o.ExecutionTime, n.Head.Time+o.Pacing)); err != nil {
		return nil, err
	}
	r.Header.Time = clock.Now()
	if r.Header.Time < observedAt {
		return nil, errors.New("result clock precedes delivery judgment")
	}
	verifyCtx, end := telemetry.Start(ctx, "auction", "verify")
	native, c, body, err := n.Evaluate(verifyCtx, &r.Record)
	end(telemetry.Result(err))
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
			native, err = n.Native.ApplyDiscipline(r.Winner.Bid.SequencerIndex, stamped, protocol.NoReveal)
			if err != nil {
				return nil, err
			}
		}
	case body.Predicate != 0:
		r.Header.Kind = uint8(protocol.InvalidPayload)
	default:
		r.Header.Kind = uint8(protocol.Normal)
	}
	r.Body = body
	if body.Predicate == InvalidCandidateSSZ {
		r.KeyRevealWitnesses = nil
	}
	if fault := body.Recovery.KeyRevealFault; fault != nil {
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
	materials, err := protocol.MarshalSSZ(&r.Record)
	if err != nil {
		return nil, err
	}
	profile, _ := n.Image.ProfilesAt(n.Head.H + 1)
	r.Signature, err = validator.SignResult(ctx, &r.Header, profile, materials)
	if err != nil {
		return nil, err
	}
	return protocol.MarshalSSZ(&r.Record)
}

// RecoverResult revalidates and completes the exact result reserved in the signer's journal.
func (n Round) RecoverResult(ctx context.Context, s *rolesigner.Signer) ([]byte, error) {
	if s.Key().Record(protocol.NetworkInstanceID(n.Image.ConsensusProfile().Instance)) != n.Native.ValidatorKey {
		return nil, errors.New("incorrect result signer")
	}
	sealed, materials, err := s.Intent(n.Head.H+1, protocol.ResultSigning)
	if err != nil || sealed == nil {
		return nil, err
	}
	r, err := protocol.DecodeRecord(materials)
	if err != nil {
		return nil, err
	}
	round := r.Body.Recovery.DecisionRecoveryRound
	if err = s.CheckDeliveryHistory(r, round, true); err != nil {
		return nil, err
	}
	if round < math.MaxUint64 {
		future, _, err := s.Intent(r.Open.Height, protocol.NoticeSigning, round+1)
		if err != nil {
			return nil, err
		}
		if future != nil {
			return nil, errors.New("sealed result conflicts with higher recovery intent")
		}
	}
	header, err := protocol.MarshalSSZ(&r.Header)
	if err != nil || !bytes.Equal(header, sealed) {
		return nil, errors.New("signing intent differs from materials")
	}
	native, c, body, err := n.Evaluate(ctx, r)
	if err != nil {
		return nil, err
	}
	h, err := n.Finalize(r, native, c, body, r.Header.Time)
	if err != nil {
		return nil, err
	}
	if h != r.Header || !SameBody(body, r.Body) {
		return nil, errors.New("sealed result differs from replay")
	}
	profile, _ := n.Image.ProfilesAt(n.Head.H + 1)
	r.Signature, err = s.SignResult(ctx, &h, profile, materials)
	if err != nil {
		return nil, err
	}
	return protocol.MarshalSSZ(r)
}
