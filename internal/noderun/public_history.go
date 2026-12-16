package noderun

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/common"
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
		Host: s.host, Head: s.commonHead, CheckOverlap: s.installedBlockID,
		Install: s.installPublicHeader, Gossip: s.acceptGossipHeader,
		BlockIDAt: s.BlockIDAt,
		ObserveNext: func(h protocol.SignedHeader) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if h.Header.Height <= s.node.Head().H {
				return s.headerResult(s.node.CheckInstalledHeader(h))
			}
			return s.headerResult(s.observeNextHeader(h, nil))
		},
		Range: func(q p2p.HeaderRangeRequest) ([]byte, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			return q.EncodePage(s.node.Records())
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
		select {
		case s.headerWake <- struct{}{}:
		default:
		}
	}
	return nil
}

func (s *service) commonHead() protocol.Head {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.node.Head()
}

// A conflicting signed observation revokes the host's cached route authority.
func (s *service) headerResult(err error) error {
	if errors.Is(err, consensus.ErrSafetyHalt) {
		s.host.Update(s.node.RouteAuthority())
	}
	return err
}

func (s *service) installedBlockID(h protocol.SignedHeader) (common.Hash, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.headerResult(s.node.CheckInstalledHeader(h)); err != nil {
		return common.Hash{}, err
	}
	return s.node.Records().BlockIDAt(h.Header.Height)
}

func (s *service) acceptGossipHeader(h protocol.SignedHeader, received time.Time) pubsub.ValidationResult {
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
	if err = s.headerResult(err); err != nil {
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
func (s *service) installPublicHeader(ctx context.Context, id peer.ID, h protocol.SignedHeader, b storage.SignedReplay) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.admitStep(ctx, h.Header.Height); err != nil {
		return err
	}
	err := s.install(ctx, b, func(header protocol.ResultHeader) bool { return header == h.Header })
	if err == nil {
		if step, _ := ctx.Value(stepKey{}).(*historyStep); step != nil && s.syncer.active == step {
			step.parent = s.node.Head()
		}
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
}

func (s *service) refreshPublicHistory(ctx context.Context, id peer.ID) (bool, error) {
	before := s.commonHead().H
	var evidenceErr error
	if len(s.node.History().FinalizedCandidates(before)) > 0 {
		evidenceErr = s.syncFinalizedRange(ctx, id)
		if evidenceErr == nil || errors.Is(evidenceErr, consensus.ErrSafetyHalt) {
			return evidenceErr == nil && s.commonHead().H > before, evidenceErr
		}
	}
	if s.proofVerifier != nil {
		err := s.syncSignatureRange(ctx, id)
		if err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
			return err == nil && s.commonHead().H > before, err
		}
		evidenceErr = errors.Join(evidenceErr, err)
	}
	if err := s.headerExchange().SyncPage(ctx, id); err != nil {
		return false, errors.Join(err, evidenceErr)
	}
	return s.commonHead().H > before, nil
}
