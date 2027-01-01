package noderun

import (
	"context"
	"errors"
	"log/slog"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func (s *service) headerExchange() p2p.HeaderExchange {
	return p2p.HeaderExchange{
		Host: s.host, Head: s.commonHead, CheckOverlap: s.checkInstalledHeader,
		Gossip: s.acceptGossipHeader,
		InstalledHeadAt: func(ctx context.Context, h uint64) (protocol.Head, error) {
			return s.node.History().WithContext(ctx).Records().InstalledHeadAt(h)
		},
		ObserveNext: func(ctx context.Context, h protocol.SignedHeader) error {
			if err := s.prepareOverlap(ctx, h.Header.Height); err != nil {
				return err
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if h.Header.Height <= s.node.Head().H {
				return s.revokeOnHalt(s.node.CheckInstalledHeader(h))
			}
			return s.revokeOnHalt(s.observeNextHeader(h, nil))
		},
		Range: func(q p2p.HeaderRangeRequest) ([]byte, error) {
			view := s.node.History()
			return q.EncodePage(view.TransportRecords(), view.Records().SignedHeaderAt)
		},
	}
}

// Caller holds the coordinator. Always authenticate duplicates so live
// receipts and conflicting signatures retain their independent semantics.
func (s *service) observeNextHeader(h protocol.SignedHeader, retain func() error) error {
	previous := s.node.ObservedHeight()
	if err := s.node.ObserveNextHeader(h, retain); err != nil {
		return err
	}
	if s.node.ObservedHeight() > previous {
		wake(s.headerWake)
	}
	return nil
}

func (s *service) commonHead() protocol.Head {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.node.Head()
}

// Revoke cached routes before releasing the coordinator, even when a
// conflict stopped a preflight check before an installation could begin.
func (s *service) revokeOnHalt(err error) error {
	if errors.Is(err, consensus.ErrSafetyHalt) {
		s.host.Update(s.node.RouteAuthority())
	}
	return err
}

// Open a deferred proof before entering the coordinator. The locked
// check still verifies the current binding and persists any conflict.
func (s *service) prepareOverlap(ctx context.Context, h uint64) error {
	view := s.node.History().WithContext(ctx)
	if view.Halted() || h <= view.Records().HistoryBaseHeight() || h > view.StateAnchor().H {
		return nil
	}
	if _, err := view.Records().SignedHeaderAt(h); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		return err
	}
	_, err := view.Records().InstalledReplay(h)
	return err
}

func (s *service) checkInstalledHeader(ctx context.Context, h protocol.SignedHeader) error {
	if err := s.prepareOverlap(ctx, h.Header.Height); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revokeOnHalt(s.node.CheckInstalledHeader(h))
}

func (s *service) acceptGossipHeader(ctx context.Context, h protocol.SignedHeader, received time.Time) pubsub.ValidationResult {
	if err := s.prepareOverlap(ctx, h.Header.Height); err != nil {
		return pubsub.ValidationIgnore
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping || s.node.Halted() {
		return pubsub.ValidationIgnore
	}
	height := s.node.Head().H
	var first time.Time
	retain := func() error {
		var err error
		first, err = s.retainLiveHeader(h, func(raw []byte) time.Time { return s.mesh.GossipReceipt(raw, received) })
		return err
	}
	var err error
	switch {
	case h.Header.Height > 0 && h.Header.Height <= height:
		err = s.node.CheckInstalledHeader(h)
		if err == nil && h.Header.Height == height {
			err = retain()
		}
	case h.Header.Height == height+1:
		err = s.observeNextHeader(h, retain)
	default:
		return pubsub.ValidationIgnore
	}
	if err = s.revokeOnHalt(err); err != nil {
		if errors.Is(err, consensus.ErrInvalidSignedHeader) && !errors.Is(err, consensus.ErrSafetyHalt) {
			return pubsub.ValidationReject
		}
		return pubsub.ValidationIgnore
	}
	if h.Header.Height < height {
		return pubsub.ValidationIgnore
	}
	if err := s.checkLiveHeader(h, first); err != nil {
		if h.Header.Height > height {
			s.setProgress(syncProgress{State: syncingHistory, Reason: err.Error()})
		}
		return pubsub.ValidationIgnore
	}
	s.evidence.Headers++
	return pubsub.ValidationAccept
}

// The caller holds the coordinator lock and has authenticated the signed header.
func (s *service) retainLiveHeader(h protocol.SignedHeader, receipt func([]byte) time.Time) (time.Time, error) {
	raw, err := protocol.MarshalSSZ(&h)
	if err != nil {
		return time.Time{}, err
	}
	return s.node.FirstLiveReceipt(h.Header.Height, raw, receipt(raw))
}

func (s *service) checkLiveHeader(h protocol.SignedHeader, first time.Time) error {
	s.evidence.HeaderHeight = h.Header.Height
	s.evidence.HeaderParent = h.Header.ParentID
	s.evidence.HeaderReceived = first
	if first.IsZero() {
		s.evidence.HeaderTiming = "first receipt unavailable"
		return consensus.ErrReceiptTime
	}
	err := consensus.CheckReceiptTime(h.Header.Time, uint64(first.Unix())) // #nosec G115 -- local Unix receipt time
	if err != nil {
		s.evidence.HeaderTiming = err.Error()
		return err
	}
	s.evidence.HeaderTiming = "timely"
	return nil
}

// The sync coordinator holds the node lock across installation and evidence publication.
func (s *service) installPublicHeader(ctx context.Context, step *historyStep, h protocol.SignedHeader, b storage.SignedReplay) error {
	return s.withWriter(func(w chainWriter) error {
		id := step.from
		result, err := step.replay(ctx, w, h.Header.Height, b, func(header protocol.ResultHeader) bool { return header == h.Header })
		if err == nil && result.advanced() {
			if s.evidence.HistoryPeer != id.String() {
				telemetry.Log(ctx, slog.LevelInfo, "history source changed", "height", h.Header.Height)
			}
			s.setProgress(syncProgress{syncingHistory, id, ""})

			s.evidence.HistoryPeer = id.String()
			if h.Header.Height == 1 {
				s.evidence.FirstSource = id.String()
			}
			if s.evidence.FirstSource == id.String() && s.evidence.FirstSourceThrough+1 == h.Header.Height {
				s.evidence.FirstSourceThrough = h.Header.Height
			}
		}
		return err
	})
}

func (s *service) refreshPublicHistory(ctx context.Context, step *historyStep) error {
	return s.download(ctx, step, func() error { return s.syncPage(ctx, step) })
}

func (s *service) syncPage(ctx context.Context, step *historyStep) error {
	exchange := s.headerExchange()
	exchange.Install = func(ctx context.Context, _ peer.ID, h protocol.SignedHeader, b storage.SignedReplay) error {
		return s.installPublicHeader(ctx, step, h, b)
	}
	return exchange.SyncPage(ctx, step.from)
}
