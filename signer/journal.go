package signer

import (
	"errors"
	"iter"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func (s *Signer) ActiveAttempt(height, initial uint64) (uint64, error) {
	return storage.ActiveAttempt(s.db, height, initial)
}

// PendingDuty samples the most advanced local reservation for diagnostics.
// It neither loads large signing materials nor establishes recovery authority.
func (s *Signer) PendingDuty(height uint64) (protocol.SigningPurpose, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range []protocol.SigningPurpose{protocol.ResultSigning, protocol.SelectionSigning} {
		if exists, err := storage.NewSigningSlot(p, height).HasIntent(s.db); err != nil || exists {
			return p, err
		}
	}
	attempt, err := s.ActiveAttempt(height, protocol.FirstAttempt)
	if err != nil {
		return 0, err
	}
	if exists, err := storage.NewSigningSlot(protocol.OpenSigning, height, attempt).HasIntent(s.db); err != nil || exists {
		return protocol.OpenSigning, err
	}
	for _, err := range storage.BidOpens(s.db, height) {
		return protocol.BidSigning, err
	}
	return 0, nil
}

func (s *Signer) BeginCircuit(height uint64, auction, selection common.Hash, recovery protocol.DeliveryRecovery, serviceStart uint64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guardHeight(height); err != nil {
		return false, err
	}

	return storage.BeginCircuit(s.db, height, auction, selection, recovery, serviceStart)
}
func (s *Signer) BidIntentQuotes(height, attempt uint64) iter.Seq2[uint64, error] {
	return storage.BidIntentQuotes(s.db, height, attempt)
}
func (s *Signer) CloseCircuit(height uint64, facts *protocol.CircuitJudgment, at uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guardHeight(height); err != nil {
		return err
	}

	if err := s.authorizeJudgment(height, facts.Recovery.RecoveryRound); err != nil {
		return err
	}
	return storage.CloseCircuit(s.db, height, facts, at)
}
func (s *Signer) PreparedDelivery(height uint64) (uint64, []byte, error) {
	return storage.PreparedDelivery(s.db, height)
}
func (s *Signer) ReceivedDelivery(height, round uint64) (uint64, []byte, error) {
	return storage.ReceivedDelivery(s.db, height, round)
}
func (s *Signer) RecordCircuitExchange(height, round uint64, window *protocol.CircuitWindow, interrupted bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guardHeight(height); err != nil {
		return err
	}

	return storage.RecordCircuitExchange(s.db, height, round, window, interrupted)
}
func (s *Signer) StorePreparedDelivery(height, at uint64, input []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guardHeight(height); err != nil {
		return err
	}

	return storage.StorePreparedDelivery(s.db, height, at, input)
}
func (s *Signer) StoreReceivedDelivery(height, round, at uint64, input []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guardHeight(height); err != nil {
		return err
	}

	if err := s.authorizeJudgment(height, round); err != nil {
		return err
	}
	return storage.StoreReceivedDelivery(s.db, height, round, at, input)
}

func (s *Signer) authorizeJudgment(height, round uint64) error {
	current, err := storage.LatestNoticeRound(s.db, height)
	if err != nil {
		return err
	}
	if round != current {
		return errors.New("delivery judgment uses superseded or unauthorized window")
	}
	if round > 0 {
		if _, err := s.completedNotice(height, round); err != nil {
			return err
		}
	}
	sealed, _, err := s.Intent(height, protocol.ResultSigning)
	if err == nil && sealed != nil {
		return errors.New("delivery judgment follows sealed Result")
	}
	return err
}
