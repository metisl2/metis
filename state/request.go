package state

import (
	"errors"
	"maps"
	"math"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

const (
	HubConsumptionNamespace    uint16 = 14
	MaxDurationSeconds                = math.MaxInt64
	MinKeyRevealTimeout               = 2
	MaxKeyRevealTimeout               = math.MaxInt64
	MaxPendingKeyRequests             = 64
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

const MaxIdentityUpdates = PaymentLimit + protocol.MaxRequestPrefix + protocol.MaxKeyRevealsPerCandidate

type IdentityUpdate struct {
	Index      uint64
	Owner      common.Address
	Exiting    bool
	Nominee    common.Address
	Nomination uint64
}

func (m Member) HubIdentity(index uint64) IdentityUpdate {
	if m.Exited {
		return IdentityUpdate{Index: index}
	}
	return IdentityUpdate{index, common.Address(m.Owner), m.Exiting, common.Address(m.Nominee), m.RequestSequence}
}

type EndBlockResolution struct {
	ConsumedSequence uint64
	Rewards          Rewards
	Identities       []IdentityUpdate
	Deposits         []protocol.DepositResolution
	KeyRevealFees    []KeyRevealFeeResolution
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

// BidPayment is the entire auction input needed at EndBlock. Its zero
// value denotes validator production. A winning price of zero is distinct.
type BidPayment struct {
	index, gwei uint64
	auction     bool
}

func WinningBid(index, gwei uint64) BidPayment { return BidPayment{index, gwei, true} }

// EndNormal follows the EVM withdrawal and export phases. The bid and maturity
// use the still-frozen parent parameters before any queued update is accepted.
func (s *BidState) EndNormal(c RequestContext, bid BidPayment, requests []protocol.HubRequest) (EndBlockResolution, error) {
	rewards := Rewards{Coinbase: common.Address(c.Parent.Validator), ValidatorBeneficiary: common.Address(c.Parent.Validator)}
	if !bid.auction {
		s.Custody.PendingPenaltyGwei = 0
		if err := putValue(&s.Tree, CustodyNamespace, nil, &s.Custody); err != nil {
			return EndBlockResolution{}, err
		}
	} else {
		if err := c.Parent.ValidateBid(bid.index, bid.gwei); err != nil {
			return EndBlockResolution{}, err
		}
		var err error
		rewards, err = s.award(bid.index, bid.gwei)
		if err != nil {
			return EndBlockResolution{}, err
		}
	}
	if err := s.matureParent(c.Time, c.ExecutionHeight); err != nil {
		return EndBlockResolution{}, err
	}
	out, err := s.consumeRequests(c, requests)
	if err != nil {
		return EndBlockResolution{}, err
	}
	out.Rewards = rewards
	out.ConsumedSequence = s.ConsumedSequence
	if err = s.reconcile(c.Parent, &out, requests); err != nil {
		return EndBlockResolution{}, err
	}
	return out, s.Tree.Err()
}
func (s *BidState) consumeRequests(c RequestContext, requests []protocol.HubRequest) (EndBlockResolution, error) {
	if len(requests) > protocol.MaxRequestPrefix {
		return EndBlockResolution{}, errors.New("oversized Hub prefix")
	}
	handedOver := make(map[uint64]bool)
	var proposals []protocol.HubRequest
	var outcomes EndBlockResolution
	if err := s.expirePendingKeys(c.Height, &outcomes); err != nil {
		return EndBlockResolution{}, err
	}
	if err := s.activatePendingKeys(c, &outcomes); err != nil {
		return EndBlockResolution{}, err
	}
	for _, r := range requests {
		if !protocol.ValidRequestKind(r.Kind) {
			return EndBlockResolution{}, errors.New("unsupported request kind")
		}
		if r.Kind == protocol.SetParameters && r.Entity == 2 {
			proposals = append(proposals, r)
		}
		transferred := handedOver[r.Entity]
		accepted, err := s.consumeRequest(c, r, transferred, &outcomes)
		if err != nil {
			return EndBlockResolution{}, err
		}
		if accepted && r.Kind == protocol.AcceptOwner {
			handedOver[r.Entity] = true
		}
	}
	// Test every increase against the final working membership and the same parent threshold.
	for _, r := range proposals {
		if r.Values[0] > c.Parent.MinBond && len(s.Registered) > 0 && !s.hasRecoverable(r.Values[0], nil) {
			continue
		}
		if !s.parameters(2, r.Values) {
			continue
		}
		rec, ok := s.Request(r.Sequence)
		if !ok {
			return EndBlockResolution{}, errors.New("missing governance request")
		}
		rec.recordOutcome(c, true)
		if err := storeItem(&s.Tree, RequestRecordNamespace, r.Sequence, &rec); err != nil {
			return EndBlockResolution{}, err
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

type revealSource uint8

const (
	signedSidecars revealSource = iota
	committedOutcome
)

func (c *RequestContext) AuthenticateKeyRevealCommitments(reveals []protocol.KeyRevealCommitment, witnesses []protocol.KeyRevealSidecar) error {
	return c.resolveKeyReveals(reveals, witnesses, signedSidecars, nil)
}

// ReplayKeyReveals checks the claimed outcome against the authenticated parent.
// Callers establish the proof separately.
func (c *RequestContext) ReplayKeyReveals(reveals []protocol.KeyRevealCommitment, fault *protocol.KeyRevealFaultLocator) error {
	return c.resolveKeyReveals(reveals, nil, committedOutcome, fault)
}

func (c *RequestContext) resolveKeyReveals(reveals []protocol.KeyRevealCommitment, witnesses []protocol.KeyRevealSidecar, source revealSource, fault *protocol.KeyRevealFaultLocator) error {
	if len(witnesses) > len(reveals) {
		return protocol.ErrKeyRevealUnavailable
	}
	if len(reveals) > protocol.MaxKeyRevealsPerCandidate {
		return errors.New("key reveal list exceeds candidate limit")
	}
	if !c.SignaturePolicy.Known() {
		return protocol.ErrUnknownProtocolVersion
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
		reveal, err := c.authenticateKeyReveal(v, sidecar, i, previousSequence, source, stage)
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

func (c *RequestContext) authenticateKeyReveal(v protocol.KeyRevealCommitment, sidecar *protocol.KeyRevealSidecar, index int, previousSequence uint64, source revealSource, claimed protocol.KeyRevealFaultStage) (resolvedKeyReveal, error) {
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
	if source == committedOutcome {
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
	case r.Kind == protocol.FundRewards || r.Kind == protocol.TopUp || r.Kind == protocol.TopUpBid:
		outcomes.Deposits = append(outcomes.Deposits, protocol.DepositResolution{Request: r, Accepted: accepted})
	case accepted && (r.Kind == protocol.Exit || r.Kind == protocol.ForceRemoveSequencer || r.Kind == protocol.AcceptOwner):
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
		if (protocol.HubRequest{Kind: r.Kind}).KeyRequest() && r.RejectionReason == NoRejection {
			r.RejectionReason = RoleNotEligible
		}
		return
	}
	switch r.Kind {
	case protocol.WithdrawPrincipal, protocol.WithdrawBidBalance:
		r.Status = Reserved
		r.AcceptedHeight, r.AcceptedTime = c.Height, c.Time
	default:
		r.Status = Accepted
	}
}

func (s *BidState) applyRequest(c RequestContext, r protocol.HubRequest, rec *RequestRecord, transferred bool, key protocol.KeyRecord) (bool, error) {
	switch r.Kind {
	case protocol.SetParameters:
		if r.Entity == 2 {
			return false, nil
		}
		return s.parameters(r.Entity, r.Values), nil
	case protocol.AppointValidator:
		if r.Recipient != (common.Address{}) && key.KeyID != s.ValidatorKey.KeyID && s.keyInUse(key.KeyID) {
			rec.RejectionReason = KeyInUse
			return false, s.Tree.Err()
		}
		return s.appointValidator(r.Recipient, key)
	case protocol.FundRewards:
		if r.Entity != 0 || r.Applicant != protocol.TreasuryAddress() || r.Recipient != (common.Address{}) || r.GweiAmount == 0 || r.GweiAmount > math.MaxUint64-s.Custody.RewardPoolGwei {
			return false, errors.New("invalid reward pool funding or overflow")
		}
		s.Custody.RewardPoolGwei += r.GweiAmount
		return true, nil
	case protocol.CreateSequencer:
		return s.activateSequencer(c.Height, r, rec, key)
	}
	return s.applyMemberRequest(c, r, rec, transferred, key)
}

func (s *BidState) applyMemberRequest(c RequestContext, r protocol.HubRequest, rec *RequestRecord, transferred bool, key protocol.KeyRecord) (bool, error) {
	if r.Kind == protocol.TopUp || r.Kind == protocol.TopUpBid {
		if r.Applicant == (common.Address{}) || r.Recipient != r.Applicant || r.GweiAmount == 0 {
			return false, errors.New("invalid member deposit")
		}
	}
	if !c.Parent.HasMemberIndex(r.Entity) {
		return false, nil
	}
	m, exists, err := s.loadMember(r.Entity)
	if err != nil || !exists {
		return false, err
	}
	parent, ok, err := c.Parent.MemberAt(r.Entity)
	if err != nil || !ok {
		return false, err
	}
	if parent.CreationHeight >= r.EnqueuedHeight {
		return false, nil
	}
	owner := !transferred && parent.Owner == Address(r.Applicant) && m.Owner == parent.Owner
	switch r.Kind {
	case protocol.TopUp, protocol.TopUpBid:
		if !owner || m.Exiting {
			return false, nil
		}
		balance, total := &m.ActiveGwei, &s.Custody.BondGwei
		if r.Kind == protocol.TopUpBid {
			balance, total = &m.BidBalanceGwei, &s.Custody.BidBalanceGwei
		}
		if r.GweiAmount > math.MaxUint64-*balance || r.GweiAmount > math.MaxUint64-*total {
			return false, nil
		}
		*balance += r.GweiAmount
		*total += r.GweiAmount
	case protocol.WithdrawPrincipal, protocol.WithdrawBidBalance:
		return s.reserveRequest(r, rec, c.Time, c.ExecutionHeight, c.Parent.Delay, owner)
	default:
		if !c.Parent.IsRegistered(r.Entity) || !s.IsRegistered(r.Entity) {
			return false, nil
		}
		if r.Kind == protocol.SetSequencerKey && owner && !m.Exiting && s.keyInUse(key.KeyID) {
			rec.RejectionReason = KeyInUse
			return false, s.Tree.Err()
		}
		if !applyRole(c, r, &m, parent, owner, s, key) {
			return false, s.Tree.Err()
		}
	}
	s.Members[r.Entity] = m
	return true, s.putMember(r.Entity, m)
}

func (s *BidState) activateSequencer(height uint64, r protocol.HubRequest, rec *RequestRecord, key protocol.KeyRecord) (bool, error) {
	if rec.RejectionReason = s.creationRejection(r); rec.RejectionReason != NoRejection {
		return false, s.Tree.Err()
	}
	if r.GweiAmount > math.MaxUint64-s.Custody.BondGwei {
		return false, nil
	}
	var i uint64
	if s.HasSequencerIndex {
		i = s.LastSequencerIndex + 1
	}
	for _, ns := range []uint16{IdentityNamespace, SequencerBondNamespace, DisciplineNamespace, NominationNamespace} {
		if s.Tree.leafAt(hash(keyDomain, s.Tree.network[:], le16(ns), indexKey(i))) != nil {
			return false, errors.New("allocated member path")
		}
	}
	rec.Entity = i
	m := Member{Key: key, Owner: Address(r.Applicant), Beneficiary: Address(r.Beneficiary), CreationHeight: height, Permission: true, ActiveGwei: r.GweiAmount}
	s.Custody.BondGwei += r.GweiAmount
	s.Members[i] = m
	s.Registered = append(s.Registered, i)
	s.LastSequencerIndex, s.HasSequencerIndex = i, true
	return true, s.putMember(i, m)
}

func (s *BidState) hasRecoverable(minimum uint64, except *uint64) bool {
	for _, i := range s.Registered {
		if (except == nil || i != *except) && s.Members[i].Recoverable(minimum) {
			return true
		}
	}
	return false
}

func (s *BidState) appointValidator(beneficiary common.Address, key protocol.KeyRecord) (bool, error) {
	if beneficiary == (common.Address{}) {
		return false, nil
	}
	if s.ValidatorKey.KeyID != key.KeyID {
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
	case protocol.Exit, protocol.ForceRemoveSequencer:
		if r.Kind == protocol.Exit && !owner || r.Kind == protocol.ForceRemoveSequencer && m.ActiveGwei >= c.Parent.MinBond {
			return false
		}
		pos, _ := slices.BinarySearch(s.Registered, r.Entity)
		s.Registered = slices.Delete(s.Registered, pos, pos+1)
		m.Nomination = Nomination{}
		m.Exiting = true
		m.Exited = m.settled()
	case protocol.ApproveSequencer, protocol.RevokeSequencer:
		if r.Kind == protocol.RevokeSequencer && m.Recoverable(c.Parent.MinBond) && !s.hasRecoverable(c.Parent.MinBond, &r.Entity) {
			return false
		}
		m.Permission = r.Kind == protocol.ApproveSequencer
	case protocol.RestoreSequencer:
		if m.Exiting || !m.SlashRestricted {
			return false
		}
		m.SlashRestricted = false
	case protocol.SetSequencerKey:
		if !owner || m.Exiting {
			return false
		}
		s.Tree.removeTyped(SequencerByKeyNamespace, m.Key.KeyID[:])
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
func (s *BidState) keyInUse(id protocol.Hash) bool {
	if s.ValidatorKey.KeyID == id {
		return true
	}
	_, found := readLedgerValue[uint64](&s.Tree, SequencerByKeyNamespace, id[:])
	return found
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
		if !ValidAuction(v[0], v[1], v[2], v[3], v[4]) {
			return false
		}
		s.MinBond, s.MaxBid, s.SlashBPS, s.MaxBondGwei, s.MaxBondBoostBPS = v[0], v[1], v[2], v[3], v[4]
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

// Reconstruct the five custody components from deposits, new reservations and
// the parent FIFO. Independently compare member deltas over touched indices.
func (s *BidState) reconcile(parent *BidState, out *EndBlockResolution, requests []protocol.HubRequest) error {
	if err := s.validateRegistered(); err != nil {
		return err
	}
	var active, bid, pending, pool big.Int
	amounts := []*big.Int{&active, &bid, &pending, &pool}
	add := func(v *big.Int, x uint64) { v.Add(v, new(big.Int).SetUint64(x)) }
	sub := func(v *big.Int, x uint64) { v.Sub(v, new(big.Int).SetUint64(x)) }
	for _, d := range out.Deposits {
		if !d.Accepted {
			continue
		}
		switch d.Request.Kind {
		case protocol.TopUp, protocol.CreateSequencer:
			add(&active, d.Request.GweiAmount)
		case protocol.TopUpBid:
			add(&bid, d.Request.GweiAmount)
		case protocol.FundRewards:
			add(&pool, d.Request.GweiAmount)
		}
	}
	for _, r := range requests {
		if r.Kind != protocol.WithdrawPrincipal && r.Kind != protocol.WithdrawBidBalance {
			continue
		}
		rec, ok := s.Request(r.Sequence)
		if !ok {
			return errors.New("missing withdrawal record")
		}
		if rec.Status == Reserved {
			if r.Kind == protocol.WithdrawPrincipal {
				sub(&active, r.GweiAmount)
			} else {
				sub(&bid, r.GweiAmount)
			}
			add(&pending, r.GweiAmount)
		}
	}
	for j := parent.Ledger.Meta.Head; j < s.Ledger.Meta.Head; j++ {
		seq := readItem[uint64](&parent.Tree, PaymentItemNamespace, j)
		r, ok := parent.Request(seq)
		if !ok {
			return errors.New("missing paid principal")
		}
		sub(&pending, r.Amount)
	}
	sub(&pool, out.Rewards.PaidFixedRewardGwei)
	sub(&bid, out.Rewards.BidGwei)
	prior := parent.Custody
	final := s.Custody
	if final.PendingPenaltyGwei != 0 {
		return errors.New("unreleased penalty")
	}
	for j, v := range amounts {
		add(v, []uint64{prior.BondGwei, prior.BidBalanceGwei, prior.UnpaidPrincipalGwei, prior.RewardPoolGwei}[j])
		if !v.IsUint64() || v.Uint64() != []uint64{final.BondGwei, final.BidBalanceGwei, final.UnpaidPrincipalGwei, final.RewardPoolGwei}[j] {
			return errors.New("custody settlement mismatch")
		}
	}
	return s.reconcileMembers(parent, out, amounts[:3])
}

func (s *BidState) reconcileMembers(parent *BidState, out *EndBlockResolution, totals []*big.Int) error {
	for _, i := range slices.Sorted(maps.Keys(s.Members)) {
		m := s.Members[i]
		old, _, err := parent.MemberAt(i)
		if err != nil {
			return err
		}
		if m.HubIdentity(i) != old.HubIdentity(i) {
			out.Identities = append(out.Identities, m.HubIdentity(i))
		}
		for j, v := range totals {
			v.Sub(v, new(big.Int).SetUint64([]uint64{m.ActiveGwei, m.BidBalanceGwei, m.PendingGwei}[j]))
			v.Add(v, new(big.Int).SetUint64([]uint64{old.ActiveGwei, old.BidBalanceGwei, old.PendingGwei}[j]))
		}
	}
	prior := parent.Custody
	for j, v := range totals {
		if !v.IsUint64() || v.Uint64() != []uint64{prior.BondGwei, prior.BidBalanceGwei, prior.UnpaidPrincipalGwei}[j] {
			return errors.New("member custody mismatch")
		}
	}
	if len(out.Identities) > MaxIdentityUpdates {
		return errors.New("too many identity updates")
	}
	return nil
}

// SequencerByKey resolves a current binding. A retained key record alone is not a binding.
func (s *BidState) SequencerByKey(id protocol.Hash) (uint64, bool, error) {
	index, found := readLedgerValue[uint64](&s.Tree, SequencerByKeyNamespace, id[:])
	if !found || s.Tree.Err() != nil {
		return 0, false, s.Tree.Err()
	}
	m, ok, err := s.MemberAt(index)
	if err != nil {
		return 0, false, err
	}
	if !ok || m.Key.KeyID != id {
		return 0, false, errors.New("inconsistent sequencer key binding")
	}
	return index, true, nil
}
