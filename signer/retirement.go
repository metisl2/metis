package signer

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

type SigningRetirement struct {
	NetworkInstanceID, KeyID common.Hash
	Through                  uint64
	LastBlockID, AcceptedID  common.Hash
}

type journalIdentity struct{ Network, KeyID common.Hash }

const journalIdentityKey = "signing-identity"
const retirementKey = "signing-retirement"

func (s *Signer) loadRetirement() error {
	has, err := s.db.Has([]byte(retirementKey))
	if err != nil || !has {
		return err
	}
	raw, err := s.db.Get([]byte(retirementKey))
	if err != nil {
		return err
	}
	if err := protocol.UnmarshalSSZ(&s.retirement, raw); err != nil {
		return err
	}
	a := s.retirement
	if a.Through == 0 || a.AcceptedID == (common.Hash{}) || a.LastBlockID == (common.Hash{}) || a.KeyID != common.Hash(s.publicKey.ID(protocol.NetworkInstanceID(a.NetworkInstanceID))) {
		return errors.New("invalid signing retirement identity")
	}
	s.retiredThrough.Store(a.Through)
	return nil
}

func (s *Signer) guardHeight(h uint64) error {
	if s.historyError != nil {
		return s.historyError
	}
	if s.retirementCommitError != nil {
		return s.retirementCommitError
	}
	if s.retirement.Through != 0 && (!s.retirementVerified || h <= s.retirement.Through) {
		return errors.New("height fenced by signer retirement")
	}
	return nil
}

// ReconcileBatch checks all local material even when CL pruning commits first.
// A nil authorize callback requests a dry run. Retirement rechecks approval
// after staging all duties and immediately before writing the journal fence.
func (s *Signer) ReconcileBatch(start uint64, a SigningRetirement, load func(uint64) (protocol.NativeReplay, error), verify func(SigningRetirement) error, authorize func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retirementCommitError != nil {
		return s.retirementCommitError
	}
	if pending, err := storage.PendingRemoteSigning(s.db); err != nil || pending || s.pendingRemote {
		return errors.Join(err, ErrSigningResponseUnknown)
	}
	if a.AcceptedID == (common.Hash{}) || a.LastBlockID == (common.Hash{}) || a.Through == 0 || start == 0 || start > a.Through || a.KeyID != common.Hash(s.publicKey.ID(protocol.NetworkInstanceID(a.NetworkInstanceID))) {
		return errors.New("invalid retirement identity or interval")
	}
	if err := s.bindNetwork(a.NetworkInstanceID); err != nil {
		return err
	}
	if err := verify(a); err != nil {
		return err
	}
	old := s.retirement
	if old.Through != 0 {
		if old.KeyID != a.KeyID || old.NetworkInstanceID != a.NetworkInstanceID {
			return errors.New("retirement scope changed")
		}
		if err := verify(old); err != nil {
			return err
		}
		if old.Through >= a.Through {
			return nil
		}
	}
	if start != old.Through+1 && authorize != nil {
		return errors.New("gap in signer retirement")
	}
	var rows ethdb.Batch
	if authorize != nil {
		rows = s.db.NewBatch()
		defer rows.Close()
	}
	if err := s.reconcileDuties(start, a, load, rows); err != nil {
		return err
	}
	if authorize == nil {
		return nil
	}
	raw, err := protocol.MarshalSSZ(&a)
	if err != nil {
		return err
	}
	if err := rows.Put([]byte(retirementKey), raw); err != nil {
		return err
	}
	if err := authorize(); err != nil {
		return err
	}
	if err := rows.Write(); err != nil {
		// A failed commit may already be visible. Reopen the journal to
		// determine which atomic state survived before allowing dispatch.
		s.retirementCommitError = err
		return err
	}
	s.retirement = a
	if err := s.db.SyncKeyValue(); err != nil {
		s.retirementCommitError = err
		return err
	}
	// Retirement only checks the finalized interval. Preserve the startup
	// fence until CheckHistory has authenticated the remaining duties.
	s.retiredThrough.Store(a.Through)
	return nil
}

func (s *Signer) checkRetiredMaterials(r *protocol.NativeReplay, rows ethdb.Batch) error {
	production, _ := r.Public().Body().Auction()
	if rows != nil {
		at, raw, err := s.PreparedDelivery(r.Public().Header().Height)
		if err != nil {
			return err
		}
		if raw != nil {
			delivery, err := protocol.DecodeCandidateDelivery(raw, production.Winner.Descriptor)
			deadline, windowErr := protocol.DecisionDeadline(production.Open, production.Selection, production.Decision.DecisionWindowStart)
			if windowErr != nil {
				return windowErr
			}
			late := protocol.CommitResult(r.Public().Header().Kind) == protocol.NoReveal && at > deadline
			if err != nil || !late && (at > r.Public().Header().Time || !r.EqualOriginal(delivery.OriginalInput)) {
				return errors.Join(err, errors.New("unresolved prepared delivery"))
			}
		}
	}
	selection, err := production.Selection.SelectionID()
	if err != nil {
		return err
	}
	return storage.StageRetiredDuties(s.db, rows, r, func(p protocol.SigningPurpose, scope []uint64, body []byte, request common.Hash) error {
		return s.checkRetirementIntent(r, selection, p, scope, body, request)
	}, func(a *protocol.DeliveryAuthorization) error {
		if a.Open.Open != production.Open || a.Selected.Selection != production.Selection ||
			!protocol.CompatibleDecisionWindow(production.Open, a.Recovery.WindowStart(production.Selection), production.Decision.DecisionWindowStart) {
			return errors.New("unresolved delivery authorization")
		}
		return nil
	})
}

func (s *Signer) RetiredThrough() uint64 {
	return s.retiredThrough.Load()
}

func signingRequestID(key protocol.Hash, digest protocol.SignDigest) common.Hash {
	return crypto.Keccak256Hash([]byte("METIS_LOCAL_SIGN_REQUEST"), key[:], digest[:])
}

func (s *Signer) reconcileDuties(start uint64, a SigningRetirement, load func(uint64) (protocol.NativeReplay, error), rows ethdb.Batch) error {
	for h := start; ; h++ {
		r, err := load(h)
		if err != nil {
			return err
		}
		if r.Public().Header().Height != h || r.Public().Body().BuildContext().NetworkInstanceID != a.NetworkInstanceID {
			return errors.New("wrong signer replay history")
		}
		if err := s.checkReplayDecision(&r, rows); err != nil {
			return err
		}
		if h == a.Through {
			break
		}
	}
	return nil
}

func (s *Signer) checkRetirementIntent(r *protocol.NativeReplay, selection common.Hash, p protocol.SigningPurpose, scope []uint64, body []byte, request common.Hash) error {
	production, _ := r.Public().Body().Auction()
	var err error
	var digest protocol.SignDigest
	if r.Public().Body().IsValidator() && p != protocol.ResultSigning {
		return storage.ErrConflictingSigningIntent
	}
	switch p {
	case protocol.OpenSigning:
		var open protocol.Open
		if err := protocol.UnmarshalSSZ(&open, body); err != nil {
			return err
		}
		digest, err = protocol.SigningDigest(p, &open)
		if len(scope) != 1 || open.Attempt != scope[0] || open.Attempt > production.Open.Attempt || open.Parent != r.Public().Body().BuildContext().Parent || open.NetworkInstanceID != r.Public().Body().BuildContext().NetworkInstanceID || open.Height != r.Public().Body().BuildContext().Height {
			return errors.New("unresolved open attempt")
		}
		if err := s.schedule.CheckOpen(&open); err != nil {
			return errors.Join(storage.ErrConflictingSigningIntent, err)
		}
	case protocol.BidSigning:
		var bid protocol.Bid
		if err := protocol.UnmarshalSSZ(&bid, body); err != nil {
			return err
		}
		digest, err = protocol.SigningDigest(p, &bid)
		if err := s.checkRetiringBid(r, scope, bid); err != nil {
			return err
		}
	case protocol.NoticeSigning:
		var n protocol.RecoveryNotice
		if err := protocol.UnmarshalSSZ(&n, body); err != nil {
			return err
		}
		digest, err = protocol.SigningDigest(p, &n)
		if len(scope) != 1 || scope[0] != n.RecoveryRound || !protocol.CompatibleDecisionWindow(production.Open, n.WindowStart, production.Decision.DecisionWindowStart) || n.SelectionID != protocol.Hash(selection) || n.AuctionID != protocol.Hash(production.Selection.AuctionID) {
			return errors.New("unresolved recovery duty")
		}
	case protocol.SelectionSigning, protocol.ResultSigning:
		if p == protocol.SelectionSigning {
			digest, err = protocol.SigningDigest(p, &production.Selection)
		} else {
			digest, err = protocol.SigningDigest(p, new(r.Public().Header()))
		}
		if len(scope) != 0 {
			return errors.New("invalid height-wide signing scope")
		}
	}
	if err != nil {
		return err
	}
	key := s.publicKey.ID(protocol.NetworkInstanceID(r.Public().Body().BuildContext().NetworkInstanceID))
	if signingRequestID(key, digest) != request {
		return errors.New("signer intent belongs to another network or key")
	}
	return nil
}

// A superseded Attempt has its own AuctionID. Match each quote to the
// retained Open before retiring it under the installed result at this height.
func (s *Signer) checkRetiringBid(r *protocol.NativeReplay, scope []uint64, bid protocol.Bid) error {
	production, _ := r.Public().Body().Auction()
	if len(scope) != 2 || scope[0] > production.Open.Attempt || bid.Amount != scope[1] || bid.SequencerKeyID != s.publicKey.ID(protocol.NetworkInstanceID(r.Public().Body().BuildContext().NetworkInstanceID)) || scope[0] == production.Open.Attempt && bid.AuctionID != production.Selection.AuctionID {
		return errors.New("unresolved bid revision")
	}
	saved, err := storage.ReadBidOpen(s.db, r.Public().Body().BuildContext().Height, scope[0])
	if err != nil {
		return err
	}
	if saved == nil || saved.Open.Parent != r.Public().Body().BuildContext().Parent || saved.Open.NetworkInstanceID != r.Public().Body().BuildContext().NetworkInstanceID {
		return storage.ErrConflictingSigningIntent
	}
	if err := s.schedule.CheckOpen(&saved.Open); err != nil {
		return errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	if id, err := saved.Open.AuctionID(); err != nil || id != bid.AuctionID {
		return errors.Join(storage.ErrConflictingSigningIntent, err)
	}
	return nil
}

// BindNetwork checks the exclusive operator journal before any role-specific
// service can create auxiliary duties. Embedded signers also bind on first use.
func (s *Signer) BindNetwork(network common.Hash) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bindNetwork(network)
}
func (s *Signer) bindNetwork(network common.Hash) error {
	owner := journalIdentity{network, common.Hash(s.publicKey.ID(protocol.NetworkInstanceID(network)))}
	if s.journalOwner != nil {
		if *s.journalOwner != owner {
			return storage.ErrConflictingSigningIntent
		}
		return nil
	}
	if a := s.retirement; a.Through != 0 && (a.NetworkInstanceID != network || a.KeyID != owner.KeyID) {
		return storage.ErrConflictingSigningIntent
	}
	has, err := s.db.Has([]byte(journalIdentityKey))
	if err != nil {
		return err
	}
	raw, err := protocol.MarshalSSZ(&owner)
	if err != nil {
		return err
	}
	if has {
		prior, err := s.db.Get([]byte(journalIdentityKey))
		if err != nil {
			return err
		}
		if !bytes.Equal(prior, raw) {
			return storage.ErrConflictingSigningIntent
		}
	} else {
		if err := s.db.Put([]byte(journalIdentityKey), raw); err != nil {
			return err
		}
		if err := s.db.SyncKeyValue(); err != nil {
			return err
		}
	}
	s.journalOwner = &owner
	return nil
}

// CompactJournal reclaims pages released by committed retirement batches.
func (s *Signer) CompactJournal() error { return s.db.Compact(nil, nil) }
