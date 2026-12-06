// Package signer persists signing obligations and responses for a single operator.
package signer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

type Backend interface {
	PublicKey() protocol.KeyRecord
	Address() common.Address
	SignDigest(context.Context, common.Hash) (protocol.NativeSignature, error)
}

type FinalizedSource interface {
	Confirm(context.Context, l1source.Anchor) error
}

// Signer stores exact intents and responses independently of either application database.
type Signer struct {
	coordinator    sync.Mutex
	checked        protocol.Head
	source         FinalizedSource
	mu             sync.Mutex
	db             ethdb.KeyValueStore
	backend        Backend
	publicKey      protocol.KeyRecord
	OnSigningStage func(protocol.SigningPurpose, string)
	// SigningGuard is installed before the signer begins serving requests.
	SigningGuard func() error
}

func Open(dir string, backend Backend, key protocol.KeyRecord, source FinalizedSource) (*Signer, error) {
	if source == nil {
		return nil, errors.New("independent finalized source required")
	}
	if backend == nil || !backend.PublicKey().Equal(key) {
		return nil, errors.New("signing backend does not match operator public key")
	}
	db, err := storage.OpenSignerJournal(dir)
	if err != nil {
		return nil, err
	}
	key.PublicKey = bytes.Clone(key.PublicKey)
	return &Signer{db: db, backend: backend, publicKey: key, source: source}, nil
}
func (s *Signer) Close() error { return s.db.Close() }

type Clock interface{ Now() uint64 }

type deadline struct {
	clock Clock
	end   uint64
}

func (s *Signer) SignOpen(ctx context.Context, o *protocol.Open, plan []byte) (protocol.NativeSignature, error) {
	sig, _, err := seal(ctx, s, o.Instance, o.ProtocolProfile, o.Height, protocol.OpenSigning, o, plan, nil, o.Attempt)
	return sig, err
}

func (s *Signer) SignBid(ctx context.Context, o *protocol.Open, b *protocol.Bid, original []byte, clock Clock) (protocol.NativeSignature, error) {
	sig, _, err := seal(ctx, s, o.Instance, o.ProtocolProfile, o.Height, protocol.BidSigning, b, original, &deadline{clock, o.BidDeadline}, o.Attempt, b.Amount)
	return sig, err
}

func (s *Signer) SignSelection(ctx context.Context, o *protocol.Open, selected *protocol.Selection, materials []byte, clock Clock) (protocol.NativeSignature, error) {
	sig, _, err := seal(ctx, s, o.Instance, o.ProtocolProfile, o.Height, protocol.SelectionSigning, selected, materials, &deadline{clock, o.SelectionDeadline})
	return sig, err
}

func (s *Signer) SignResult(ctx context.Context, h *protocol.ResultHeader, materials []byte) (protocol.NativeSignature, error) {
	ctx, end := telemetry.Start(ctx, "auction", "result_sign")
	sig, fresh, err := seal(ctx, s, h.Instance, h.ProtocolProfile, h.Height, protocol.ResultSigning, h, materials, nil)
	if t := telemetry.From(ctx); fresh && t != nil {
		t.Signed.WithLabelValues(telemetry.Kind(h.Kind)).Inc()
	}
	end(telemetry.Result(err))
	return sig, err
}

func (s *Signer) SignNotice(ctx context.Context, n *protocol.RecoveryNotice) (protocol.NativeSignature, error) {
	sig, fresh, err := seal(ctx, s, common.Hash(n.NetworkInstanceID), common.Hash(n.SourceProtocolProfileID), uint64(n.H), protocol.NoticeSigning, n, nil, nil, n.RecoveryRound)
	if t := telemetry.From(ctx); fresh && t != nil {
		t.Recovery.WithLabelValues("notice_signed").Inc()
		t.Recovery.WithLabelValues("round_started").Inc()
	}
	return sig, err
}

// Scope distinguishes open attempts, bid revisions and authorized recovery rounds.
// Selection and all result kinds share their respective height-wide responsibilities.
func seal[T protocol.Open | protocol.Bid | protocol.Selection | protocol.ResultHeader | protocol.RecoveryNotice](ctx context.Context, s *Signer, instance, profile common.Hash, h uint64, p protocol.SigningPurpose, value *T, materials []byte, cutoff *deadline, scope ...uint64) (sig protocol.NativeSignature, newlySigned bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkSigningGuard(); err != nil {
		return sig, false, err
	}
	policy := protocol.SignaturePolicyFor(profile)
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
	keyID := s.publicKey.ID(protocol.NetworkInstanceID(instance))
	requestID := crypto.Keccak256Hash([]byte("METIS_LOCAL_SIGN_REQUEST"), keyID[:], d[:])
	fresh, err := slot.Reserve(s.db, requestID, body, materials)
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
		return *stored, false, policy.VerifyDigest(d, *stored, s.publicKey)
	}
	signed, err := s.signConsensusDigest(ctx, common.Hash(d), cutoff, h, p, fresh)
	if err != nil {
		return sig, false, err
	}
	if s.OnSigningStage != nil {
		s.OnSigningStage(p, "signed")
	}
	if err = policy.VerifyDigest(d, signed, s.publicKey); err != nil {
		return sig, false, err
	}
	if err = slot.StoreSignature(s.db, signed); err != nil {
		return sig, false, err
	}
	if s.OnSigningStage != nil {
		s.OnSigningStage(p, "signature")
	}
	return signed, true, nil
}

func (s *Signer) signConsensusDigest(ctx context.Context, digest common.Hash, cutoff *deadline, h uint64, p protocol.SigningPurpose, fresh bool) (protocol.NativeSignature, error) {
	// The intent sync or source check may have crossed the hard cutoff.
	// An existing signed response above can still be retransmitted.
	if cutoff != nil {
		if cutoff.clock.Now() > cutoff.end {
			return protocol.NativeSignature{}, s.expireIntent(ctx, h, p, fresh)
		}
		// Bound SDK retries to the same inclusive deadline when using a wall clock.
		if live, ok := cutoff.clock.(interface{ EndOfSecond(uint64) time.Time }); ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, live.EndOfSecond(cutoff.end))
			defer cancel()
		}
	}
	if err := s.checkSigningGuard(); err != nil {
		return protocol.NativeSignature{}, err
	}
	signed, err := s.backend.SignDigest(ctx, digest)
	if err != nil {
		return protocol.NativeSignature{}, err
	}
	// A late remote response cannot prove the signature was made on time.
	// Keep the reserved intent since the request was already dispatched.
	if cutoff != nil && cutoff.clock.Now() > cutoff.end {
		return protocol.NativeSignature{}, s.expireIntent(ctx, h, p, false)
	}
	if err := s.checkSigningGuard(); err != nil {
		// A concurrent halt keeps the intent reserved and suppresses the response.
		return protocol.NativeSignature{}, err
	}
	return signed, nil
}

func (s *Signer) checkSigningGuard() error {
	if s.SigningGuard == nil {
		return nil
	}
	return s.SigningGuard()
}

func (s *Signer) expireIntent(ctx context.Context, h uint64, p protocol.SigningPurpose, fresh bool) error {
	if t := telemetry.From(ctx); t != nil && p == protocol.BidSigning {
		t.Deadlines.WithLabelValues("bid").Inc()
	}
	if fresh && p == protocol.SelectionSigning {
		// This call created the intent and has not dispatched a signature request. A
		// recovered intent could already have crossed that boundary.
		attempt, err := storage.ActiveAttempt(s.db, h, protocol.FirstAttempt)
		if err != nil {
			return err
		}
		return s.advanceAttempt(h, attempt, true)
	}
	return fmt.Errorf("%s signing deadline passed", p.String())
}

// intent returns the frozen object and its complete recovery materials.
func (s *Signer) Intent(h uint64, p protocol.SigningPurpose, scope ...uint64) ([]byte, []byte, error) {
	return storage.NewSigningSlot(p, h, scope...).ReadIntent(s.db)
}

func (s *Signer) Address() common.Address { return s.backend.Address() }

func (s *Signer) PublicKey() []byte { return bytes.Clone(s.publicKey.PublicKey) }
func (s *Signer) Key() protocol.KeyRecord {
	return protocol.KeyRecord{Algorithm: s.publicKey.Algorithm, PublicKey: s.PublicKey()}
}
func (s *Signer) Confirm(ctx context.Context, a l1source.Anchor) error {
	return s.source.Confirm(ctx, a)
}
func (s *Signer) Coordinator() *sync.Mutex { return &s.coordinator }
func (s *Signer) CloseAttempt(height, attempt uint64) error {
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

// A durable receipt closes its round. Imported history can skip any number of
// unseen notices, so scan local judgments rather than the remote round count.
func (s *Signer) CheckDeliveryHistory(r *protocol.Record, round uint64, finalized bool) error {
	for obs, err := range storage.DeliveryHistory(s.db, r.Open.Height) {
		if err != nil {
			return err
		}
		if obs.Round < round {
			return errors.New("recovery intent conflicts with prior delivery judgment")
		}
		if !finalized {
			break
		}
		if obs.Round != round || obs.At > r.Header.Time || !bytes.Equal(obs.Input, r.OriginalInput) {
			return errors.New("result conflicts with durable delivery judgment")
		}
	}
	return nil
}

// Charge each member before dispatch, including rejected and interrupted checks.
func (s *Signer) ReserveProposal(o protocol.Open, index uint64) (bool, error) {
	used, err := storage.ProposalCount(s.db, o.Height, o.Attempt, index)
	if err != nil || used >= MaxProposalChecksPerMember {
		return false, err
	}
	if err := storage.StoreProposalCount(s.db, o.Height, o.Attempt, index, used+1); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Signer) BidReceipts(o protocol.Open) ([]protocol.SignedBid, error) {
	receipts, err := storage.BidReceipts(s.db, o.Height, o.Attempt)
	if err != nil {
		return nil, err
	}
	entries := make([]protocol.SignedBid, 0, len(receipts))
	for _, receipt := range receipts {
		if receipt.At < o.OpenTime || receipt.At > o.BidDeadline {
			return nil, errors.New("bid receipt outside attempt")
		}
		entries = append(entries, receipt.Bid)
	}
	return entries, nil
}

const MaxProposalChecksPerMember uint64 = 256

func (s *Signer) CheckInstalledDecision(r *protocol.Record) error {
	h := r.Open.Height
	active, err := storage.ActiveAttempt(s.db, h, protocol.FirstAttempt)
	if err != nil {
		return err
	}
	if active > r.Open.Attempt {
		return errors.New("installed result belongs to a locally closed attempt")
	}
	if err := matchIntent(s, h, protocol.OpenSigning, &r.Open, r.Open.Attempt); err != nil {
		return err
	}
	if err := matchIntent(s, h, protocol.SelectionSigning, &r.Selection); err != nil {
		return err
	}
	if err := matchIntent(s, h, protocol.ResultSigning, &r.Header); err != nil {
		return err
	}
	round := r.Body.Recovery.DecisionRecoveryRound
	if err := s.CheckDeliveryHistory(r, round, true); err != nil {
		return err
	}
	if round > 0 {
		if err := matchIntent(s, h, protocol.NoticeSigning, &r.Body.Recovery.ActualRecoveryNotice.Notice, round); err != nil {
			return err
		}
	}
	if round < math.MaxUint64 {
		higher, _, err := s.Intent(h, protocol.NoticeSigning, round+1)
		if err != nil {
			return err
		}
		if higher != nil {
			return errors.New("installed result uses superseded recovery round")
		}
	}
	return nil
}

func matchIntent[T any](s *Signer, h uint64, p protocol.SigningPurpose, object *T, scope ...uint64) error {
	saved, _, err := s.Intent(h, p, scope...)
	if err != nil || saved == nil {
		return err
	}
	actual, err := protocol.MarshalSSZ(object)
	if err != nil {
		return err
	}
	if !bytes.Equal(saved, actual) {
		return fmt.Errorf("installed history conflicts with %s intent at height %d", p.String(), h)
	}
	return nil
}

func (s *Signer) CheckHistory(head protocol.Head, blockID func(uint64) (common.Hash, error), record func(uint64) ([]byte, error)) error {
	if s.checked == head {
		return nil
	}
	if s.checked.H > 0 {
		id, err := blockID(s.checked.H)
		if err != nil {
			return err
		}
		if s.checked.H > head.H || id != s.checked.BlockID {
			return errors.New("common history diverges from signer history")
		}
	}
	for h := s.checked.H; h < head.H; {
		h++
		data, err := record(h)
		if err != nil {
			return err
		}
		r, err := protocol.DecodeRecord(data)
		if err != nil {
			return err
		}
		if err = s.CheckInstalledDecision(r); err != nil {
			return err
		}
	}
	s.checked = head
	return nil
}

// RememberAuthorization retains the first authenticated object in every round,
// including delayed observations. It returns the highest previously stored round.
func (s *Signer) RememberAuthorization(height uint64, current *protocol.DeliveryAuthorization, compare func(*protocol.DeliveryAuthorization, *protocol.DeliveryAuthorization) error) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	round := current.Recovery.DecisionRecoveryRound
	latest, err := storage.LatestAuthorization(s.db, height)
	if err != nil {
		return 0, err
	}
	var highest uint64
	if latest != nil {
		highest = latest.Recovery.DecisionRecoveryRound
		if err := compare(latest, current); err != nil || round == highest {
			return highest, err
		}
	}
	if round < highest {
		prior, err := storage.ReadAuthorization(s.db, height, round)
		if err != nil {
			return highest, err
		}
		if prior != nil {
			return highest, compare(prior, current)
		}
	}
	return highest, storage.StoreAuthorization(s.db, height, current)
}

func (s *Signer) CheckResultAuthorization(r *protocol.Record, isValidator bool, check func(*protocol.DeliveryAuthorization) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if isValidator {
		if err := s.CheckInstalledDecision(r); err != nil {
			return err
		}
	}
	latest, err := storage.LatestAuthorization(s.db, r.Open.Height)
	if err != nil || latest == nil {
		return err
	}
	return check(latest)
}

// SignPeerRecord signs the transport binding prepared by the route protocol.
func (s *Signer) SignPeerRecord(ctx context.Context, r protocol.RolePeerRecord) (protocol.SignedRoute, error) {
	d, err := r.SigningDigest()
	if err != nil {
		return protocol.SignedRoute{}, err
	}
	sig, err := s.backend.SignDigest(ctx, common.Hash(d))
	if err != nil {
		return protocol.SignedRoute{}, err
	}
	return protocol.SignedRoute{Record: r, Signature: sig}, nil
}
