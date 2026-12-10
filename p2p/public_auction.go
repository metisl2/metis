package p2p

import (
	"context"
	"errors"
	"iter"
	"sync"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/protocol"
)

const auctionRequestTimeout = time.Second

type pendingAuction struct {
	ref  AuctionRef
	data []byte
}

type auctionPeerQueue struct {
	peer    peer.ID
	pending chan pendingAuction
}
type AuctionPublisher struct{ queues []auctionPeerQueue }

func NewAuctionPublisher(peers []peer.AddrInfo) AuctionPublisher {
	p := AuctionPublisher{}
	for _, to := range peers {
		p.queues = append(p.queues, auctionPeerQueue{to.ID, make(chan pendingAuction, 1)})
	}
	return p
}

// Run delivers the latest snapshot independently to each configured peer until cancellation.
func (p AuctionPublisher) Run(ctx context.Context, h *Host, store *AuctionStore) {
	var workers sync.WaitGroup
	for _, q := range p.queues {
		workers.Go(func() { sendAuctions(ctx, h, store, q.peer, q.pending) })
	}
	workers.Wait()
}

func (p AuctionPublisher) Publish(ref AuctionRef, envelope *AuctionEnvelope) error {
	if len(p.queues) == 0 {
		return nil
	}
	data, err := protocol.MarshalSSZ(envelope)
	if err != nil {
		return err
	}
	p.enqueue(pendingAuction{ref, data})
	return nil
}

// The signing coordinator is the sole producer. Each later snapshot contains
// all still-public stages, so replace an unsent snapshot on each gateway's queue.
func (p AuctionPublisher) enqueue(msg pendingAuction) {
	for _, queue := range p.queues {
		select {
		case <-queue.pending:
		default:
		}
		queue.pending <- msg
	}
}

func sendAuctions(ctx context.Context, host *Host, store *AuctionStore, gateway peer.ID, queue <-chan pendingAuction) {
	var msg pendingAuction
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case msg = <-queue:
		case <-retry:
			if store.Read(msg.ref) == nil {
				retry = nil
				continue
			}
		}
		retry = nil
		if host.Network().Connectedness(gateway) == network.Connected {
			attempt, cancel := context.WithTimeout(ctx, auctionRequestTimeout)
			_, err := host.Call(attempt, gateway, AuctionPublication, msg.data)
			cancel()
			if err == nil {
				continue
			}
		}
		retry = time.After(time.Second)
	}
}

func (h *Host) ServeAuctionPublication(ctx context.Context, topic *pubsub.Topic, accept func(peer.ID, *AuctionEnvelope, AuctionRef) error) {
	h.Handle(AuctionPublication, func(from peer.ID, data []byte) ([]byte, error) {
		var msg AuctionEnvelope
		if err := Decode(data, &msg); err != nil {
			return nil, err
		}
		ref, err := AuctionReference(&msg.Auction)
		if err != nil {
			return nil, err
		}
		if err := accept(from, &msg, ref); err != nil {
			return nil, err
		}
		announcement, err := protocol.MarshalSSZ(&ref)
		if err != nil {
			return nil, err
		}
		return nil, topic.Publish(ctx, announcement)
	})
}

func (store *AuctionStore) Serve(host *Host) {
	host.Handle(AuctionObject, store.ServeObject)
	host.Handle(AuctionInventory, store.ServeInventory)
}

func (store *AuctionStore) ServeObject(_ peer.ID, data []byte) ([]byte, error) {
	var ref AuctionRef
	if err := Decode(data, &ref); err != nil {
		return nil, err
	}
	if raw := store.publicObject(ref); raw != nil {
		return raw, nil
	}
	return nil, errors.New("public auction object unavailable")
}

func (store *AuctionStore) ServeInventory(_ peer.ID, raw []byte) ([]byte, error) {
	var height uint64
	if err := Decode(raw, &height); err != nil {
		return nil, err
	}
	objects := store.Inventory(height)
	return protocol.MarshalSSZ(&objects)
}

// FetchAuction returns the public object matching the requested wire reference.
func (h *Host) FetchAuction(ctx context.Context, id peer.ID, ref AuctionRef) (*protocol.PublicAuction, error) {
	if h.Network().Connectedness(id) != network.Connected {
		return nil, errors.New("auction peer is disconnected")
	}
	query, err := protocol.MarshalSSZ(&ref)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, auctionRequestTimeout)
	defer cancel()
	raw, err := h.Call(ctx, id, AuctionObject, query)
	if err != nil {
		return nil, err
	}
	var a protocol.PublicAuction
	if err := Decode(raw, &a); err != nil {
		return nil, err
	}
	actual, err := AuctionReference(&a)
	if err != nil {
		return nil, err
	}
	if ref != actual {
		return nil, errors.New("auction differs from requested reference")
	}
	return &a, nil
}

// MissingAuctions yields references the peer serves at height that differ from the local cache.
func (h *Host) MissingAuctions(ctx context.Context, from peer.ID, height uint64, store *AuctionStore) iter.Seq[AuctionRef] {
	return func(yield func(AuctionRef) bool) {
		query, err := protocol.MarshalSSZ(&height)
		if err != nil {
			return
		}
		attempt, cancel := context.WithTimeout(ctx, auctionRequestTimeout)
		raw, err := h.Call(attempt, from, AuctionInventory, query)
		cancel()
		var inventory ActiveAuctionInventory
		if err != nil || Decode(raw, &inventory) != nil {
			return
		}
		for _, ref := range inventory.Refs {
			if ref.Height != height {
				continue
			}
			if store.Contains(ref, inventory.RecoveryRoot) {
				continue
			}
			if !yield(ref) {
				return
			}
		}
	}
}
