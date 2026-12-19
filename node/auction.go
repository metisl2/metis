package node

import (
	"bytes"
	"context"
	"errors"
	"log/slog"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

func (n *Node) open(start, attempt uint64) (protocol.Open, error) {
	parent := n.CurrentHeader()
	if parent == nil {
		return protocol.Open{}, errors.New("execution parent unavailable")
	}
	if err := n.native.Execution.Validate(parent.GasLimit); err != nil {
		return protocol.Open{}, err
	}
	return consensus.Open(n.head, n.native.ValidatorKey, n.image, parent, n.source.parentRoot, start, attempt, n.native.Execution.MaxCandidateBytes)
}

func (n *Node) Produce(ctx context.Context, clock consensus.Clock, validator, sequencer *rolesigner.Signer, input protocol.Input, witnesses ...protocol.KeyRevealSidecar) ([]byte, error) {
	key := sequencer.Key().Record(protocol.NetworkInstanceID(n.image.NetworkInstanceID()))
	for index, member := range n.native.Members {
		if member.Key == key {
			return n.ProduceAuction(ctx, clock, validator, []consensus.Offer{{Index: index, Signer: sequencer, Input: input, KeyRevealWitnesses: witnesses}})
		}
	}
	return nil, errors.New("unknown sequencer signer")
}

func (n *Node) ProduceAuction(ctx context.Context, clock consensus.Clock, validator *rolesigner.Signer, offers []consensus.Offer) ([]byte, error) {
	return n.withProductionRecovery(ctx, validator, func() ([]byte, error) {
		return n.auction().Produce(ctx, clock, validator, offers)
	})
}

// ResumeSignedResult recovers a completed signature without initiating a
// signing request or an auction. The caller imports the returned record.
func (n *Node) ResumeSignedResult(ctx context.Context, validator *rolesigner.Signer) ([]byte, error) {
	if signed, err := validator.HasSignedResult(n.head.H + 1); err != nil || !signed {
		return nil, err
	}
	return n.withProductionRecovery(ctx, validator, nil)
}

func (n *Node) withProductionRecovery(ctx context.Context, validator *rolesigner.Signer, start func() ([]byte, error)) (raw []byte, err error) {
	if n.halted {
		return nil, consensus.ErrSafetyHalt
	}
	if err := n.requireActivePublicKeys(); err != nil {
		return nil, err
	}
	validator.Coordinator().Lock()
	defer validator.Coordinator().Unlock()
	defer func() {
		if errors.Is(err, storage.ErrConflictingSigningIntent) || errors.Is(err, storage.ErrInvalidStoredSignature) ||
			errors.Is(err, consensus.ErrBidIntakeUnresolved) || errors.Is(err, consensus.ErrSelectionRecovery) ||
			errors.Is(err, rolesigner.ErrSelectionUnresolved) || errors.Is(err, rolesigner.ErrSigningResponseUnknown) {
			// Preserve the journal and stop live duties without manufacturing
			// conflicting history evidence.
			n.markHalted()
			raw, err = nil, errors.Join(consensus.ErrSafetyHalt, err)
		}
	}()
	if validator.Key().Record(protocol.NetworkInstanceID(n.image.NetworkInstanceID())) != n.native.ValidatorKey {
		return nil, errors.New("wrong validator")
	}
	if err := n.CheckSigningHistory(validator); err != nil {
		// Preserve auction recovery semantics when the schedule scan finds
		// a broken Open before AuctionDuty runs. Other history errors retain
		// their own classifications, including retryable archive failures.
		if errors.Is(err, rolesigner.ErrOpenRecovery) {
			return nil, errors.Join(consensus.ErrSelectionRecovery, err)
		}
		return nil, err
	}
	saved, err := n.resumeProduction(ctx, validator)
	if err != nil || saved != nil || start == nil {
		return saved, err
	}
	return start()
}

func (n *Node) resumeProduction(ctx context.Context, validator *rolesigner.Signer) ([]byte, error) {
	// A partially installed record already owns this height, including when it
	// arrived through historical import. Resolve it before issuing any new intent.
	raw, err := storage.PendingRecord(n.cl)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			return nil, err
		}
		if err = validator.CheckInstalledDecision(r); err != nil {
			return nil, err
		}
		sealed, err := n.RecoverResult(ctx, validator)
		if err != nil {
			return nil, err
		}
		// Import compares any signed retry with the pending canonical record and
		// installs the exact bytes already reserved by the joint commit.
		if sealed == nil {
			sealed = raw
		}
		if err = n.Import(ctx, sealed); err != nil {
			return nil, err
		}
		return raw, nil
	}
	return n.RecoverResult(ctx, validator)
}

// RecoverResult resumes the frozen production intent for the next height, including its
// original T_cons. It never consults a clock or substitutes fresh transaction bytes.
func (n *Node) RecoverResult(ctx context.Context, s *rolesigner.Signer) ([]byte, error) {
	if n.halted {
		return nil, consensus.ErrSafetyHalt
	}
	if err := n.requireActivePublicKeys(); err != nil {
		return nil, err
	}
	// A verified Notice can survive in the node database even when this
	// signer cannot account for it. Fence production and result recovery
	// before creating or completing any signing request for this height.
	latest, err := storage.LatestAuthorization(n.cl, n.head.H+1)
	if err != nil {
		return nil, err
	}
	if latest != nil {
		round := latest.Recovery.RecoveryRound
		body, _, err := s.Intent(latest.Open.Open.Height, protocol.NoticeSigning, round)
		if err != nil {
			return nil, err
		}
		want, err := protocol.MarshalSSZ(&latest.Recovery.Notice.Notice)
		if err != nil {
			return nil, err
		}
		if body == nil {
			sealed, _, err := s.Intent(latest.Open.Open.Height, protocol.ResultSigning)
			if err != nil {
				return nil, err
			}
			if sealed == nil {
				return nil, errors.New("signer has not reconciled the verified recovery Notice")
			}
		}
		if !bytes.Equal(body, want) {
			return nil, errors.Join(storage.ErrConflictingSigningIntent, errors.New("stored intent differs from verified recovery Notice"))
		}
	}
	return n.round().RecoverResult(ctx, s)
}

// ImportLive additionally applies the receiver's PBTS window before first propagation.
// Historical replay imports keep their original time and have no wall-clock dependency.
func (n *Node) ImportLive(ctx context.Context, data []byte, received uint64) error {
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		return err
	}
	if err := consensus.CheckReceiptTime(r.Header.Time, received); err != nil {
		return err
	}
	return n.Import(ctx, data)
}

func (n *Node) round() consensus.Round {
	keys := storage.NewPublicKeyStore(n.cl, protocol.NetworkInstanceID(n.image.NetworkInstanceID()))
	return consensus.Round{
		Head: n.head, Native: n.native, Image: n.image, Chain: n,
		Planned: n.planned, ParentPublication: n.source.parentRoot, Published: n.source.parent, AppliedPublication: n.source.applied,
		Frozen: n.frozen, CollectWitness: true, OpenCandidateState: n.openCandidateState,
		PublicKey: func(ref protocol.KeyRecord) ([]byte, error) {
			return keys.Get(ref.Algorithm, ref.KeyID)
		},
	}
}

func (n *Node) verify(ctx context.Context, r *protocol.Record) (transition, error) {
	result, err := n.verificationRound().Verify(ctx, r)
	if err != nil {
		return transition{}, err
	}
	return n.verifiedTransition(r.Open.PublicationPlan, result)
}

func (n *Node) verificationRound() consensus.Round {
	replay := *n
	parent := *n.native
	parent.Tree.Track()
	replay.native = &parent
	return replay.round()
}

func (n *Node) verifiedTransition(plan common.Hash, result consensus.VerifiedResult) (transition, error) {
	anchor, err := n.planned(plan)
	if err != nil {
		return transition{}, err
	}
	return transition{anchor, plan, result.Head, result.Native, result.Candidate}, nil
}

func (n *Node) auction() *consensus.Auction {
	return &consensus.Auction{
		Round: n.round(), Halted: n.halted,
		PrepareOpen: n.prepareOpen, PublicPlan: n.PublicPlan,
		Publish: n.publishAuction, PinSource: n.pinL1Source, AdmitDeliveryWindow: n.admitDeliveryWindow,
		HaltOnConflict: n.haltOnConflict, CheckSigningHistory: n.CheckSigningHistory,
	}
}

func (n *Node) BuildPoolBid(ctx context.Context, clock consensus.Clock, s *rolesigner.Signer, p consensus.TransactionSource, o protocol.Open, sig protocol.NativeSignature, index uint64, prices consensus.PoolBidPrices) (protocol.SignedBid, error) {
	if err := n.requireActivePublicKeys(); err != nil {
		return protocol.SignedBid{}, err
	}
	a := n.auction()
	a.KeyReveals = n.preferredKeyReveals(n.image.Schedule.Rules(o.ProtocolVersion).Enrollment)
	return a.BuildPoolBid(ctx, clock, s, p, o, sig, index, prices)
}

// RaisePoolBid explicitly reprices the prior signed candidate using the
// same transaction and reveal bytes. Duplicate Open delivery uses BuildPoolBid.
func (n *Node) RaisePoolBid(ctx context.Context, clock consensus.Clock, s *rolesigner.Signer, o protocol.SignedOpen, prior protocol.SignedBid, amount uint64, prices consensus.PoolBidPrices) (protocol.SignedBid, error) {
	var zero protocol.SignedBid
	if err := n.VerifyOpenEnvelope(&o); err != nil {
		return zero, err
	}
	if err := n.CheckSigningHistory(s); err != nil {
		return zero, err
	}
	a := n.auction()
	id, err := o.Open.AuctionID()
	if err != nil {
		return zero, err
	}
	if err = a.ValidateEntry(&o.Open, id, prior); err != nil {
		return zero, err
	}
	if amount <= prior.Bid.Amount {
		return zero, errors.New("bid update must increase amount")
	}
	if prices.Mode != "fixed" {
		return zero, errors.New("bid updates require fixed pricing")
	}
	index := prior.Bid.SequencerIndex
	limit := prices.BidLimitGwei(n.native, index)
	if amount > limit {
		telemetry.Log(ctx, slog.LevelInfo, "bid update exceeds local limit", "height", o.Open.Height, "attempt", o.Open.Attempt, "bid_balance_gwei", n.native.Members[index].BidBalanceGwei, "bid_reserve_gwei", prices.BidReserveGwei, "bid_limit_gwei", limit, "requested_gwei", amount, "bid_gwei", prior.Bid.Amount)
		return zero, errors.New("bid update exceeds local limit")
	}
	for quote, err := range s.BidIntentQuotes(o.Open.Height, o.Open.Attempt) {
		if err != nil {
			return zero, err
		}
		if quote > prior.Bid.Amount {
			return zero, errors.New("superseded bid")
		}
	}
	body, raw, err := s.Intent(o.Open.Height, protocol.BidSigning, o.Open.Attempt, prior.Bid.Amount)
	if err != nil {
		return zero, err
	}
	var saved protocol.Bid
	if protocol.UnmarshalSSZ(&saved, body) != nil || saved != prior.Bid {
		return zero, errors.New("missing prior bid intent")
	}
	delivery, err := protocol.DecodeCandidateDelivery(raw, prior.Descriptor)
	if err != nil {
		return zero, err
	}
	var input protocol.Input
	if err = protocol.UnmarshalSSZ(&input, delivery.OriginalInput); err != nil {
		return zero, err
	}
	input.BidGwei = amount
	r := protocol.AuctionRecord{Open: o.Open, OpenSignature: o.Signature}
	if err = a.SignBid(ctx, clock, s, &r, index, input, delivery.KeyRevealWitnesses...); err != nil {
		return zero, err
	}
	telemetry.Log(ctx, slog.LevelInfo, "signed bid update", "height", o.Open.Height, "attempt", o.Open.Attempt, "bid_balance_gwei", n.native.Members[index].BidBalanceGwei, "bid_reserve_gwei", prices.BidReserveGwei, "bid_limit_gwei", limit, "bid_gwei", r.Winner.Bid.Amount)
	return r.Winner, nil
}

func (n *Node) SelectedInput(s *rolesigner.Signer, r *protocol.AuctionRecord, plan []byte, index uint64) ([]byte, error) {
	if err := n.requireActivePublicKeys(); err != nil {
		return nil, err
	}
	return n.auction().SelectedInput(s, r, plan, index)
}
func (n *Node) Transactions(pool consensus.TransactionSource, o protocol.Open, index uint64) ([][]byte, error) {
	return n.auction().Transactions(pool, o, index)
}

// VerifyOpenEnvelope checks the signed auction context before fetching its witness.
func (n *Node) VerifyOpenEnvelope(o *protocol.SignedOpen) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	round := n.round()
	if _, err := round.ValidateOpenEnvelope(o.Open); err != nil {
		return err
	}
	return round.VerifyOpen(o)
}
