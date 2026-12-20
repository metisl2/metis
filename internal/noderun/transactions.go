package noderun

import (
	"context"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/p2p"
)

func (s *service) serveTransactions(ctx context.Context, public bool) {
	s.host.ServeTransactions(ctx, public, s.submitTransaction, func(after common.Hash, limit int) []*types.Transaction {
		return s.pool.Inventory(after, limit)
	}, func(q p2p.TxPullRequest) ([]byte, error) {
		return q.EncodeResponse(s.pool.PooledTransaction)
	}, func(id peer.ID, items []p2p.TxAnnouncement) error {
		_, err := s.pullTransactions(ctx, id, items)
		if err == nil && len(items) > 0 {
			s.mu.Lock()
			s.evidence.Announcements++
			s.mu.Unlock()
		}
		return err
	})
}

func (s *service) submitTransaction(_ peer.ID, raw []byte) ([]byte, error) {
	_, err := s.pool.Submit(raw)
	if errors.Is(err, txpool.ErrAlreadyKnown) {
		return nil, nil
	}
	return nil, err
}

func (s *service) validateTransactionGossip(_ context.Context, from peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
	if len(msg.Data) > p2p.GossipTxLimit {
		return pubsub.ValidationReject
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return pubsub.ValidationIgnore
	}
	if from == s.host.ID() {
		return pubsub.ValidationAccept
	}
	result := p2p.ValidateTransaction(msg.Data, s.pool.Admit)
	if result == pubsub.ValidationAccept {
		s.evidence.Push++
	}
	return result
}

func (s *service) pullTransactions(ctx context.Context, id peer.ID, items []p2p.TxAnnouncement) (int, error) {
	q, covered, err := p2p.PlanTxPull(items, s.pool.PooledTransaction)
	if err != nil || len(q.Hashes) == 0 {
		return covered, err
	}
	txs, err := s.host.FetchTransactions(ctx, id, q)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tx := range txs {
		if _, err := s.pool.Admit(tx); err == nil && tx.Size() > p2p.GossipTxLimit {
			s.evidence.LargePull++
		}
	}
	return covered, nil
}

func (s *service) broadcastTransaction(ctx context.Context, hash common.Hash) {
	tx := s.pool.PooledTransaction(hash)
	if tx == nil {
		return
	}
	recipients := s.host.Network().Peers()
	if s.mesh == nil {
		recipients = slices.DeleteFunc(recipients, func(id peer.ID) bool {
			return !s.host.DataExchangePeer(id, false)
		})
	}
	s.host.BroadcastTransaction(ctx, tx, s.mesh, recipients)
}
