// Package signer persists signing obligations and responses for a single operator.
package signer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// NativeSigningKey maps the backend capability to the active native algorithm ID.
func NativeSigningKey(backend signing.Key) (protocol.SigningKey, error) {
	if backend == nil || !slices.Contains(backend.SupportedAlgorithms(), signing.MLDSA65) {
		return protocol.SigningKey{}, protocol.ErrUnsupportedSignatureAlgorithm
	}
	return protocol.SigningKey{Algorithm: protocol.MLDSA65Algorithm, PublicKey: backend.PublicKey()}, nil
}

type FinalizedSource interface {
	Confirm(context.Context, l1source.Anchor) error
}

// Signer stores exact intents and responses independently of either application database.
type Signer struct {
	schedule              protocol.Schedule
	coordinator           sync.Mutex
	checked               protocol.Head
	retirement            SigningRetirement
	retiredThrough        atomic.Uint64
	retirementVerified    bool
	journalOwner          *journalIdentity
	retirementCommitError error
	historyError          error
	source                FinalizedSource
	mu                    sync.Mutex
	db                    ethdb.KeyValueStore
	backend               signing.Key
	pendingRemote         bool
	publicKey             protocol.SigningKey
	OnSigningStage        func(protocol.SigningPurpose, string)
	// SigningGuard is installed before the signer begins serving requests.
	SigningGuard func() error
}

func Open(dir string, backend signing.Key, key protocol.SigningKey, source FinalizedSource, schedule protocol.Schedule) (*Signer, error) {
	if source == nil {
		return nil, errors.New("independent finalized source required")
	}
	if actual, err := NativeSigningKey(backend); err != nil || !actual.Equal(key) {
		return nil, errors.New("signing backend does not match operator public key")
	}
	db, err := storage.OpenSignerJournal(dir)
	if err != nil {
		return nil, err
	}
	pending, err := storage.PendingRemoteSigning(db)
	if err != nil || pending {
		_ = db.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrSigningResponseUnknown
	}
	s := &Signer{schedule: schedule, db: db, backend: backend, publicKey: key.Clone(), source: source}
	if err := s.loadRetirement(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Signer) Close() error { return s.db.Close() }

type Clock interface{ Now() uint64 }

type deadline struct {
	clock Clock
	end   uint64
}

func (s *Signer) SignOpen(ctx context.Context, o *protocol.Open, plan []byte) (protocol.NativeSignature, error) {
	sig, _, err := seal(ctx, s, o.NetworkInstanceID, o.Context(), o.Attempt, o.Parent.BlockID, o.Height, protocol.OpenSigning, o, nil, nil, func(_ storage.SigningSlot, _ []byte) ([]byte, error) {
		// Under the same lock as reservation, only replay the Open of an
		// existing height-wide duty, even for callers outside the coordinator.
		duty, err := s.auctionDuty(o.Height, o.Attempt)
		if err != nil {
			return nil, err
		}
		if result, _, err := s.Intent(o.Height, protocol.ResultSigning); err != nil {
			return nil, err
		} else if result != nil && duty.Open == nil {
			return nil, storage.ErrConflictingSigningIntent
		}
		if duty.Open != nil && *duty.Open != *o {
			return nil, storage.ErrConflictingSigningIntent
		}
		// Time and rules belong to the Attempt. A retry cannot replace
		// the authenticated parent or the original signing authority.
		if o.Attempt > protocol.FirstAttempt {
			previous, _, err := s.readOpen(o.Height, o.Attempt-1)
			if err != nil {
				return nil, err
			}
			if previous == nil {
				return nil, storage.ErrConflictingSigningIntent
			}
			if previous.OpenTime > o.OpenTime {
				return nil, errors.New("clock precedes previous attempt")
			}
			first, _, err := s.readOpen(o.Height, protocol.FirstAttempt)
			if err != nil {
				return nil, err
			}
			if first == nil || first.Parent != o.Parent || first.NetworkInstanceID != o.NetworkInstanceID ||
				first.ValidatorKeyID != o.ValidatorKeyID || first.MaxCandidateBytes != o.MaxCandidateBytes {
				return nil, errors.Join(storage.ErrConflictingSigningIntent, errors.New("attempt differs from first open parent or validator"))
			}
		}
		return plan, nil
	}, o.Attempt)
	return sig, err
}

func (s *Signer) SignBid(ctx context.Context, o *protocol.Open, plan []byte, b *protocol.Bid, original []byte, clock Clock) (protocol.NativeSignature, error) {
	saved := &storage.BidOpen{Open: *o, Plan: plan}
	sig, _, err := seal(ctx, s, o.NetworkInstanceID, o.Context(), o.Attempt, o.Parent.BlockID, o.Height, protocol.BidSigning, b, saved, &deadline{clock, o.BidDeadline}, func(slot storage.SigningSlot, _ []byte) ([]byte, error) {
		id, err := o.AuctionID()
		if err != nil || id != b.AuctionID {
			return nil, errors.Join(storage.ErrConflictingSigningIntent, err)
		}
		// Recheck under the journal lock after evaluation. An expired
		// request may still recover a sealed response, never reserve a bid.
		if clock.Now() > o.BidDeadline {
			exists, err := slot.HasIntent(s.db)
			if err != nil {
				return nil, err
			}
			if !exists {
				return nil, s.expireIntent(ctx, o.Height, protocol.BidSigning, false)
			}
		}
		return original, nil
	}, o.Attempt, b.Amount)
	return sig, err
}

// ErrUnsignedConflict requires reconciliation before any new signing.
// An outstanding reservation alone does not prove conflicting signatures.
var ErrUnsignedConflict = fmt.Errorf("unconfirmed signing intent: %w", storage.ErrConflictingSigningIntent)

// ErrOpenRecovery identifies a conflicting Validator Open found while checking
// pending duties, before the auction can inspect its Selection journal.
var ErrOpenRecovery = errors.New("cannot recover stored Open")

// Closing an Attempt permits a retry but does not erase the original signing
// responsibility. Check all Validator and Sequencer Opens before resuming,
// including intents that never received a signing response.
func (s *Signer) checkDutySchedule(height uint64) error {
	if s.retirementVerified && height != 0 && s.checked.H == height-1 {
		return nil // CheckHistory already checked this height under this immutable schedule.
	}
	for attempt, err := range storage.OpenIntentAttempts(s.db, height) {
		if err == nil {
			_, _, err = s.readOpenIntent(height, attempt)
		}
		if errors.Is(err, storage.ErrConflictingSigningIntent) {
			return errors.Join(ErrOpenRecovery, err)
		}
		if err != nil {
			return err
		}
	}
	for saved, err := range storage.BidOpens(s.db, height) {
		if err != nil {
			return err
		}
		if err := s.schedule.CheckOpen(&saved.Open); err != nil {
			return errors.Join(storage.ErrConflictingSigningIntent, err)
		}
	}
	// A self-built Result has no Open. Its frozen execution time remains
	// binding even if signing was interrupted before the first response.
	header, materials, err := s.Intent(height, protocol.ResultSigning)
	if err != nil || header == nil {
		return err
	}
	_, decision, err := decodeResultMaterials(header, materials)
	if err != nil {
		return err
	}
	if err := s.schedule.CheckProduction(decision.BuildContext(), decision.Attempt()); err != nil {
		return errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	return nil
}

// CheckBidOpen joins the selected Bid with the exact public inputs retained
// before dispatch. The delivery packet itself stays unchanged.
func (s *Signer) CheckBidOpen(o *protocol.Open, plan []byte) error {
	saved, err := storage.ReadBidOpen(s.db, o.Height, o.Attempt)
	if err != nil {
		return err
	}
	if saved == nil || saved.Open != *o || !bytes.Equal(saved.Plan, plan) {
		return storage.ErrConflictingSigningIntent
	}
	return nil
}

// SelectionMaterials retains local tie observations outside the signed Selection.
type SelectionMaterials struct {
	Record    protocol.Record
	ScoreTie  bool
	AmountTie bool
}

// DecodeSelectionMaterials binds the private journal record to the signing preimage.
func DecodeSelectionMaterials(body, raw []byte) (*SelectionMaterials, error) {
	if len(raw) > protocol.MaxRecordBytes {
		return nil, errors.New("oversized Selection materials")
	}
	var m SelectionMaterials
	if err := protocol.UnmarshalSSZ(&m, raw); err != nil {
		return nil, err
	}
	exact, err := protocol.MarshalSSZ(&m)
	if err != nil || !bytes.Equal(raw, exact) {
		return nil, errors.New("noncanonical Selection materials")
	}
	preimage, err := protocol.MarshalSSZ(&m.Record.Selection)
	if err != nil || !bytes.Equal(body, preimage) {
		return nil, storage.ErrConflictingSigningIntent
	}
	r := &m.Record
	auction, err := r.Open.AuctionID()
	if err != nil {
		return nil, err
	}
	bid, err := r.Winner.Bid.BidID()
	if err != nil {
		return nil, err
	}
	if auction != r.Selection.AuctionID || auction != r.Winner.Bid.AuctionID || bid != r.Selection.WinningBid ||
		r.Selection.SignedTime < r.Open.BidDeadline || r.Selection.SignedTime > r.Open.SelectionDeadline {
		return nil, errors.New("invalid Selection identity or time")
	}
	if _, err := protocol.DecisionDeadline(r.Open, r.Selection, r.Selection.SignedTime); err != nil {
		return nil, err
	}
	return &m, nil
}

// AuctionDuty holds the authenticated local state needed before resolving
// an Open's external dependencies. An unsealed Open may lack a response.
type AuctionDuty struct {
	Open              *protocol.Open
	Selection         *SelectionMaterials
	Materials         []byte
	readyForSelection bool
}

// AuctionDuty checks the active slot before preparing or replaying an Open.
// SignOpen repeats the check under the same lock as the signing reservation.
func (s *Signer) AuctionDuty(height, attempt uint64) (AuctionDuty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkDutySchedule(height); err != nil {
		return AuctionDuty{}, err
	}
	return s.auctionDuty(height, attempt)
}

func (s *Signer) auctionDuty(height, attempt uint64) (AuctionDuty, error) {
	var duty AuctionDuty
	active, err := s.ActiveAttempt(height, protocol.FirstAttempt)
	if err != nil {
		return duty, err
	}
	if active != attempt || attempt < protocol.FirstAttempt {
		return duty, storage.ErrConflictingSigningIntent
	}
	body, raw, err := s.Intent(height, protocol.SelectionSigning)
	if err != nil {
		return duty, err
	}
	open, signed, err := s.readOpen(height, attempt)
	if err != nil {
		return duty, err
	}
	duty.Open = open
	if body == nil {
		complete, err := storage.CheckUnsignedOpen(s.db, height, attempt, open)
		duty.readyForSelection = signed && complete
		return duty, err
	}
	selected, err := DecodeSelectionMaterials(body, raw)
	if err != nil {
		return duty, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	if open == nil || *open != selected.Record.Open {
		return duty, storage.ErrConflictingSigningIntent
	}
	if !signed {
		return duty, storage.ErrInvalidStoredSignature
	}
	duty.Selection, duty.Materials = selected, raw
	return duty, nil
}

// Verify the stored request even before a signature exists. A schedule
// scan needs only these preimages, without syncing every old signature.
func (s *Signer) readOpenIntent(height, attempt uint64) (*protocol.Open, protocol.SignDigest, error) {
	slot := storage.NewSigningSlot(protocol.OpenSigning, height, attempt)
	request, body, _, err := slot.ReadIntentWithID(s.db)
	if err != nil || body == nil {
		return nil, protocol.SignDigest{}, err
	}
	var o protocol.Open
	if protocol.UnmarshalSSZ(&o, body) != nil || o.Height != height || o.Attempt != attempt {
		return nil, protocol.SignDigest{}, storage.ErrConflictingSigningIntent
	}
	digest, err := protocol.SigningDigest(protocol.OpenSigning, &o)
	if err != nil || request != signingRequestID(s.publicKey.ID(protocol.NetworkInstanceID(o.NetworkInstanceID)), digest) {
		return nil, protocol.SignDigest{}, storage.ErrConflictingSigningIntent
	}
	if err := s.schedule.CheckOpen(&o); err != nil {
		return nil, protocol.SignDigest{}, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	return &o, digest, nil
}

func (s *Signer) readOpen(height, attempt uint64) (*protocol.Open, bool, error) {
	o, digest, err := s.readOpenIntent(height, attempt)
	if err != nil || o == nil {
		return nil, false, err
	}
	sig, err := storage.NewSigningSlot(protocol.OpenSigning, height, attempt).ReadSignature(s.db)
	if err != nil {
		return nil, false, err
	}
	if sig != nil {
		if err := s.schedule.Rules(o.ProtocolVersion).Signing.VerifyDigest(digest, *sig, s.publicKey); err != nil {
			return nil, false, errors.Join(storage.ErrInvalidStoredSignature, err)
		}
	}
	return o, sig != nil, nil
}

func (s *Signer) SignSelection(ctx context.Context, o *protocol.Open, selected *protocol.Selection, materials []byte, clock Clock) (protocol.NativeSignature, bool, error) {
	return seal(ctx, s, o.NetworkInstanceID, o.Context(), o.Attempt, o.Parent.BlockID, o.Height, protocol.SelectionSigning, selected, nil, &deadline{clock, o.SelectionDeadline}, func(slot storage.SigningSlot, body []byte) ([]byte, error) {
		duty, err := s.auctionDuty(o.Height, o.Attempt)
		if err != nil {
			return nil, err
		}
		if duty.Open == nil || *duty.Open != *o || o.ValidatorKeyID != s.publicKey.ID(protocol.NetworkInstanceID(o.NetworkInstanceID)) {
			return nil, storage.ErrConflictingSigningIntent
		}
		// A clock rollback may delay an unsigned retry, but must never
		// hide a signature already stored for the same Selection.
		if clock.Now() < selected.SignedTime {
			signed, err := slot.HasSignature(s.db)
			if err != nil {
				return nil, err
			}
			if !signed {
				return nil, errors.New("selection signing time has not arrived")
			}
		}
		// A reserved Selection owns this height. Its frozen material takes
		// precedence over later receipt loss or caller-supplied sidecars.
		if duty.Selection != nil {
			if duty.Selection.Record.Selection != *selected {
				return nil, storage.ErrConflictingSigningIntent
			}
			return duty.Materials, nil
		}
		if !duty.readyForSelection {
			return nil, errors.New("selection requires a signed Open and completed bid intake")
		}
		m, err := DecodeSelectionMaterials(body, materials)
		if err != nil {
			return nil, err
		}
		if m.Record.Open != *o {
			return nil, storage.ErrConflictingSigningIntent
		}
		return materials, nil
	})
}

// SignResult reads the journal and current delivery authorization under
// the signing lock, even when the evaluated opening is already available.
func (s *Signer) SignResult(ctx context.Context, m protocol.SignedRecord, expectedRound uint64) (protocol.NativeSignature, error) {
	ctx, end := telemetry.Start(ctx, "auction", "result_sign")
	h := m.Header()
	sig, fresh, err := seal(ctx, s, h.NetworkInstanceID, m.BuildContext(), m.Attempt(), h.ParentID, h.Height, protocol.ResultSigning, &h, nil, nil, func(slot storage.SigningSlot, body []byte) ([]byte, error) {
		return s.prepareResult(slot, body, m, expectedRound)
	})
	if t := telemetry.From(ctx); fresh && t != nil {
		t.Signed.WithLabelValues(telemetry.Kind(h.Kind)).Inc()
	}
	end(telemetry.Result(err))
	return sig, err
}

func (s *Signer) SignNotice(ctx context.Context, n *protocol.RecoveryNotice) (protocol.NativeSignature, error) {
	sig, fresh, err := seal(ctx, s, common.Hash(n.NetworkInstanceID), protocol.BuildContext{}, 0, common.Hash(n.ParentConsensusBlockID), uint64(n.H), protocol.NoticeSigning, n, nil, nil, func(slot storage.SigningSlot, body []byte) ([]byte, error) {
		return nil, s.prepareNotice(slot, body, n)
	}, n.RecoveryRound)
	if t := telemetry.From(ctx); fresh && t != nil {
		t.Recovery.WithLabelValues("notice_signed").Inc()
		t.Recovery.WithLabelValues("round_started").Inc()
	}
	return sig, err
}

// Scope distinguishes open attempts, bid revisions and authorized recovery rounds.
// Selection and all result kinds share their respective height-wide responsibilities.
func seal[T protocol.Open | protocol.Bid | protocol.Selection | protocol.ResultHeader | protocol.RecoveryNotice](ctx context.Context, s *Signer, instance common.Hash, open protocol.BuildContext, attempt uint64, parent common.Hash, h uint64, p protocol.SigningPurpose, value *T, bid *storage.BidOpen, cutoff *deadline, prepare func(storage.SigningSlot, []byte) ([]byte, error), scope ...uint64) (sig protocol.NativeSignature, newlySigned bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingRemote {
		return nil, false, ErrSigningResponseUnknown
	}
	if err := s.checkSigningGuard(); err != nil {
		return sig, false, err
	}
	if err := s.guardHeight(h); err != nil {
		return nil, false, err
	}
	if err := s.bindNetwork(instance); err != nil {
		return nil, false, err
	}
	if err := s.checkDutySchedule(h); err != nil {
		return nil, false, err
	}
	if p == protocol.NoticeSigning {
		selected, err := s.completedSelection(h)
		if err != nil {
			return nil, false, err
		}
		open, attempt = selected.Open.Context(), selected.Open.Attempt
	}
	if err := s.schedule.CheckProduction(open, attempt); err != nil {
		return nil, false, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	policy := s.schedule.Rules(open.ProtocolVersion).Signing
	if err := policy.Validate(s.publicKey); err != nil {
		return nil, false, err
	}
	body, err := protocol.MarshalSSZ(value)
	if err != nil {
		return sig, false, err
	}
	d, err := protocol.SigningDigest(p, value)
	if err != nil {
		return sig, false, err
	}
	slot := storage.NewSigningSlot(p, h, scope...)
	materials, err := prepare(slot, body)
	if err != nil {
		return nil, false, err
	}
	keyID := s.publicKey.ID(protocol.NetworkInstanceID(instance))
	requestID := signingRequestID(keyID, d)
	remote := !s.backend.Deterministic()
	fresh, err := slot.Reserve(s.db, parent, requestID, body, materials, remote && p == protocol.SelectionSigning, bid)
	if err != nil {
		return sig, false, err
	}
	t := telemetry.From(ctx)
	if t != nil && fresh && p == protocol.OpenSigning {
		t.Attempts.WithLabelValues().Inc()
	}
	if s.OnSigningStage != nil {
		s.OnSigningStage(p, "intent")
	}
	stored, err := slot.ReadSignature(s.db)
	if err != nil {
		return sig, false, err
	}
	if stored != nil {
		if err := policy.VerifyDigest(d, *stored, s.publicKey); err != nil {
			return nil, false, errors.Join(storage.ErrInvalidStoredSignature, err)
		}
		return *stored, false, nil
	}
	signed, err := s.signConsensusDigest(ctx, policy, d, slot, requestID, cutoff, h, p, fresh)
	if err != nil {
		return sig, false, err
	}
	if s.OnSigningStage != nil {
		s.OnSigningStage(p, "signed")
	}
	if err = s.persistResponse(policy, d, slot, signed); err != nil {
		return nil, false, err
	}
	if s.OnSigningStage != nil {
		s.OnSigningStage(p, "signature")
	}
	if remote && ctx.Err() != nil {
		// Cancellation does not make a verified and durable response unknown.
		return nil, true, ctx.Err()
	}
	return signed, true, nil
}

func (s *Signer) persistResponse(policy protocol.SignaturePolicy, digest protocol.SignDigest, slot storage.SigningSlot, signed protocol.NativeSignature) error {
	if err := policy.VerifyDigest(digest, signed, s.publicKey); err != nil {
		if s.pendingRemote {
			return errors.Join(ErrSigningResponseUnknown, err)
		}
		return err
	}
	if !s.pendingRemote {
		return slot.StoreSignature(s.db, signed)
	}
	return s.clearRemoteSigning(slot, signed, nil)
}

// ErrSelectionUnresolved means a prior intent may have produced a signature.
var ErrSelectionUnresolved = errors.New(protocol.SelectionSigning.String() + " signing deadline passed")

// ErrSigningResponseUnknown leaves the sealed duty and its pending request intact.
var ErrSigningResponseUnknown = errors.New("remote signing response unresolved; operator signing stopped")

func (s *Signer) signConsensusDigest(ctx context.Context, policy protocol.SignaturePolicy, digest protocol.SignDigest, slot storage.SigningSlot, requestID common.Hash, cutoff *deadline, h uint64, p protocol.SigningPurpose, fresh bool) (protocol.NativeSignature, error) {
	knownUnsigned := false
	if !fresh && p == protocol.SelectionSigning {
		var err error
		knownUnsigned, err = slot.ConfirmedUnsigned(s.db)
		if err != nil {
			return nil, err
		}
	}
	canClose := fresh || knownUnsigned
	if cutoff != nil {
		if cutoff.clock.Now() > cutoff.end {
			return nil, s.expireIntent(ctx, h, p, canClose)
		}
		if live, ok := cutoff.clock.(interface{ EndOfSecond(uint64) time.Time }); ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, live.EndOfSecond(cutoff.end))
			defer cancel()
		}
	}
	if err := s.checkSigningGuard(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var signed protocol.NativeSignature
	var err error
	if s.backend.Deterministic() {
		signed, err = s.signLocal(ctx, slot, digest, cutoff, h, p, knownUnsigned)
	} else {
		signed, err = s.dispatchRemote(ctx, digest, slot, requestID, cutoff, h, p, canClose)
	}
	if err != nil {
		return nil, err
	}
	if cutoff != nil && cutoff.clock.Now() > cutoff.end {
		err = s.expireIntent(ctx, h, p, false)
	}
	if err == nil {
		err = s.checkSigningGuard()
	}
	switch {
	case err == nil:
		return signed, nil
	case !s.pendingRemote:
		return nil, err
	}
	// Preserve the original valid response without publishing it as timely.
	if verifyErr := policy.VerifyDigest(digest, signed, s.publicKey); verifyErr != nil {
		return nil, errors.Join(ErrSigningResponseUnknown, err, verifyErr)
	}
	return nil, errors.Join(ErrSigningResponseUnknown, err, slot.MarkRemoteSigning(s.db, requestID, signed))
}

// Clear proof of non-dispatch before reusing a KMS intent with a local key.
func (s *Signer) signLocal(ctx context.Context, slot storage.SigningSlot, digest protocol.SignDigest, cutoff *deadline, h uint64, p protocol.SigningPurpose, knownUnsigned bool) (protocol.NativeSignature, error) {
	if knownUnsigned {
		if err := slot.ForgetUnsigned(s.db); err != nil {
			return nil, err
		}
		if cutoff != nil && cutoff.clock.Now() > cutoff.end {
			return nil, s.expireIntent(ctx, h, p, true)
		}
	}
	if err := s.guardHeight(h); err != nil {
		return nil, err
	}
	return s.backend.SignDigest(ctx, signing.MLDSA65, common.Hash(digest))
}

func (s *Signer) dispatchRemote(ctx context.Context, digest protocol.SignDigest, slot storage.SigningSlot, requestID common.Hash, cutoff *deadline, h uint64, p protocol.SigningPurpose, canClose bool) (protocol.NativeSignature, error) {
	s.pendingRemote = true
	if err := slot.MarkRemoteSigning(s.db, requestID, nil); err != nil {
		return nil, errors.Join(ErrSigningResponseUnknown, err)
	}
	// The fsync can consume the remaining signing window.
	if err := errors.Join(ctx.Err(), s.checkSigningGuard(), s.guardHeight(h)); err != nil {
		return nil, s.clearRemoteSigning(slot, nil, err)
	}
	if cutoff != nil && cutoff.clock.Now() > cutoff.end {
		if err := s.clearRemoteSigning(slot, nil, nil); err != nil {
			return nil, err
		}
		return nil, s.expireIntent(ctx, h, p, canClose)
	}
	signed, err := s.backend.SignDigest(ctx, signing.MLDSA65, common.Hash(digest))
	if errors.Is(err, signing.ErrSigningRefused) {
		return nil, s.clearRemoteSigning(slot, nil, err)
	}
	if err != nil {
		return nil, errors.Join(ErrSigningResponseUnknown, err)
	}
	return signed, nil
}

func (s *Signer) clearRemoteSigning(slot storage.SigningSlot, signature protocol.NativeSignature, cause error) error {
	if err := slot.CompleteRemoteSigning(s.db, signature); err != nil {
		return errors.Join(ErrSigningResponseUnknown, cause, err)
	}
	s.pendingRemote = false
	return cause
}

func (s *Signer) checkSigningGuard() error {
	if s.SigningGuard == nil {
		return nil
	}
	return s.SigningGuard()
}

func (s *Signer) expireIntent(ctx context.Context, h uint64, p protocol.SigningPurpose, canClose bool) error {
	if t := telemetry.From(ctx); t != nil && p == protocol.BidSigning {
		t.Deadlines.WithLabelValues("bid").Inc()
	}
	if canClose && p == protocol.SelectionSigning {
		// This Selection has no possible signature. Retain other obligations.
		attempt, err := storage.ActiveAttempt(s.db, h, protocol.FirstAttempt)
		if err != nil {
			return err
		}
		return s.advanceAttempt(h, attempt, true)
	}
	if p == protocol.SelectionSigning {
		return ErrSelectionUnresolved
	}
	return fmt.Errorf("%s signing deadline passed", p.String())
}

// intent returns the frozen object and its complete recovery materials.
func (s *Signer) Intent(h uint64, p protocol.SigningPurpose, scope ...uint64) ([]byte, []byte, error) {
	return storage.NewSigningSlot(p, h, scope...).ReadIntent(s.db)
}

func (s *Signer) PublicKey() []byte { return bytes.Clone(s.publicKey.PublicKey) }

func (s *Signer) Key() protocol.SigningKey {
	return protocol.SigningKey{Algorithm: s.publicKey.Algorithm, PublicKey: s.PublicKey()}
}

func (s *Signer) Confirm(ctx context.Context, a l1source.Anchor) error {
	return s.source.Confirm(ctx, a)
}

func (s *Signer) Coordinator() *sync.Mutex { return &s.coordinator }

func (s *Signer) CloseAttempt(height, attempt uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingRemote {
		return ErrSigningResponseUnknown
	}
	if err := s.guardHeight(height); err != nil {
		return err
	}
	active, err := storage.ActiveAttempt(s.db, height, protocol.FirstAttempt)
	if err != nil {
		return err
	}
	if active != attempt {
		return errors.New("closing inactive attempt")
	}
	if err := s.checkDutySchedule(height); err != nil {
		return err
	}
	if _, _, err := s.readOpen(height, attempt); err != nil {
		return err
	}
	body, _, err := s.Intent(height, protocol.SelectionSigning)
	if err != nil {
		return err
	}
	if body != nil {
		return errors.New("selection intent prevents closing attempt")
	}
	return s.advanceAttempt(height, attempt, false)
}

func (s *Signer) advanceAttempt(height, attempt uint64, discardUnsignedSelection bool) error {
	if attempt == math.MaxUint64 {
		return errors.New("attempt exhausted")
	}
	if err := storage.AdvanceAttempt(s.db, height, attempt+1, discardUnsignedSelection); err != nil {
		return err
	}
	return ErrAttemptClosed
}

var ErrAttemptClosed = errors.New("attempt closed without selection")

var ErrProposalLimit = errors.New("bid proposal budget exhausted")

// SetBidIntakePending serializes the collection boundary with receipt writes.
func (s *Signer) SetBidIntakePending(o protocol.Open, pending bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guardHeight(o.Height); err != nil {
		return err
	}
	return storage.SetBidIntakePending(s.db, o, pending)
}

// RecordBid charges one distinct, admitted packet. The intake owns deduplication
// and the receipt sequence across all routes, retries and validation workers.
func (s *Signer) RecordBid(o protocol.Open, sequence, at uint64, entry protocol.SignedBid, provider string) error {
	return s.RecordBids(o, sequence, []storage.BidReceipt{{At: at, Bid: entry, Peer: []byte(provider)}})
}

// RecordBids persists one contiguous group of distinct originals. The number
// of peers completing together does not determine the number of disk syncs.
func (s *Signer) RecordBids(o protocol.Open, sequence uint64, receipts []storage.BidReceipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guardHeight(o.Height); err != nil {
		return err
	}
	j, err := storage.ReadBidJournal(s.db, o)
	if err != nil {
		return err
	}
	if j.Total != sequence {
		return fmt.Errorf("bid sequence mismatch: expected %d, got %d", j.Total, sequence)
	}
	if j.Total > maxBidReceipts || uint64(len(receipts)) > maxBidReceipts-j.Total {
		return ErrProposalLimit
	}
	counts := make(map[uint64]uint64)
	for _, r := range receipts {
		if r.At < o.OpenTime || r.At > o.BidDeadline {
			return errors.New("bid receipt outside attempt")
		}
		index := r.Bid.Bid.SequencerIndex
		used, ok := counts[index]
		if !ok {
			var err error
			used, err = storage.ProposalCount(s.db, o.Height, o.Attempt, index)
			if err != nil {
				return err
			}
		}
		if used >= MaxProposalChecksPerMember {
			return ErrProposalLimit
		}
		counts[index] = used + 1
	}
	return storage.StoreBidReceipts(s.db, o.Height, o.Attempt, j, counts, receipts)
}

// BidProvider is only a routing hint. The current route must still be verified.
func (s *Signer) BidProvider(o protocol.Open, winner protocol.SignedBid) (string, error) {
	rows, err := storage.BidReceipts(s.db, o.Height, o.Attempt)
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		if r.Bid.Bid == winner.Bid && r.Bid.Descriptor == winner.Descriptor && bytes.Equal(r.Bid.Signature, winner.Signature) {
			return string(r.Peer), nil
		}
	}
	return "", nil
}

// MaxProposalChecksPerMember includes the initial bid and all distinct updates in one attempt.
const MaxProposalChecksPerMember uint64 = 4
const maxBidReceipts = protocol.MaxSequencers * MaxProposalChecksPerMember

// BidReceiptKey compares the complete original, including an invalid signature.
type BidReceiptKey struct {
	bid        protocol.Bid
	descriptor protocol.ObjectDescriptor
	signature  string
}

func ReceiptKey(b protocol.SignedBid) BidReceiptKey {
	return BidReceiptKey{b.Bid, b.Descriptor, string(b.Signature)}
}

func (s *Signer) BidReceipts(o protocol.Open) ([]protocol.SignedBid, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := storage.ReadBidJournal(s.db, o)
	if err != nil {
		return nil, err
	}
	rows, err := storage.BidReceipts(s.db, o.Height, o.Attempt)
	if err != nil {
		return nil, err
	}
	counts, err := storage.ProposalCounts(s.db, o.Height, o.Attempt)
	if err != nil {
		return nil, err
	}
	if j.Total > maxBidReceipts || j.Total != uint64(len(rows)) {
		return nil, fmt.Errorf("bid journal total mismatch: expected %d, got %d", j.Total, len(rows))
	}
	seen := make(map[BidReceiptKey]bool, len(rows))
	entries := make([]protocol.SignedBid, 0, len(rows))
	used := make(map[uint64]uint64)
	for _, row := range rows {
		if row.At < o.OpenTime || row.At > o.BidDeadline {
			return nil, errors.New("bid receipt outside attempt")
		}
		if row.Bid.Bid.AuctionID != j.AuctionID {
			return nil, errors.New("bid receipt auction mismatch")
		}
		key := ReceiptKey(row.Bid)
		if seen[key] {
			return nil, errors.New("duplicate bid receipt")
		}
		seen[key] = true
		used[row.Bid.Bid.SequencerIndex]++
		entries = append(entries, row.Bid)
	}
	for index, n := range counts {
		if n == 0 || n > MaxProposalChecksPerMember || n != used[index] {
			return nil, fmt.Errorf("bid budget mismatch for member %d: expected %d, got %d", index, used[index], n)
		}
		delete(used, index)
	}
	if len(used) != 0 {
		return nil, errors.New("missing bid proposal budget")
	}
	return entries, nil
}

// CheckInstalledDecision keeps the checked WAL opening available for
// comparison with a separately recovered result.
func (s *Signer) CheckInstalledDecision(r protocol.SignedRecord) (protocol.SignedRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingRemote {
		return protocol.SignedRecord{}, ErrSigningResponseUnknown
	}
	opened, err := r.Open()
	if err != nil {
		return protocol.SignedRecord{}, err
	}
	replay := opened.Native()
	if err := s.checkReplayDecision(&replay, nil); err != nil {
		return protocol.SignedRecord{}, err
	}
	return opened, nil
}

func (s *Signer) checkReplayDecision(r *protocol.NativeReplay, rows ethdb.Batch) error {
	production, _ := r.Public().Body().Auction()
	h := r.Public().Body().BuildContext().Height
	// The signer may have been offline while this height was installed.
	// A release mismatch must pause reconciliation before any comparison
	// can turn an old duty into evidence of conflicting signatures.
	if err := s.checkDutySchedule(h); err != nil {
		return err
	}
	active, err := storage.ActiveAttempt(s.db, h, protocol.FirstAttempt)
	if err != nil {
		return err
	}
	if !r.Public().Body().IsValidator() {
		if active > production.Open.Attempt {
			return decisionConflict{errors.New("installed result belongs to a locally closed attempt")}
		}
		// Identify a conflicting release before attributing a different Open
		// to the Validator. Both can occur at the installed Attempt.
		open, _, err := s.readOpenIntent(h, production.Open.Attempt)
		if err != nil {
			return err
		}
		if open != nil && *open != production.Open {
			_, signed, err := s.readOpen(h, production.Open.Attempt)
			if err != nil {
				return err
			}
			if !signed {
				return ErrUnsignedConflict
			}
			return decisionConflict{fmt.Errorf("installed history conflicts with %s intent at height %d", protocol.OpenSigning, h)}
		}
		if _, _, err := matchIntent(s, h, protocol.SelectionSigning, &production.Selection); err != nil {
			return err
		}
	}
	header, materials, intentErr := matchIntent(s, h, protocol.ResultSigning, new(r.Public().Header()))
	// An unfinished auction Result can coexist with a signed Open. Check
	// that authorization before classifying a self build as merely pending.
	if intentErr != nil && (!r.Public().Body().IsValidator() || !errors.Is(intentErr, ErrUnsignedConflict)) {
		return intentErr
	}
	// Replay records omit KeyReveal witnesses. A local Result binds both
	// the authorized window and the required witness prefix in every round.
	var sealed *sealedResult
	if header != nil {
		recovery, opened, err := decodeResultMaterials(header, materials)
		if err != nil {
			return err
		}
		if !r.Equal(opened.Native()) {
			return errors.Join(storage.ErrConflictingSigningIntent, errors.New("frozen Result differs from installed replay inputs"))
		}
		sealed = &sealedResult{Recovery: recovery, Record: opened}
	}
	if err := s.checkReplayAuthorization(r, sealed); err != nil {
		return err
	}
	if intentErr != nil {
		return intentErr
	}
	return s.checkRetiredMaterials(r, rows)
}

func matchIntent[T any](s *Signer, h uint64, p protocol.SigningPurpose, object *T) ([]byte, []byte, error) {
	saved, materials, err := s.Intent(h, p)
	if err != nil || saved == nil {
		return nil, nil, err
	}
	actual, err := protocol.MarshalSSZ(object)
	if err != nil {
		return nil, nil, err
	}
	if !bytes.Equal(saved, actual) {
		signed, err := storage.NewSigningSlot(p, h).HasSignature(s.db)
		if err != nil {
			return nil, nil, err
		}
		if !signed {
			return nil, nil, ErrUnsignedConflict
		}
		return nil, nil, decisionConflict{fmt.Errorf("installed history conflicts with %s intent at height %d", p.String(), h)}
	}
	return saved, materials, nil
}

func (s *Signer) CheckHistory(head protocol.Head, blockID func(uint64) (common.Hash, error), record func(uint64) (protocol.NativeReplay, error), verify func(SigningRetirement) error) (result error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() { s.historyError = result }()
	start := s.checked.H
	if !s.retirementVerified {
		if err := storage.CheckJournalTip(s.db, head.H); err != nil {
			return err
		}
	}
	if head.H < math.MaxUint64 {
		if err := storage.CheckSigningParent(s.db, head.H+1, head.BlockID); err != nil {
			return err
		}
		if err := s.checkDutySchedule(head.H + 1); err != nil {
			return err
		}
	}
	if s.retirement.Through != 0 {
		s.retirementVerified = false
		if err := verify(s.retirement); err != nil {
			return err
		}
		start = max(start, s.retirement.Through)
	}
	if start > head.H {
		return errors.New("history behind signer watermark")
	}
	if s.checked.H != 0 {
		id, err := blockID(s.checked.H)
		if err != nil || id != s.checked.BlockID {
			return errors.Join(err, errors.New("common history diverges from signer history"))
		}
	}
	for h := start; h < head.H; {
		h++
		replay, err := record(h)
		if err != nil {
			return err
		}
		if err := s.checkReplayDecision(&replay, nil); err != nil {
			conflict, confirmed := errors.AsType[decisionConflict](err)
			if !confirmed {
				return err
			}
			raw, encodeErr := replay.MarshalSSZ()
			if encodeErr != nil {
				return errors.Join(err, encodeErr)
			}
			evidence, evidenceErr := s.decisionConflictEvidence(h, replay.Public().Body().Attempt(), raw)
			if evidenceErr != nil {
				return errors.Join(err, evidenceErr)
			}
			return &HistoryConflict{decisionConflict: conflict, Evidence: evidence}
		}
	}
	s.checked = head
	s.retirementVerified = true
	return nil
}

// RememberAuthorization retains the first authenticated object in every round,
// including delayed observations. It returns the highest previously stored round.
func (s *Signer) RememberAuthorization(height uint64, current *protocol.DeliveryAuthorization, compare func(*protocol.DeliveryAuthorization, *protocol.DeliveryAuthorization) error) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guardHeight(height); err != nil {
		return 0, err
	}
	return storage.RememberAuthorization(s.db, height, current, compare)
}

func (s *Signer) CheckResultAuthorization(r protocol.SignedRecord, isValidator bool, check func(*protocol.DeliveryAuthorization) error, halt func([]byte) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingRemote {
		return ErrSigningResponseUnknown
	}
	h := r.BuildContext().Height
	if err := s.checkDutySchedule(h); err != nil {
		return err
	}
	latest, err := storage.LatestAuthorization(s.db, h, s.schedule)
	if err != nil {
		return err
	}
	if latest != nil {
		if err := check(latest); err != nil {
			return err
		}
	}
	replay := r.Native()
	if replay.Public().Kind() == 0 {
		return errors.New("unopened signed result")
	}
	if isValidator {
		err = s.checkReplayDecision(&replay, nil)
	} else {
		err = s.checkReplayAuthorization(&replay, nil)
	}
	if _, conflict := errors.AsType[decisionConflict](err); !conflict {
		return err
	}
	raw, encodeErr := r.MarshalSSZ()
	if encodeErr != nil {
		return errors.Join(err, encodeErr)
	}
	evidence, evidenceErr := s.decisionConflictEvidence(h, r.Attempt(), raw)
	if evidenceErr != nil {
		return errors.Join(err, evidenceErr)
	}
	return errors.Join(err, halt(evidence))
}

// SignPeerRecord signs the transport binding prepared by the route protocol.
func (s *Signer) SignPeerRecord(ctx context.Context, r protocol.RolePeerRecord) (protocol.SignedRoute, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingRemote {
		return protocol.SignedRoute{}, ErrSigningResponseUnknown
	}
	d, err := r.SigningDigest()
	if err != nil {
		return protocol.SignedRoute{}, err
	}
	sig, err := s.backend.SignDigest(ctx, signing.MLDSA65, common.Hash(d))
	if err != nil {
		return protocol.SignedRoute{}, err
	}
	return protocol.SignedRoute{Record: r, Signature: sig}, nil
}

// InstallIdleRange holds the signing journal lock across the coordinator's
// commit. Heights with local obligations must first reconcile native evidence.
func (s *Signer) InstallIdleRange(start, end uint64, install func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingRemote {
		return ErrSigningResponseUnknown
	}
	if start == 0 || end < start {
		return errors.New("invalid signer history range")
	}
	for h := start; ; h++ {
		if err := s.requireIdleHeight(h); err != nil {
			return err
		}
		if h == end {
			break
		}
	}
	return install()
}

func (s *Signer) requireIdleHeight(h uint64) error {
	busy, err := storage.HasSigningResponsibility(s.db, h)
	if err != nil {
		return err
	}
	if busy {
		return fmt.Errorf("height %d requires native signer reconciliation", h)
	}
	return nil
}
