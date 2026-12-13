package state

import (
	"errors"
	"math"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

const (
	HubConsumptionNamespace    uint16 = 14
	MaxDurationSeconds                = math.MaxInt64
	MinKeyRevealTimeout               = 2
	MaxKeyRevealTimeout               = math.MaxInt64
	MaxPendingKeyRequests             = 16
	MaxKeyRevealFeeResolutions        = MaxPendingKeyRequests + protocol.MaxRequestPrefix
)

type KeyRevealFeeAction uint8

const (
	KeyRevealFeeAdmit KeyRevealFeeAction = iota + 1
	KeyRevealFeeSettle
	KeyRevealFeeReject
	KeyRevealFeeRefundTip
)

type KeyRevealFeeResolution struct {
	Sequence uint64
	Action   KeyRevealFeeAction
}

type EndBlockResolution struct {
	Deposits      []protocol.DepositResolution
	KeyRevealFees []KeyRevealFeeResolution
}

type RequestContext struct {
	SignaturePolicy               protocol.SignaturePolicy
	Instance                      [32]byte
	Hub                           common.Address
	Height, ExecutionHeight, Time uint64
	Parent                        *BidState
	reveals                       []resolvedKeyReveal
	witnesses                     []protocol.KeyRevealSidecar
}

// EndNormal follows the EVM withdrawal and export phases. The bid and maturity
// use the still-frozen parent parameters before any queued update is accepted.
func (s *BidState) EndNormal(c RequestContext, index, amount uint64, requests []protocol.HubRequest) (EndBlockResolution, error) {
	if err := s.award(index, amount); err != nil {
		return EndBlockResolution{}, err
	}
	if err := s.matureParent(c.Time, c.ExecutionHeight); err != nil {
		return EndBlockResolution{}, err
	}
	return s.consumeRequests(c, requests)
}
func (s *BidState) consumeRequests(c RequestContext, requests []protocol.HubRequest) (EndBlockResolution, error) {
	if len(requests) > protocol.MaxRequestPrefix {
		return EndBlockResolution{}, errors.New("oversized Hub prefix")
	}
	var handedOver [protocol.MaxSequencers + 1]bool
	var outcomes EndBlockResolution
	if err := s.expirePendingKeys(c.Height, &outcomes); err != nil {
		return EndBlockResolution{}, err
	}
	if err := s.activatePendingKeys(c, &outcomes); err != nil {
		return EndBlockResolution{}, err
	}
	for _, r := range requests {
		transferred := r.Entity <= protocol.MaxSequencers && handedOver[r.Entity]
		accepted, err := s.consumeRequest(c, r, transferred, &outcomes)
		if err != nil {
			return EndBlockResolution{}, err
		}
		if accepted && r.Kind == protocol.AcceptOwner {
			handedOver[r.Entity] = true
		}
	}
	if len(outcomes.KeyRevealFees) > MaxKeyRevealFeeResolutions {
		return EndBlockResolution{}, errors.New("too many key reveal fee resolutions")
	}
	if len(requests)+len(c.reveals) > 0 {
		if err := s.commitConfig(); err != nil {
			return EndBlockResolution{}, err
		}
		if err := putValue(&s.Tree, CustodyNamespace, nil, &s.Custody); err != nil {
			return EndBlockResolution{}, err
		}
	}
	return outcomes, s.CommitLedger()
}

// ErrInvalidKeyReveal denotes an objective error in the committed candidate.
// Failure to open or decode a required parent leaf is a separate replay error.
var ErrInvalidKeyReveal = errors.New("invalid candidate key reveal")
var errNotPending = errors.New("no pending key request at sequence")

type KeyRevealFault struct {
	Locator protocol.KeyRevealFaultLocator
	Cause   error
}

func (e *KeyRevealFault) Error() string {
	return ErrInvalidKeyReveal.Error() + ": " + e.Cause.Error()
}

func (e *KeyRevealFault) Is(target error) bool { return target == ErrInvalidKeyReveal }
func (e *KeyRevealFault) Unwrap() error        { return e.Cause }

type resolvedKeyReveal struct {
	request protocol.HubRequest
	key     protocol.KeyRecord
}

func (c *RequestContext) AuthenticateKeyRevealCommitments(reveals []protocol.KeyRevealCommitment, witnesses []protocol.KeyRevealSidecar) error {
	return c.resolveKeyReveals(reveals, witnesses, false, nil)
}

// ApplyFinalizedKeyReveals replays a proven outcome against the authenticated parent.
func (c *RequestContext) ApplyFinalizedKeyReveals(reveals []protocol.KeyRevealCommitment, fault *protocol.KeyRevealFaultLocator) error {
	return c.resolveKeyReveals(reveals, nil, true, fault)
}

func (c *RequestContext) resolveKeyReveals(reveals []protocol.KeyRevealCommitment, witnesses []protocol.KeyRevealSidecar, finalized bool, fault *protocol.KeyRevealFaultLocator) error {
	if len(reveals) > protocol.MaxKeyRevealsPerCandidate || len(witnesses) > len(reveals) {
		return errors.New("key reveal list exceeds candidate limit")
	}
	if !c.SignaturePolicy.Known() {
		return protocol.ErrUnknownSignatureProfile
	}
	resolved := make([]resolvedKeyReveal, 0, len(reveals))
	var previousSequence uint64
	for i, v := range reveals {
		var sidecar *protocol.KeyRevealSidecar
		if i < len(witnesses) {
			sidecar = &witnesses[i]
		}
		var stage protocol.KeyRevealFaultStage
		if fault != nil && int(fault.Index) == i {
			stage = fault.Stage
		}
		reveal, err := c.authenticateKeyReveal(v, sidecar, i, previousSequence, finalized, stage)
		if err != nil {
			return err
		}
		resolved = append(resolved, reveal)
		previousSequence = v.Sequence
	}
	c.reveals, c.witnesses = resolved, witnesses
	return nil
}

func (c *RequestContext) KeyRevealWitnesses() []protocol.KeyRevealSidecar { return c.witnesses }

func (c *RequestContext) authenticateKeyReveal(v protocol.KeyRevealCommitment, sidecar *protocol.KeyRevealSidecar, index int, previousSequence uint64, finalized bool, claimed protocol.KeyRevealFaultStage) (resolvedKeyReveal, error) {
	var zero resolvedKeyReveal
	fault := func(stage protocol.KeyRevealFaultStage, cause error) (resolvedKeyReveal, error) {
		locator := protocol.KeyRevealFaultLocator{Index: uint8(index), Stage: stage} // #nosec G115 -- bounded candidate list index.
		return zero, &KeyRevealFault{Locator: locator, Cause: cause}
	}
	if v.Sequence <= previousSequence {
		return fault(protocol.KeyRevealFaultSequence, errors.New("key reveals must be strictly ordered"))
	}
	if v.Sequence > c.Parent.ConsumedSequence {
		return fault(protocol.KeyRevealFaultCursor, errNotPending)
	}
	r, err := c.Parent.PendingKeyRequestAt(v.Sequence, c.Height)
	if errors.Is(err, errNotPending) || errors.Is(err, errKeyRevealExpired) {
		return fault(protocol.KeyRevealFaultStatus, err)
	}
	if err != nil {
		return zero, err
	}
	if r.Instance != c.Instance || r.Sequence != v.Sequence || !r.KeyRequest() {
		return zero, errors.New("invalid authenticated pending request")
	}
	if v.KeyID != r.KeyID {
		return fault(protocol.KeyRevealFaultKeyID, errors.New("key reveal differs from pending KeyID"))
	}
	if !c.SignaturePolicy.Allows(v.Algorithm) {
		return fault(protocol.KeyRevealFaultAlgorithm, protocol.ErrUnsupportedSignatureAlgorithm)
	}
	var outcome protocol.KeyRevealOutcome
	if finalized {
		outcome = protocol.KeyRevealValid
		switch claimed {
		case protocol.KeyRevealFaultPublicKey:
			outcome = protocol.KeyRevealInvalidPublicKey
		case protocol.KeyRevealFaultPoP:
			outcome = protocol.KeyRevealInvalidPoP
		}
	} else {
		var err error
		outcome, err = c.SignaturePolicy.VerifyKeyRevealWitness(protocol.NetworkInstanceID(c.Instance), v, protocol.SignDigest(r.ProofDigest(c.Hub)), sidecar)
		if err != nil {
			return zero, err
		}
	}
	switch outcome {
	case protocol.KeyRevealValid:
		return resolvedKeyReveal{r, protocol.KeyRecord{Algorithm: v.Algorithm, KeyID: v.KeyID}}, nil
	case protocol.KeyRevealInvalidPublicKey:
		return fault(protocol.KeyRevealFaultPublicKey, errors.New("incorrect encoded public key"))
	case protocol.KeyRevealInvalidPoP:
		return fault(protocol.KeyRevealFaultPoP, protocol.ErrInvalidSignatureValues)
	default:
		return zero, errors.New("unknown key reveal outcome")
	}
}

func (s *BidState) activatePendingKeys(c RequestContext, outcomes *EndBlockResolution) error {
	for _, reveal := range c.reveals {
		r := reveal.request
		rec, ok := s.Request(r.Sequence)
		if !ok || rec.Status != PendingKey {
			return errors.New("missing working pending key request")
		}
		accepted, err := s.applyRequest(c, r, &rec, false, reveal.key)
		if err != nil {
			return err
		}
		rec.recordOutcome(c, accepted)
		if err := s.finishPendingKey(r, &rec); err != nil {
			return err
		}
		outcomes.resolveKey(r, KeyRevealFeeSettle, accepted)
	}
	return nil
}

func (s *BidState) consumeRequest(c RequestContext, r protocol.HubRequest, transferred bool, outcomes *EndBlockResolution) (bool, error) {
	if s.ConsumedSequence == math.MaxUint64 || r.Sequence != s.ConsumedSequence+1 {
		return false, errors.New("hub request sequence mismatch")
	}
	if r.Instance != c.Instance || r.EnqueuedHeight == 0 || r.EnqueuedHeight > c.Height {
		return false, errors.New("hub request domain or enqueue height mismatch")
	}
	rec := RequestRecord{ID: r.ID(c.Hub), Sequence: r.Sequence, Entity: r.Entity, Amount: r.GweiAmount, Kind: r.Kind, Applicant: Address(r.Applicant), Recipient: Address(r.Recipient)}
	accepted := false
	var err error
	switch {
	case r.Kind == protocol.AppointValidator && r.KeyID == s.ValidatorKey.KeyID:
		accepted, err = s.applyRequest(c, r, &rec, transferred, s.ValidatorKey)
	case r.KeyRequest():
		err = s.stageKeyRequest(c, r, &rec, transferred)
	default:
		accepted, err = s.applyRequest(c, r, &rec, transferred, protocol.KeyRecord{})
	}
	if err != nil {
		return false, err
	}
	if rec.Status != PendingKey {
		rec.recordOutcome(c, accepted)
	}
	switch {
	case r.KeyRequest():
		if rec.Status == PendingKey {
			outcomes.resolveKey(r, KeyRevealFeeAdmit, false)
		} else {
			outcomes.resolveKey(r, KeyRevealFeeReject, false)
		}
	case r.Kind == protocol.FundRewards || r.Kind == protocol.TopUp:
		outcomes.Deposits = append(outcomes.Deposits, protocol.DepositResolution{Request: r, Accepted: accepted})
	case accepted && (r.Kind == protocol.Exit || r.Kind == protocol.AcceptOwner):
		sequence, err := s.PendingRotationBySequencer(r.Entity)
		if err != nil {
			return false, err
		}
		if sequence != 0 {
			pending, err := s.PendingKeyRequest(sequence)
			if err != nil {
				return false, err
			}
			if pending.Kind != protocol.SetSequencerKey || pending.Entity != r.Entity {
				return false, errors.New("pending rotation index misdirected")
			}
			if err := s.cancelPendingKey(pending, outcomes); err != nil {
				return false, err
			}
		}
	}
	s.ConsumedSequence = r.Sequence
	if err := storeItem(&s.Tree, RequestRecordNamespace, r.Sequence, &rec); err != nil {
		return false, err
	}
	return accepted, nil
}

func (r *RequestRecord) recordOutcome(c RequestContext, accepted bool) {
	if !accepted {
		r.Status = Rejected
		return
	}
	switch r.Kind {
	case protocol.WithdrawPrincipal, protocol.ClaimBid, protocol.ClaimReward:
		r.Status = Reserved
		r.AcceptedHeight, r.AcceptedTime = c.Height, c.Time
	default:
		r.Status = Accepted
	}
}

func (s *BidState) applyRequest(c RequestContext, r protocol.HubRequest, rec *RequestRecord, transferred bool, key protocol.KeyRecord) (bool, error) {
	m, exists := s.Members[r.Entity]
	parent, parentExists := c.Parent.Members[r.Entity]
	owner := !transferred && parentExists && parent.Owner == Address(r.Applicant) && m.Owner == parent.Owner
	switch r.Kind {
	case protocol.FundRewards:
		if r.Entity != 0 || r.GweiAmount == 0 || r.GweiAmount > math.MaxUint64-s.Custody.RewardPoolGwei {
			return false, nil
		}
		s.Custody.RewardPoolGwei += r.GweiAmount
		return true, nil
	case protocol.TopUp:
		if !parentExists || m.Exiting || m.CreationHeight >= r.EnqueuedHeight || r.GweiAmount == 0 || r.GweiAmount > math.MaxUint64-s.Custody.BondGwei {
			return false, nil
		}
		m.ActiveGwei += r.GweiAmount
		m.Qualify(c.Parent.MinBond)
		s.Custody.BondGwei += r.GweiAmount
	case protocol.CreateSequencer:
		if !s.canCreateSequencer(r) {
			return false, nil
		}
		r.Entity = uint64(len(s.Members) + 1)
		rec.Entity = r.Entity
		m = Member{Key: key, Owner: Address(r.Applicant), Beneficiary: Address(r.Beneficiary), CreationHeight: c.Height, Permission: true, ActiveGwei: r.GweiAmount}
		m.Qualify(c.Parent.MinBond)
		s.Custody.BondGwei += r.GweiAmount
	case protocol.WithdrawPrincipal, protocol.ClaimBid, protocol.ClaimReward:
		return s.reserveRequest(r, rec, c.Time, c.ExecutionHeight, c.Parent.Delay, c.Parent.MinBond, owner)
	case protocol.SetParameters:
		return s.parameters(r.Entity, r.Values), nil
	case protocol.AppointValidator:
		return s.appointValidator(r.Recipient, key)
	default:
		if !exists || !applyRole(c, r, &m, parent, owner, s, key) {
			return false, nil
		}
	}
	s.Members[r.Entity] = m
	return true, s.putMember(r.Entity, m)
}

func (s *BidState) appointValidator(beneficiary common.Address, key protocol.KeyRecord) (bool, error) {
	if beneficiary == (common.Address{}) {
		return false, nil
	}
	if s.ValidatorKey.KeyID != key.KeyID {
		if s.keyInUse(key.KeyID, 0) {
			return false, nil
		}
		if _, err := s.commitKey(key); err != nil {
			return false, err
		}
		s.ValidatorKey = key
	}
	s.Validator = Address(beneficiary)
	return true, nil
}

func applyRole(c RequestContext, r protocol.HubRequest, m *Member, parent Member, owner bool, s *BidState, key protocol.KeyRecord) bool {
	switch r.Kind {
	case protocol.Exit:
		if !owner || m.Exiting {
			return false
		}
		m.Exiting = true
		m.Qualify(c.Parent.MinBond)
	case protocol.ApproveSequencer, protocol.RevokeSequencer:
		if m.Exiting {
			return false
		}
		m.Permission = r.Kind == protocol.ApproveSequencer
	case protocol.RestoreSequencer:
		if m.Exiting || !m.SlashRestricted {
			return false
		}
		m.SlashRestricted = false
	case protocol.SetSequencerKey:
		if !owner || m.Exiting || m.Key.KeyID == key.KeyID || s.keyInUse(key.KeyID, r.Entity) {
			return false
		}
		m.Key = key
	case protocol.ConfigurePayout:
		if !owner || m.Exiting || r.Recipient == (common.Address{}) {
			return false
		}
		m.Beneficiary = Address(r.Recipient)
	case protocol.NominateOwner, protocol.AcceptOwner:
		return transferOwner(r, m, parent, owner)
	default:
		return false
	}
	return true
}

func transferOwner(r protocol.HubRequest, m *Member, parent Member, owner bool) bool {
	switch r.Kind {
	case protocol.NominateOwner:
		if !owner || m.Exiting {
			return false
		}
		m.Nomination = Nomination{}
		if r.Recipient != (common.Address{}) {
			m.Nomination = Nomination{Address(r.Recipient), r.Sequence}
		}
	case protocol.AcceptOwner:
		if m.Exiting || parent.Nominee == (Address{}) || parent.Nomination != m.Nomination || parent.Nominee != Address(r.Applicant) || r.Values[0] != parent.RequestSequence {
			return false
		}
		m.Owner = m.Nominee
		m.Nomination = Nomination{}
	}
	return true
}

// The working role table owns occupied keys. The retained KeyRecords are
// historical verification material and place no restriction on later reuse.
func (s *BidState) keyInUse(keyID protocol.Hash, except uint64) bool {
	if s.ValidatorKey.KeyID == keyID {
		return true
	}
	for i, m := range s.Members {
		if i != except && keyID == m.Key.KeyID {
			return true
		}
	}
	return false
}

func (s *BidState) parameters(family uint64, v [5]uint64) bool {
	switch family {
	case 1:
		p := protocol.DAParameters{BlobWeight: v[0], ExecutionWeight: v[1], Rate: v[2], Minimum: v[3], Maximum: v[4]}
		if p.Rate == 0 || p.BlobWeight|p.ExecutionWeight == 0 || p.Minimum > p.Maximum {
			return false
		}
		s.DA = p
	case 2:
		if v[0] == 0 || v[1] == 0 || v[2] > v[0] || v[3] != 0 || v[4] != 0 {
			return false
		}
		s.MinBond, s.MaxBid, s.SlashGwei = v[0], v[1], v[2]
	case 3:
		if v[1] > MaxDurationSeconds || v[2] > MaxDurationSeconds || v[3] != 0 || v[4] != 0 {
			return false
		}
		s.FixedReward, s.JailSeconds, s.Delay = v[0], v[1], v[2]
	case 4:
		if v[0] < MinKeyRevealTimeout || v[0] > MaxKeyRevealTimeout || v[1]|v[2]|v[3]|v[4] != 0 {
			return false
		}
		s.KeyRevealTimeout = v[0]
	case 5:
		next := s.Execution
		if v[0]|v[1]|v[2] == 0 || v[3]|v[4] != 0 {
			return false
		}
		for i, field := range []*uint64{&next.TargetGasLimit, &next.MaxTransactions, &next.MaxCandidateBytes} {
			if v[i] == 0 {
				continue
			}
			if v[i] <= *field {
				return false
			}
			*field = v[i]
		}
		if next.Validate(s.Execution.TargetGasLimit) != nil {
			return false
		}
		s.Execution = next
	default:
		return false
	}
	return true
}
