package noderun

import (
	"context"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

type auctionSubscriber struct {
	node      *service
	fallbacks []peer.ID
}

func (a auctionSubscriber) validate(ctx context.Context, from peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
	var ref p2p.AuctionRef
	if err := p2p.Decode(msg.Data, &ref); err != nil {
		return pubsub.ValidationReject
	}
	s := a.node
	s.mu.Lock()
	height := s.node.Head().H + 1
	stopped, known := s.stopping, s.active.Read(ref) != nil
	s.mu.Unlock()
	if stopped || ref.Height > height || ref.Height < height && ref.Round == 0 {
		if !stopped && ref.Height > height {
			select {
			case s.inventoryWake <- struct{}{}:
			default:
			}
		}
		return pubsub.ValidationIgnore
	}
	if known || a.fetch(ctx, from, ref) == nil {
		return pubsub.ValidationAccept
	}
	return pubsub.ValidationIgnore
}

func (a auctionSubscriber) fetch(ctx context.Context, from peer.ID, ref p2p.AuctionRef) error {
	s := a.node
	sources := []peer.ID{from}
	for _, id := range a.fallbacks {
		if !slices.Contains(sources, id) {
			sources = append(sources, id)
		}
	}
	for _, id := range sources {
		candidate, err := s.host.FetchAuction(ctx, id, ref)
		if err != nil {
			continue
		}
		s.mu.Lock()
		err = s.cacheAuction(ref, candidate)
		s.mu.Unlock()
		if err == nil || errors.Is(err, consensus.ErrSafetyHalt) || errors.Is(err, context.Canceled) {
			return err
		}
	}
	return errors.New("public auction unavailable")
}

func (a auctionSubscriber) refresh(ctx context.Context, from peer.ID) {
	s := a.node
	s.mu.Lock()
	height, stopped := s.node.Head().H+1, s.stopping
	s.mu.Unlock()
	if stopped {
		return
	}
	for ref := range s.host.MissingAuctions(ctx, from, height, &s.active) {
		if err := a.fetch(ctx, from, ref); errors.Is(err, consensus.ErrSafetyHalt) || errors.Is(err, context.Canceled) {
			return
		}
	}
}

func (s *service) acceptPublication(id peer.ID, msg *p2p.AuctionEnvelope, ref p2p.AuctionRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return context.Canceled
	}
	if msg.Auction.Open.Height <= s.node.Head().H {
		if msg.Auction.Recovery.Notice == nil {
			return consensus.ErrSupersededDelivery
		}
		err := s.node.ObserveInstalledNoticeFrom(&msg.Auction, msg.Route, []byte(id), wallClock{}.Now())
		return s.cacheCompletedNotice(ref, &msg.Auction, err)
	}
	if err := s.verifyValidator(id, msg.Route); err != nil {
		return err
	}
	return s.cacheAuction(ref, &msg.Auction)
}

func (s *service) cacheAuction(ref p2p.AuctionRef, a *protocol.PublicAuction) error {
	if s.stopping {
		return context.Canceled
	}
	if a.Open.Height <= s.node.Head().H {
		if a.Recovery.Notice == nil {
			return consensus.ErrSupersededDelivery
		}
		return s.cacheCompletedNotice(ref, a, s.node.ObserveInstalledNotice(a))
	}
	prior, err := s.active.Observed(a.Open.Height)
	if err != nil {
		return err
	}
	if err = s.node.ObservePublicAuction(prior, a); err != nil {
		if errors.Is(err, consensus.ErrSafetyHalt) {
			s.host.Update(s.node.RouteAuthority())
		}
		return err
	}
	s.metrics.ObserveOpen(a.Open)
	added, err := s.active.PutVerified(ref, a)
	if err != nil {
		return err
	}
	for _, object := range added {
		switch {
		case object.Round > 0:
			s.evidence.ActiveRecovery++
			s.evidence.Recovery = object
		case object.Selection != (common.Hash{}):
			s.evidence.ActiveSelection++
			s.evidence.Selection = object
		default:
			s.evidence.ActiveOpen++
		}
		s.evidence.LastActiveHeight, s.evidence.ObservedParent = object.Height, s.node.Head().H
	}
	return nil
}

func (s *service) cacheCompletedNotice(ref p2p.AuctionRef, a *protocol.PublicAuction, verified error) error {
	if errors.Is(verified, consensus.ErrSafetyHalt) {
		s.host.Update(s.node.RouteAuthority())
	}
	if verified != nil {
		return verified
	}
	return s.active.PutCompletedNotice(ref, a)
}
