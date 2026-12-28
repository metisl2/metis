package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

func (n *Node) Produce(ctx context.Context, clock consensus.Clock, validator, sequencer *rolesigner.Signer, input protocol.Quote, witnesses ...protocol.KeyRevealSidecar) ([]byte, error) {
	key := sequencer.Key().Record(protocol.NetworkInstanceID(n.image.NetworkInstanceID()))
	for index, member := range n.native.Members {
		if member.Key == key {
			return n.ProduceBlock(ctx, clock, validator, Production{Offers: []consensus.Offer{{Index: index, Signer: sequencer, Input: input, KeyRevealWitnesses: witnesses}}})
		}
	}
	return nil, errors.New("unknown sequencer signer")
}

// Production supplies resources for one attempt. BeforeOpen authorizes only
// a fresh build. OnRecovery observes a saved auction after journal validation.
type Production struct {
	Offers          []consensus.Offer
	Pool            consensus.TransactionSource
	BeforeOpen      func() error
	OnRecovery      func(protocol.SigningPurpose)
	OnPublicAuction func(protocol.PublicAuction)
}

// ProduceBlock resolves prior duties before freezing the new production source.
func (n *Node) ProduceBlock(ctx context.Context, clock consensus.Clock, validator *rolesigner.Signer, p Production) ([]byte, error) {
	return n.withProductionRecovery(ctx, validator, func() ([]byte, error) {
		return p.auction(n).Produce(ctx, clock, validator, p.Offers)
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
	if _, err := n.PublicKey(n.native.ValidatorKey); err != nil {
		return nil, err
	}
	validator.Coordinator().Lock()
	defer validator.Coordinator().Unlock()
	defer func() {
		if errors.Is(err, rolesigner.ErrUnsignedConflict) {
			return
		}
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
		// The caller installs once. Preserve the exact bytes owned by the
		// outstanding commit even for an equivalent signature representation.
		if sealed != nil && !bytes.Equal(sealed, raw) {
			signed, err := protocol.DecodeRecord(sealed)
			if err != nil {
				return nil, err
			}
			if err = n.checkConflict(r, sealed, signed); err != nil {
				return nil, err
			}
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
	if _, err := n.PublicKey(n.native.ValidatorKey); err != nil {
		return nil, err
	}
	signed, err := s.HasSignedResult(n.head.H + 1)
	if err != nil {
		return nil, err
	}
	// A completed signature must be authenticated and compared as evidence.
	// Before issuing any new request, reconcile each observed authorization.
	if !signed {
		if err := n.checkRecoveryDuties(s); err != nil {
			return nil, err
		}
	}
	raw, err := n.auction().RecoverResult(ctx, s)
	if err != nil || raw == nil {
		return raw, err
	}
	result, err := protocol.DecodeRecord(raw)
	if err != nil {
		return nil, err
	}
	if err = n.checkRetainedResult(result); err != nil {
		return nil, err
	}
	return raw, nil
}

func (n *Node) checkRecoveryDuties(s *rolesigner.Signer) error {
	h := n.head.H + 1
	if n.observed != nil {
		// A verified successor rules out signing another decision. Only
		// recovery of an identical, already reserved Result can proceed.
		if err := checkObservedIntent(s, h, protocol.ResultSigning, &n.observed.Header); err != nil {
			return err
		}
	}
	if err := n.checkRecoveryNotice(s, h); err != nil {
		return err
	}
	observed, err := storage.ReadObservedAuction(n.cl, n.image.Schedule)
	if err != nil || observed == nil {
		return err
	}
	if err := checkObservedIntent(s, h, protocol.OpenSigning, &observed.Open, observed.Open.Attempt); err != nil {
		return err
	}
	if observed.Winner == nil {
		return nil
	}
	return checkObservedIntent(s, h, protocol.SelectionSigning, &observed.Selection)
}

func (n *Node) checkRecoveryNotice(s *rolesigner.Signer, h uint64) error {
	latest, err := storage.LatestAuthorization(n.cl, h, n.image.Schedule)
	if err != nil || latest == nil {
		return err
	}
	round := latest.Recovery.RecoveryRound
	body, _, err := s.Intent(h, protocol.NoticeSigning, round)
	if err != nil {
		return err
	}
	if body == nil {
		header, materials, err := s.Intent(h, protocol.ResultSigning)
		if err != nil {
			return err
		}
		if header == nil {
			return errors.New("signer has not reconciled the verified recovery Notice")
		}
		sealed, err := rolesigner.DecodeResultMaterials(header, materials)
		if err != nil {
			return err
		}
		// A Validator build never reserves a Notice. Its unsigned Result
		// must wait for reconciliation with the observed auction.
		if sealed.Record.Validator != nil {
			return rolesigner.ErrUnsignedConflict
		}
	}
	want, err := protocol.MarshalSSZ(&latest.Recovery.Notice.Notice)
	if err != nil {
		return err
	}
	if !bytes.Equal(body, want) {
		return errors.Join(storage.ErrConflictingSigningIntent, errors.New("stored intent differs from verified recovery Notice"))
	}
	return nil
}

func checkObservedIntent[T any](s *rolesigner.Signer, height uint64, purpose protocol.SigningPurpose, object *T, scope ...uint64) error {
	body, _, err := s.Intent(height, purpose, scope...)
	if err != nil {
		return err
	}
	expected, err := protocol.MarshalSSZ(object)
	if err != nil {
		return err
	}
	if !bytes.Equal(body, expected) {
		return fmt.Errorf("signer has not reconciled the verified %s", purpose)
	}
	return nil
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

func (n *installer) round() consensus.Round {
	return n.working().round()
}

func (n *workingState) round() consensus.Round {
	return consensus.Round{
		Head: n.head, Native: n.native, Image: n.image, Chain: executionHeaders{n.head, n.config, n.el, n.image.Execution.Number},
		Planned: n.planned, ParentPublication: n.source.parentRoot, Published: n.source.parent, AppliedPublication: n.source.applied,
		Frozen: n.frozen, Candidates: n.candidates, PublicKey: n.publicKey,
	}
}

func (n *Node) verify(ctx context.Context, r *protocol.Record) (transition, protocol.NativeReplay, error) {
	w := n.working()
	result, err := w.verificationRound().Verify(ctx, r)
	if err != nil {
		return transition{}, protocol.NativeReplay{}, err
	}
	next, err := w.transitionFrom(r.BuildContext().PublicationPlan, result.Successor)
	return next, result.Replay, err
}

func (n *workingState) verificationRound() consensus.Round {
	round := n.round()
	parent := *round.Native
	parent.Tree.Track()
	round.Native = &parent
	return round
}

func (n *workingState) transitionFrom(plan common.Hash, result consensus.Successor) (transition, error) {
	anchor, err := n.planned(plan)
	if err != nil {
		return transition{}, err
	}
	return transition{anchor: anchor, root: plan, head: result.Head, native: result.Native, effect: result.Execution}, nil
}

func (n *Node) auction() *consensus.Auction {
	return Production{}.auction(n)
}

func (p Production) auction(n *Node) *consensus.Auction {
	return &consensus.Auction{
		Round: n.fork().round(), Halted: n.halted, Pool: p.Pool,
		PrepareBuild: func(ctx context.Context, clock consensus.Clock, signer *rolesigner.Signer) (protocol.BuildContext, error) {
			return n.prepareBuild(ctx, clock, signer, p.BeforeOpen)
		},
		PublicPlan: n.PublicPlan, PinValidator: n.pinValidatorSource, RequireAuctionKeys: n.requireActivePublicKeys,
		LocalReveals: func(v protocol.ProtocolVersion) []protocol.KeyRevealSidecar {
			return n.preferredKeyReveals(n.image.Schedule.Rules(v).Enrollment)
		},
		OnRecovery: p.OnRecovery,
		Publish:    func(r *protocol.AuctionRecord) { n.publishAuction(r, p.OnPublicAuction) },
		PinSource:  n.pinL1Source, AdmitDeliveryWindow: n.admitDeliveryWindow,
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
	var input protocol.CandidateInput
	if err = protocol.UnmarshalSSZ(&input, delivery.OriginalInput); err != nil {
		return zero, err
	}
	quote := protocol.Quote{BidGwei: amount, CandidateInput: input}
	r := protocol.AuctionRecord{Open: o.Open, OpenSignature: o.Signature}
	if err = a.SignBid(ctx, clock, s, &r, index, quote, delivery.KeyRevealWitnesses...); err != nil {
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
