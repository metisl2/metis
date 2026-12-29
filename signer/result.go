package signer

import (
	"bytes"
	"errors"
	"math"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// HasSignedResult reports whether recovery can reuse a stored signature.
// The recovery path still verifies the journal and the signature itself.
func (s *Signer) HasSignedResult(height uint64) (bool, error) {
	return storage.NewSigningSlot(protocol.ResultSigning, height).HasSignature(s.db)
}

// DecodeResultMaterials explicitly exports a complete mutable journal record.
func DecodeResultMaterials(header, raw []byte) (*protocol.ResultMaterials, error) {
	recovery, opened, err := decodeResultMaterials(header, raw)
	if err != nil {
		return nil, err
	}
	return &protocol.ResultMaterials{Recovery: recovery, Record: *opened.Record()}, nil
}

// OpenResultMaterials retains the exact signing request for recovery.
func OpenResultMaterials(header, raw []byte) (protocol.SignedRecord, uint64, error) {
	recovery, opened, err := decodeResultMaterials(header, raw)
	if err != nil {
		return protocol.SignedRecord{}, 0, err
	}
	return opened, recovery.RecoveryRound, nil
}

// Keep the entire decoded record in one owner. Only callers comparing
// local authorizations need a detached set of fields.
func decodeResultMaterials(header, raw []byte) (protocol.DeliveryRecovery, protocol.SignedRecord, error) {
	var saved protocol.ResultMaterials
	if err := protocol.UnmarshalSSZ(&saved, raw); err != nil {
		return protocol.DeliveryRecovery{}, protocol.SignedRecord{}, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	preimage, err := protocol.MarshalSSZ(&saved.Record.Header)
	if err != nil || !bytes.Equal(preimage, header) {
		return protocol.DeliveryRecovery{}, protocol.SignedRecord{}, errors.Join(storage.ErrConflictingSigningIntent, errors.New("signing intent differs from materials"), err)
	}
	if err := validateResultBody(&saved.Record); err != nil {
		return protocol.DeliveryRecovery{}, protocol.SignedRecord{}, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	opened, err := protocol.TakeSignedRecord(&saved.Record)
	if err != nil {
		return protocol.DeliveryRecovery{}, protocol.SignedRecord{}, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	if err := opened.VerifyKeyRevealWitnesses(protocol.ImplementedAlgorithms()); err != nil {
		return protocol.DeliveryRecovery{}, protocol.SignedRecord{}, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	return saved.Recovery, opened, nil
}

// These checks run under the same journal lock as the signing-slot reservation.
// Local authorization checks only borrow the immutable journal record.
type sealedResult struct {
	Recovery protocol.DeliveryRecovery
	Record   protocol.SignedRecord
}

func (s *Signer) prepareResult(slot storage.SigningSlot, header []byte, m protocol.SignedRecord, expectedRound uint64) ([]byte, error) {
	savedHeader, saved, err := slot.ReadIntent(s.db)
	if err != nil {
		return nil, err
	}
	if savedHeader != nil {
		recovery, opened, err := decodeResultMaterials(savedHeader, saved)
		if err != nil {
			return nil, err
		}
		sealed := &sealedResult{Recovery: recovery, Record: opened}
		if !bytes.Equal(header, savedHeader) || recovery.RecoveryRound != expectedRound || !m.SameWitnesses(opened) {
			return nil, storage.ErrConflictingSigningIntent
		}
		replay := opened.Native()
		if _, err := m.WithReplay(replay); err != nil {
			return nil, storage.ErrConflictingSigningIntent
		}
		if err := s.checkReplayAuthorization(&replay, sealed); err != nil {
			return nil, err
		}
		return saved, nil
	}

	fields := m.Fields()
	r := &fields
	if err := validateResultBody(r); err != nil {
		return nil, err
	}
	opened, err := m.Open()
	if err != nil {
		return nil, err
	}
	replay := opened.Native()
	if r.Validator != nil {
		if expectedRound != 0 || r.Validator.Context.ValidatorKeyID != s.publicKey.ID(protocol.NetworkInstanceID(r.Header.NetworkInstanceID)) {
			return nil, storage.ErrConflictingSigningIntent
		}
		if err := s.checkNoAuction(r.Header.Height); err != nil {
			return nil, err
		}
		if err := replay.Public().VerifyKeyRevealWitnesses(s.schedule.Rules(replay.Public().Body().BuildContext().ProtocolVersion).Enrollment, protocol.NetworkInstanceID(r.Header.NetworkInstanceID), r.KeyRevealWitnesses); err != nil {
			return nil, err
		}
		return opened.MarshalResult(protocol.DeliveryRecovery{})
	}
	if err := s.checkResultSelection(opened); err != nil {
		return nil, err
	}
	recovery, err := s.resultRecovery(r, expectedRound)
	if err != nil {
		return nil, err
	}
	if _, err := replay.Public().CheckKeyRevealWitnessCount(len(r.KeyRevealWitnesses)); err != nil {
		return nil, err
	}
	local := &sealedResult{Recovery: recovery, Record: opened}
	if err := s.checkDelivery(&replay, local); err != nil {
		return nil, err
	}
	return opened.MarshalResult(recovery)
}

func validateResultBody(r *protocol.Record) error {
	h, o := r.Header, r.BuildContext()
	root, err := r.BodyRoot()
	if err != nil {
		return err
	}
	if h.ExecutionTime != o.ExecutionTime || h.Time < h.ExecutionTime || h.NetworkInstanceID != o.NetworkInstanceID || h.Height != o.Height || h.ParentID != o.Parent.BlockID || root != h.BodyRoot || len(r.Signature) != 0 {
		return errors.New("result differs from signing context or BodyRoot")
	}
	if r.Validator == nil {
		id, err := r.Winner.Bid.BidID()
		if err != nil || id != r.Selection.WinningBid || r.Winner.Bid.AuctionID != r.Selection.AuctionID || h.Kind == uint8(protocol.Normal) && h.ExecutionHash != r.Winner.Bid.ExecutionHash || h.Kind != uint8(protocol.Normal) && h.ExecutionHash != o.Parent.ExecutionHash {
			return errors.New("result differs from authorized selection")
		}
	}
	predicate := r.Decision.Predicate
	if h.Time <= o.Parent.Time ||
		h.Kind == uint8(protocol.Normal) && predicate != 0 ||
		h.Kind == uint8(protocol.NoReveal) && predicate != 0 ||
		h.Kind == uint8(protocol.InvalidPayload) && !r.Decision.InvalidPayloadPredicate() ||
		h.Kind < uint8(protocol.Normal) || h.Kind > uint8(protocol.InvalidPayload) {
		return errors.New("result differs from committed auction, kind or time")
	}
	return nil
}

func (s *Signer) resultRecovery(r *protocol.Record, expectedRound uint64) (protocol.DeliveryRecovery, error) {
	height := r.BuildContext().Height
	round, err := storage.LatestNoticeRound(s.db, height)
	if err != nil {
		return protocol.DeliveryRecovery{}, err
	}
	if round != expectedRound {
		return protocol.DeliveryRecovery{}, errors.New("result uses superseded delivery round")
	}
	recovery := protocol.DeliveryRecovery{RecoveryRound: round}
	if round > 0 {
		recovery.Notice, err = s.completedNotice(height, round)
		if err != nil {
			return protocol.DeliveryRecovery{}, err
		}
		if err := checkNoticeBinding(r, &recovery.Notice.Notice); err != nil {
			return protocol.DeliveryRecovery{}, err
		}
	}
	if r.Decision.DecisionWindowStart != recovery.WindowStart(r.Selection) {
		return protocol.DeliveryRecovery{}, errors.New("result window differs from durable delivery authorization")
	}
	if auth, err := storage.LatestAuthorization(s.db, height, s.schedule); err != nil {
		return protocol.DeliveryRecovery{}, err
	} else if auth != nil && (auth.Open.Open != r.Open || auth.Selected.Selection != r.Selection || auth.Recovery.RecoveryRound > round ||
		auth.Recovery.RecoveryRound == round && auth.Recovery.Notice != nil && (recovery.Notice == nil || auth.Recovery.Notice.Notice != recovery.Notice.Notice)) {
		return protocol.DeliveryRecovery{}, errors.New("result conflicts with observed delivery authorization")
	}
	return recovery, nil
}

func (s *Signer) checkResultSelection(r protocol.SignedRecord) error {
	selected, err := s.completedSelection(r.Header().Height)
	if err != nil {
		return err
	}
	if !r.MatchesSelection(selected) {
		return errors.Join(storage.ErrConflictingSigningIntent, errors.New("result differs from durable Selection or winner"))
	}
	return nil
}

func (s *Signer) completedSelection(height uint64) (*protocol.Record, error) {
	slot := storage.NewSigningSlot(protocol.SelectionSigning, height)
	request, body, materials, err := slot.ReadIntentWithID(s.db)
	if err != nil {
		return nil, err
	}
	signed, err := slot.ReadSignature(s.db)
	if err != nil {
		return nil, err
	}
	if body == nil || signed == nil {
		return nil, storage.ErrConflictingSigningIntent
	}
	selected, err := DecodeSelectionMaterials(body, materials)
	if err != nil {
		return nil, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	r := &selected.Record
	open, ok, err := s.readOpen(height, r.Open.Attempt)
	if err != nil {
		return nil, err
	}
	if !ok || *open != r.Open || open.ValidatorKeyID != s.publicKey.ID(protocol.NetworkInstanceID(open.NetworkInstanceID)) {
		return nil, storage.ErrConflictingSigningIntent
	}
	digest, err := protocol.SigningDigest(protocol.SelectionSigning, &r.Selection)
	if err != nil || request != signingRequestID(open.ValidatorKeyID, digest) {
		return nil, storage.ErrConflictingSigningIntent
	}
	if err := s.schedule.Rules(open.ProtocolVersion).Signing.VerifyDigest(digest, *signed, s.publicKey); err != nil {
		return nil, errors.Join(storage.ErrInvalidStoredSignature, err)
	}
	return r, nil
}

func (s *Signer) prepareNotice(slot storage.SigningSlot, body []byte, n *protocol.RecoveryNotice) error {
	prior, _, err := slot.ReadIntent(s.db)
	if err != nil {
		return err
	}
	if prior != nil && !bytes.Equal(prior, body) {
		return storage.ErrConflictingSigningIntent
	}
	h := uint64(n.H)
	if prior != nil {
		signed, err := slot.ReadSignature(s.db)
		if err != nil || signed != nil {
			return err
		}
	}
	result, _, err := s.Intent(h, protocol.ResultSigning)
	if err != nil {
		return err
	}
	if result != nil {
		return errors.New("recovery conflicts with sealed Result duty")
	}
	round, err := storage.LatestNoticeRound(s.db, h)
	if err != nil {
		return err
	}
	if prior == nil && (round == math.MaxUint64 || n.RecoveryRound != round+1) || prior != nil && n.RecoveryRound != round {
		return errors.New("invalid next recovery round")
	}
	r, err := s.completedSelection(h)
	if err != nil {
		return err
	}
	if err := checkNoticeBinding(r, n); err != nil {
		return err
	}
	if n.RecoveryRound > 1 {
		previous, err := s.completedNotice(h, n.RecoveryRound-1)
		if err != nil {
			return err
		}
		if n.NoticeTime <= previous.Notice.RevealDeadline {
			return errors.New("recovery overlaps the previous window")
		}
	}
	if auth, err := storage.LatestAuthorization(s.db, h, s.schedule); err != nil {
		return err
	} else if auth != nil && (auth.Open.Open != r.Open || auth.Selected.Selection != r.Selection ||
		auth.Recovery.RecoveryRound > n.RecoveryRound || auth.Recovery.RecoveryRound == n.RecoveryRound && auth.Recovery.Notice.Notice != *n ||
		auth.Recovery.RecoveryRound < n.RecoveryRound && !protocol.CompatibleDecisionWindow(r.Open, auth.Recovery.WindowStart(r.Selection), n.WindowStart)) {
		return errors.New("recovery conflicts with observed delivery authorization")
	}
	return s.checkRecoveryHistory(h, n.RecoveryRound)
}

func checkNoticeBinding(r *protocol.Record, n *protocol.RecoveryNotice) error {
	want, err := protocol.NewRecoveryNotice(r.Open, r.Selection, n.RecoveryRound, n.NoticeTime)
	if err != nil {
		return err
	}
	if want != *n {
		return errors.New("notice differs from durable Selection")
	}
	return nil
}

var errIncompleteNotice = errors.New("recovery signing responsibility is incomplete")

// An unsigned Notice can normally be resumed. A sealed Result already
// depends on its exact completed signing duty, even with a cached authorization.
func (s *Signer) checkSealedNotice(height uint64, version protocol.ProtocolVersion, recovery protocol.DeliveryRecovery) error {
	if recovery.Notice == nil {
		return nil
	}
	notice, err := s.verifyStoredNotice(height, recovery.RecoveryRound, version)
	if errors.Is(err, errIncompleteNotice) {
		return errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	if err != nil {
		return err
	}
	if notice.Notice != recovery.Notice.Notice || !bytes.Equal(notice.OriginalHeightValidatorSignature, recovery.Notice.OriginalHeightValidatorSignature) {
		return storage.ErrConflictingSigningIntent
	}
	return nil
}

// NoticeIntent reads the exact reserved preimage, including unsigned duties.
// Only an absent slot permits the caller to stop scanning recovery rounds.
func (s *Signer) NoticeIntent(height, round uint64) (*protocol.RecoveryNotice, error) {
	raw, _, err := s.Intent(height, protocol.NoticeSigning, round)
	if err != nil || raw == nil {
		return nil, err
	}
	var notice protocol.RecoveryNotice
	if err := protocol.UnmarshalSSZ(&notice, raw); err != nil {
		return nil, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	if uint64(notice.H) != height || notice.RecoveryRound != round {
		return nil, errors.Join(storage.ErrConflictingSigningIntent, errors.New("stored Notice differs from signing slot"))
	}
	return &notice, nil
}

func (s *Signer) completedNotice(h, round uint64) (*protocol.SignedRecoveryNotice, error) {
	selected, err := s.completedSelection(h)
	if err != nil {
		return nil, err
	}
	notice, err := s.verifyStoredNotice(h, round, selected.Open.ProtocolVersion)
	if err != nil {
		return nil, err
	}
	if err = checkNoticeBinding(selected, &notice.Notice); err != nil {
		return nil, err
	}
	return notice, nil
}

func (s *Signer) verifyStoredNotice(h, round uint64, version protocol.ProtocolVersion) (*protocol.SignedRecoveryNotice, error) {
	notice, err := s.NoticeIntent(h, round)
	if err != nil {
		return nil, err
	}
	sig, err := storage.NewSigningSlot(protocol.NoticeSigning, h, round).ReadSignature(s.db)
	if err != nil {
		return nil, err
	}
	if notice == nil || sig == nil {
		return nil, errIncompleteNotice
	}
	// A matching copy in Result materials is not proof of a valid signature.
	// Callers separately bind this Notice to the original Open and Selection.
	policy := s.schedule.Rules(version).Signing
	if err := protocol.VerifySignature(policy, protocol.NoticeSigning, notice, *sig, s.publicKey); err != nil {
		return nil, errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	return &protocol.SignedRecoveryNotice{Notice: *notice, OriginalHeightValidatorSignature: *sig}, nil
}

func (s *Signer) CheckRecoveryHistory(height, round uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkRecoveryHistory(height, round)
}

func (s *Signer) checkRecoveryHistory(height, round uint64) error {
	for obs, err := range storage.DeliveryHistory(s.db, height) {
		if err != nil {
			return err
		}
		if obs.Round < round {
			return errors.New("recovery intent conflicts with prior delivery judgment")
		}
	}
	return nil
}

type decisionConflict struct{ error }

func (decisionConflict) Unwrap() error { return storage.ErrConflictingSigningIntent }

// A local sealed Result requires its exact window and receipt, including
// round zero. Imported decisions without a local duty may lack a receipt.
func (s *Signer) checkReplayAuthorization(r *protocol.NativeReplay, sealed *sealedResult) error {
	production, _ := r.Public().Body().Auction()
	if r.Public().Body().IsValidator() {
		if sealed != nil && (sealed.Recovery.RecoveryRound != 0 || sealed.Recovery.Notice != nil) {
			return storage.ErrConflictingSigningIntent
		}
		return s.checkNoAuction(r.Public().Header().Height)
	}
	h := r.Public().Body().BuildContext().Height
	round, err := storage.LatestNoticeRound(s.db, h)
	if err != nil {
		return err
	}
	var notice *protocol.SignedRecoveryNotice
	if sealed != nil {
		if err := s.checkResultSelection(sealed.Record); err != nil {
			return err
		}
		required := &sealed.Recovery
		if required.RecoveryRound != round || required.WindowStart(production.Selection) != production.Decision.DecisionWindowStart {
			return storage.ErrConflictingSigningIntent
		}
		if err := s.checkSealedNotice(h, r.Public().Body().BuildContext().ProtocolVersion, *required); err != nil {
			return err
		}
		notice = required.Notice
	} else if round > 0 {
		notice, err = s.completedNotice(h, round)
		if err != nil {
			return err
		}
	}
	if notice != nil {
		if want, err := protocol.NewRecoveryNotice(production.Open, production.Selection, round, notice.Notice.NoticeTime); err != nil || notice.Notice != want ||
			!protocol.CompatibleDecisionWindow(production.Open, notice.Notice.WindowStart, production.Decision.DecisionWindowStart) {
			return decisionConflict{errors.New("installed result conflicts with durable Notice")}
		}
	}
	return s.checkDelivery(r, sealed)
}

// A durable receipt closes its round. Inspect local judgments independently of
// how many authorization windows preceded the imported Result.
func (s *Signer) checkDelivery(r *protocol.NativeReplay, local *sealedResult) error {
	production, _ := r.Public().Body().Auction()
	var required *protocol.DeliveryRecovery
	if local != nil {
		required = &local.Recovery
	}
	found := false
	for obs, err := range storage.DeliveryHistory(s.db, r.Public().Body().BuildContext().Height) {
		if err != nil {
			return err
		}
		if required != nil && obs.Round != required.RecoveryRound {
			return decisionConflict{errors.New("unexpected delivery round")}
		}
		recovery, err := s.deliveryRecovery(r, obs.Round, required)
		if err != nil {
			return err
		}
		if required != nil && required.Notice != nil && required.Notice.Notice != recovery.Notice.Notice {
			return decisionConflict{errors.New("delivery differs from reserved Notice")}
		}
		found = true
		start := recovery.WindowStart(production.Selection)
		end, err := protocol.DecisionDeadline(production.Open, production.Selection, start)
		if err != nil {
			return err
		}
		if start != production.Decision.DecisionWindowStart || obs.At > r.Public().Header().Time || obs.At < start ||
			(len(obs.Input) == 0 && (obs.At < end || r.Public().Header().Kind != uint8(protocol.NoReveal))) ||
			(len(obs.Input) != 0 && (obs.At > end || r.Public().Header().Kind == uint8(protocol.NoReveal))) {
			return decisionConflict{errors.New("result conflicts with durable delivery judgment")}
		}
		if len(obs.Input) == 0 && r.EqualOriginal(nil) {
			err = obs.CheckAbsence(s.db, production, recovery, end)
		} else {
			err = checkDeliveredCandidate(r, obs.Input, local)
		}
		if err != nil {
			return err
		}
	}
	if required != nil && !found {
		return decisionConflict{errors.New("missing durable delivery judgment")}
	}
	return nil
}

func (s *Signer) deliveryRecovery(r *protocol.NativeReplay, round uint64, required *protocol.DeliveryRecovery) (protocol.DeliveryRecovery, error) {
	production, _ := r.Public().Body().Auction()
	if round == 0 {
		return protocol.DeliveryRecovery{}, nil
	}
	auth, err := storage.ReadAuthorization(s.db, r.Public().Body().BuildContext().Height, round)
	if err != nil {
		return protocol.DeliveryRecovery{}, err
	}
	if auth != nil {
		if err := s.schedule.CheckOpen(&auth.Open.Open); err != nil {
			return protocol.DeliveryRecovery{}, err
		}
		if auth.Open.Open != production.Open || auth.Selected.Selection != production.Selection || auth.Recovery.RecoveryRound != round {
			return protocol.DeliveryRecovery{}, decisionConflict{errors.New("delivery judgment belongs to a different Selection")}
		}
		return auth.Recovery, nil
	}
	// Both fresh and sealed signing have already read the completed Notice
	// under this lock. Import still needs to resolve the local duty.
	if required != nil {
		return *required, nil
	}
	notice, err := s.completedNotice(r.Public().Body().BuildContext().Height, round)
	if err != nil {
		return protocol.DeliveryRecovery{}, err
	}
	return protocol.DeliveryRecovery{RecoveryRound: round, Notice: notice}, nil
}

func checkDeliveredCandidate(r *protocol.NativeReplay, observed []byte, local *sealedResult) error {
	production, _ := r.Public().Body().Auction()
	if len(observed) == 0 {
		return decisionConflict{errors.New("result conflicts with empty delivery judgment")}
	}
	delivery, err := protocol.DecodeCandidateDelivery(observed, production.Winner.Descriptor)
	if err != nil {
		return errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	if !r.EqualOriginal(delivery.OriginalInput) {
		return decisionConflict{errors.New("result differs from durable delivered Candidate")}
	}
	if local == nil {
		return nil
	}
	count := local.Record.WitnessCount()
	// Only faults before or during KeyReveal authentication can shorten
	// the witness list retained by the Result.
	if count < len(delivery.KeyRevealWitnesses) {
		switch production.Decision.Predicate {
		case protocol.InvalidCandidateSSZPredicate, protocol.InvalidTransactionCountPredicate:
			// These decisions precede witness processing.
		case protocol.InvalidKeyRevealPredicate:
			view, err := r.Candidate().View()
			if err != nil {
				return errors.Join(storage.ErrConflictingSigningIntent, err)
			}
			count, err := view.KeyRevealCount()
			if err != nil {
				return errors.Join(storage.ErrConflictingSigningIntent, err)
			}
			if len(delivery.KeyRevealWitnesses) > count {
				return decisionConflict{errors.New("delivery witnesses exceed committed reveals")}
			}
		default:
			return decisionConflict{errors.New("unexpected durable delivery witness")}
		}
	}
	if count > len(delivery.KeyRevealWitnesses) {
		return decisionConflict{errors.New("missing durable delivery witness")}
	}
	if !local.Record.MatchesWitnessPrefix(delivery.KeyRevealWitnesses) {
		return decisionConflict{errors.New("result differs from durable delivery witness")}
	}
	return nil
}

// HistoryConflict carries a journal contradiction found while attaching a
// signer to authenticated installed history. Unsigned intents are excluded.
type HistoryConflict struct {
	decisionConflict
	Evidence []byte
}

type localDecisionConflict struct {
	ActiveAttempt                                 uint64
	Authorization                                 *protocol.DeliveryAuthorization `ssz-type:"optional-list"`
	Open, OpenPlan                                []byte
	OpenSignature                                 protocol.NativeSignature `ssz-max:"65536"`
	LocalResult, LocalSelection                   []byte
	PendingNotice                                 *protocol.RecoveryNotice       `ssz-type:"optional-list"`
	Notice                                        *protocol.SignedRecoveryNotice `ssz-type:"optional-list"`
	LocalResultSignature, LocalSelectionSignature protocol.NativeSignature       `ssz-max:"65536"`
	DeliveryRound, DeliveryTime                   uint64
	Delivery                                      []byte
	// Live conflicts carry a signed Record. For installed history the
	// canonical replay is backed by the retained signatures or proof.
	Result []byte
}

func (s *Signer) decisionConflictEvidence(h, attempt uint64, result []byte) ([]byte, error) {
	active, err := storage.ActiveAttempt(s.db, h, protocol.FirstAttempt)
	if err != nil {
		return nil, err
	}
	// A winner receives the signed authorization from the Validator and
	// therefore has no local Open or Selection signing slots.
	auth, err := storage.LatestAuthorization(s.db, h, s.schedule)
	if err != nil {
		return nil, err
	}
	evidence := localDecisionConflict{ActiveAttempt: active, Authorization: auth, Result: result}
	if attempt == 0 {
		attempt, _, err = s.localOpenDuty(h)
		if err != nil {
			return nil, err
		}
	}
	open := storage.NewSigningSlot(protocol.OpenSigning, h, max(attempt, protocol.FirstAttempt))
	evidence.Open, evidence.OpenPlan, err = open.ReadIntent(s.db)
	if err != nil {
		return nil, err
	}
	if signature, err := open.ReadSignature(s.db); err != nil {
		return nil, err
	} else if signature != nil {
		evidence.OpenSignature = *signature
	}
	for _, entry := range []struct {
		purpose   protocol.SigningPurpose
		materials *[]byte
		target    *protocol.NativeSignature
	}{
		{protocol.ResultSigning, &evidence.LocalResult, &evidence.LocalResultSignature},
		{protocol.SelectionSigning, &evidence.LocalSelection, &evidence.LocalSelectionSignature},
	} {
		slot := storage.NewSigningSlot(entry.purpose, h)
		_, *entry.materials, err = slot.ReadIntent(s.db)
		if err != nil {
			return nil, err
		}
		sig, err := slot.ReadSignature(s.db)
		if err != nil {
			return nil, err
		}
		if sig != nil {
			*entry.target = *sig
		}
	}
	round, err := storage.LatestNoticeRound(s.db, h)
	if err != nil {
		return nil, err
	}
	if round > 0 {
		// Only the latest reservation can be unsigned. A later round
		// requires a completed predecessor. Preserve both separately so
		// an interruption cannot hide an already signed authorization.
		signed, err := storage.NewSigningSlot(protocol.NoticeSigning, h, round).HasSignature(s.db)
		if err != nil {
			return nil, err
		}
		if !signed {
			evidence.PendingNotice, err = s.NoticeIntent(h, round)
			if err != nil {
				return nil, err
			}
			round--
		}
	}
	if round > 0 {
		evidence.Notice, err = s.completedNotice(h, round)
		if err != nil {
			return nil, err
		}
	}
	for obs, err := range storage.DeliveryHistory(s.db, h) {
		if err != nil {
			return nil, err
		}
		evidence.DeliveryRound, evidence.DeliveryTime, evidence.Delivery = obs.Round, obs.At, bytes.Clone(obs.Input)
		break
	}
	return protocol.MarshalSSZ(&evidence)
}

// Select an actual signed Open for evidence, even after an unsigned retry.
// An outstanding intent alone requires reconciliation, not a conflict proof.
func (s *Signer) localOpenDuty(h uint64) (uint64, bool, error) {
	var pending uint64
	for attempt, err := range storage.OpenIntentAttempts(s.db, h) {
		if err != nil {
			return 0, false, err
		}
		_, signed, err := s.readOpen(h, attempt)
		if err != nil {
			return 0, false, err
		}
		if signed {
			return attempt, true, nil
		}
		pending = attempt
	}
	return pending, false, nil
}

// Caller holds the signer lock. A signed Open remains an authenticated
// authorization for this height after closure, even if nobody bid.
func (s *Signer) checkNoAuction(h uint64) error {
	conflict := decisionConflict{errors.New("validator result conflicts with auction authorization")}
	attempt, signed, err := s.localOpenDuty(h)
	if err != nil {
		return err
	}
	if signed {
		return conflict
	}
	selected, _, err := s.Intent(h, protocol.SelectionSigning)
	if err != nil {
		return err
	}
	if selected != nil {
		return conflict
	}
	round, err := storage.LatestNoticeRound(s.db, h)
	if err != nil {
		return err
	}
	if round != 0 {
		return conflict
	}
	a, err := storage.LatestAuthorization(s.db, h, s.schedule)
	if err != nil {
		return err
	}
	if a != nil {
		return conflict
	}
	for _, err := range storage.DeliveryHistory(s.db, h) {
		if err != nil {
			return err
		}
		return conflict
	}
	// An unsigned intent or a Bid alone only requires reconciliation.
	// They cannot override a signed authorization from this same height.
	if attempt != 0 {
		return ErrUnsignedConflict
	}
	for _, err := range storage.BidOpens(s.db, h) {
		if err != nil {
			return err
		}
		return ErrUnsignedConflict
	}
	return nil
}
