package rpc

import (
	"context"
	"math/big"
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/storage"
)

// Subscriptions queues newly published execution heights without blocking installation.
type Subscriptions struct {
	mu      sync.Mutex
	clients map[*gethrpc.Client]*subscriptionStream
	workers sync.WaitGroup
}

// Wait drains subscription readers after the transport handlers have stopped.
func (s *Subscriptions) Wait() { s.workers.Wait() }

const subscriptionQueueBlocks = 128

type executionRange struct {
	previous, current uint64
	subscribers       []*blockSubscription
}
type blockSubscription struct {
	sub       *gethrpc.Subscription
	notifier  *gethrpc.Notifier
	criteria  *filters.FilterCriteria
	activated <-chan struct{}
}
type subscriptionStream struct {
	pending     chan executionRange
	queued      uint64               // pending execution heights, protected by Subscriptions.mu
	subscribers []*blockSubscription // replaced on membership changes; queued slices are immutable
}

// Publish records one cursor per connection for the newly installed (previous, current].
// A single atomic installation may cross the queue limit. Until the writer
// takes that range, no further backlog is admitted. Each entry covers at
// least one height, so the buffered send below always has room.
func (s *Subscriptions) Publish(previous, current uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for client, stream := range s.clients {
		if stream.queued >= subscriptionQueueBlocks {
			delete(s.clients, client)
			close(stream.pending)
			s.workers.Go(client.Close)
			continue
		}
		stream.queued += current - previous
		stream.pending <- executionRange{previous, current, stream.subscribers}
	}
}

type subscriptionAPI struct {
	read   func() historyView
	events *Subscriptions
}

func (a *subscriptionAPI) NewHeads(ctx context.Context) (*gethrpc.Subscription, error) {
	return a.subscribe(ctx, nil)
}
func (a *subscriptionAPI) Logs(ctx context.Context, criteria filters.FilterCriteria) (*gethrpc.Subscription, error) {
	if err := validateLogAddresses(criteria); err != nil {
		return nil, err
	}
	// Live filters may bound mined logs by number. Resolve earliest at the
	// chain's Genesis (which can have a nonzero execution height).
	genesis := a.read().ExecutionHistory().GenesisHeight()
	for _, bound := range []**big.Int{&criteria.FromBlock, &criteria.ToBlock} {
		if *bound == nil || (*bound).Sign() >= 0 {
			continue
		}
		switch gethrpc.BlockNumber((*bound).Int64()) {
		case gethrpc.LatestBlockNumber:
			*bound = nil
		case gethrpc.EarliestBlockNumber:
			*bound = new(big.Int).SetUint64(genesis)
		default:
			return nil, invalidParams("unsupported live log block tag")
		}
	}
	if criteria.FromBlock != nil && criteria.FromBlock.Uint64() < genesis {
		return nil, invalidParams("live log range starts before genesis")
	}
	if criteria.ToBlock != nil && (criteria.FromBlock == nil || criteria.FromBlock.Cmp(criteria.ToBlock) > 0) {
		return nil, invalidParams("invalid live log block range")
	}
	return a.subscribe(ctx, &criteria)
}

func (a *subscriptionAPI) subscribe(ctx context.Context, criteria *filters.FilterCriteria) (*gethrpc.Subscription, error) {
	n, ok := gethrpc.NotifierFromContext(ctx)
	if !ok {
		return nil, gethrpc.ErrNotificationsUnsupported
	}
	client, _ := gethrpc.ClientFromContext(ctx)
	sub := n.CreateSubscription()
	// Geth cancels the WS/IPC call context after it writes the response and
	// activates all notifiers in that call or batch. Wait for that boundary
	// to keep pending blocks on our bounded, connection-ordered queue.
	target := &blockSubscription{sub: sub, notifier: n, criteria: criteria, activated: ctx.Done()}
	s := a.events
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clients == nil {
		s.clients = make(map[*gethrpc.Client]*subscriptionStream)
	}
	stream := s.clients[client]
	if stream == nil {
		stream = &subscriptionStream{pending: make(chan executionRange, subscriptionQueueBlocks)}
		s.clients[client] = stream
		s.workers.Go(func() { a.deliver(client, stream) })
	}
	stream.subscribers = append(slices.Clip(stream.subscribers), target)
	s.workers.Go(func() {
		<-sub.Err() //nolint:errcheck // Every termination removes this subscription.
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.clients[client] != stream {
			return
		}
		stream.subscribers = slices.DeleteFunc(slices.Clone(stream.subscribers), func(t *blockSubscription) bool { return t == target })
		if len(stream.subscribers) == 0 {
			delete(s.clients, client)
			close(stream.pending)
		}
	})
	return sub, nil
}

// One writer per connection preserves height order across its subscriptions.
func (a *subscriptionAPI) deliver(client *gethrpc.Client, stream *subscriptionStream) {
	for delivery := range stream.pending {
		s := a.events
		s.mu.Lock()
		active := s.clients[client] == stream
		stream.queued -= delivery.current - delivery.previous
		s.mu.Unlock()
		if !active {
			return
		}
		if err := a.deliverRange(delivery); err != nil {
			client.Close()
			return
		}
	}
}

func (a *subscriptionAPI) deliverRange(delivery executionRange) error {
	needLogs := slices.ContainsFunc(delivery.subscribers, func(t *blockSubscription) bool { return t.criteria != nil })
	for height := delivery.previous; height < delivery.current; {
		height++
		header, receipts, err := a.blockEvents(height, needLogs)
		if err != nil {
			return err
		}
		live := false
		for _, target := range delivery.subscribers {
			<-target.activated
			if target.ended() {
				continue
			}
			live = true
			if err := target.notify(header, receipts); err != nil {
				return err
			}
		}
		if !live {
			break
		}
	}
	return nil
}

func (s *blockSubscription) ended() bool {
	select {
	case <-s.sub.Err(): //nolint:errcheck // All termination causes stop delivery.
		return true
	default:
		return false
	}
}

func (s *blockSubscription) notify(h *types.Header, receipts types.Receipts) error {
	c := s.criteria
	if c == nil {
		return s.notifier.Notify(s.sub.ID, h)
	}
	if c.BlockHash != nil && *c.BlockHash != h.Hash() {
		return nil
	}
	if (c.FromBlock != nil && c.FromBlock.Cmp(h.Number) > 0) || (c.ToBlock != nil && c.ToBlock.Cmp(h.Number) < 0) {
		return nil
	}
	for _, r := range receipts {
		for _, log := range r.Logs {
			if s.ended() {
				return nil
			}
			if !logMatches(log, *c) {
				continue
			}
			if err := s.notifier.Notify(s.sub.ID, log); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *subscriptionAPI) blockEvents(height uint64, needLogs bool) (*types.Header, types.Receipts, error) {
	chain := a.read().ExecutionHistory()
	h := chain.GetHeaderByNumber(height)
	if h == nil {
		return nil, nil, storage.ErrInstalledHeaderUnavailable
	}
	if !needLogs {
		return h, nil, nil
	}
	receipts, _, err := chain.BlockReceipts(h)
	return h, receipts, err
}
