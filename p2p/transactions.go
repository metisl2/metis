package p2p

import (
	"bytes"
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/protocol"
)

// ValidateTransaction maps envelope and admission failures to GossipSub decisions.
func ValidateTransaction(raw []byte, admit func(*types.Transaction) (common.Hash, error)) pubsub.ValidationResult {
	var tx types.Transaction
	if err := tx.UnmarshalBinary(raw); err != nil {
		return pubsub.ValidationReject
	}
	_, err := admit(&tx)
	if errors.Is(err, txpool.ErrInvalidSender) {
		return pubsub.ValidationReject
	}
	if err != nil && !errors.Is(err, txpool.ErrAlreadyKnown) {
		return pubsub.ValidationIgnore
	}
	return pubsub.ValidationAccept
}

// ServeTransactions serves bounded inventory, envelope pulls and announcements.
func (h *Host) ServeTransactions(ctx context.Context, public bool, submit func(peer.ID, []byte) ([]byte, error), inventory func(common.Hash, int) []*types.Transaction, response func(TxPullRequest) ([]byte, error), announced func(peer.ID, []TxAnnouncement) error) {
	// Private gateways serve registered roles only. Hidden operators use
	// direct connections to their configured gateways.
	allow := func(id peer.ID) bool { return public || h.DataExchangePeer(id, false) }
	serve := func(m method, reply func(peer.ID, []byte) ([]byte, error)) {
		h.handleStream(ctx, m, allow, func(ctx context.Context, s network.Stream) error {
			return h.serve(ctx, s, m, func(_ context.Context, id peer.ID, raw []byte) ([]byte, error) { return reply(id, raw) })
		})
	}
	serve(SubmitTransaction, submit)
	pulls := make(chan struct{}, 4)
	serve(TransactionInventory, func(_ peer.ID, raw []byte) ([]byte, error) {
		var q TxInventoryRequest
		if err := Decode(raw, &q); err != nil {
			return nil, err
		}
		if q.Limit == 0 || q.Limit > InventoryLimit {
			return nil, errors.New("invalid inventory limit")
		}
		var page TxInventoryPage
		for _, tx := range inventory(q.After, int(q.Limit)) {
			page.Items = append(page.Items, TxAnnouncement{Hash: tx.Hash(), Size: uint32(tx.Size())}) // #nosec G115 -- geth bounds admitted transactions to 128 KiB
		}
		return protocol.MarshalSSZ(&page)
	})
	serve(TransactionsByHash, func(_ peer.ID, raw []byte) ([]byte, error) {
		var q TxPullRequest
		if err := Decode(raw, &q); err != nil {
			return nil, err
		}
		return response(q)
	})
	serve(AnnounceTransactions, func(id peer.ID, raw []byte) ([]byte, error) {
		var list TxInventoryPage
		if err := Decode(raw, &list); err != nil {
			return nil, err
		}
		select {
		case pulls <- struct{}{}:
			defer func() { <-pulls }()
		default:
			return nil, errors.New("announcement pull capacity reached")
		}
		return nil, announced(id, list.Items)
	})
}

func (h *Host) BroadcastTransaction(ctx context.Context, tx *types.Transaction, mesh *PublicMesh, recipients []peer.ID) {
	raw, err := tx.MarshalBinary()
	if err != nil {
		return
	}
	if mesh != nil && len(raw) <= GossipTxLimit {
		_ = mesh.Transactions.Publish(ctx, raw)
		return
	}
	list, err := protocol.MarshalSSZ(&TxInventoryPage{Items: []TxAnnouncement{{Hash: tx.Hash(), Size: uint32(len(raw))}}}) // #nosec G115 -- admitted geth envelope
	if err != nil {
		return
	}
	for _, id := range recipients {
		if len(raw) <= GossipTxLimit {
			_, _ = h.Call(ctx, id, SubmitTransaction, raw)
		} else {
			_, _ = h.Call(ctx, id, AnnounceTransactions, list)
		}
	}
}

func (h *Host) PullInventory(ctx context.Context, id peer.ID, after common.Hash, pull func(context.Context, peer.ID, []TxAnnouncement) (int, error)) common.Hash {
	q, _ := protocol.MarshalSSZ(&TxInventoryRequest{After: after, Limit: InventoryLimit})
	raw, err := h.Call(ctx, id, TransactionInventory, q)
	if err != nil {
		return common.Hash{}
	}
	var list TxInventoryPage
	if Decode(raw, &list) != nil {
		return common.Hash{}
	}
	for _, item := range list.Items {
		if bytes.Compare(item.Hash[:], after[:]) <= 0 {
			return common.Hash{}
		}
		after = item.Hash
	}
	covered, err := pull(ctx, id, list.Items)
	if err != nil || covered == 0 || (covered == len(list.Items) && len(list.Items) < InventoryLimit) {
		return common.Hash{}
	}
	return list.Items[covered-1].Hash
}
