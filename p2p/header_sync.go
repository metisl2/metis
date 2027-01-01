package p2p

import (
	"context"
	"errors"
	"time"

	"github.com/ethereum/go-ethereum/common"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	multistream "github.com/multiformats/go-multistream"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

var ErrNoHeaderService = errors.New("peer does not serve header ranges")

// HeaderExchange synchronizes signed headers with a locally coordinated history.
type HeaderExchange struct {
	Host            *Host
	Head            func() protocol.Head
	InstalledHeadAt func(context.Context, uint64) (protocol.Head, error)
	CheckOverlap    func(context.Context, protocol.SignedHeader) error
	ObserveNext     func(context.Context, protocol.SignedHeader) error
	Install         func(context.Context, peer.ID, protocol.SignedHeader, storage.SignedReplay) error
	Range           func(HeaderRangeRequest) ([]byte, error)
	Gossip          func(context.Context, protocol.SignedHeader, time.Time) pubsub.ValidationResult
}

func (s HeaderExchange) SyncPage(ctx context.Context, id peer.ID) error {
	parent := s.Head()
	q, err := protocol.MarshalSSZ(&HeaderRangeRequest{Start: parent.H + 1, Limit: HeaderPageSize, Parent: parent.BlockID})
	if err != nil {
		return err
	}
	fetchCtx, end := telemetry.Start(ctx, "sync", "header_fetch")
	data, err := s.Host.Call(fetchCtx, id, HeadersByRange, q)
	var page HeaderPage
	if err == nil {
		if decodeErr := Decode(data, &page); decodeErr != nil {
			err = errors.Join(ErrInvalidHeaderPage, decodeErr)
		}
	}
	end(telemetry.Result(err))
	if errors.Is(err, multistream.ErrNotSupported[libprotocol.ID]{}) {
		_ = s.Host.Peerstore().RemoveProtocols(id, HeadersByRange.ID())
		return ErrNoHeaderService
	}
	if err != nil {
		return err
	}

	telemetry.From(ctx).ObserveRemote(page.Head.H, page.Head.E)
	overlap := min(parent.H, page.Head.H)
	if len(page.Headers) == 1 && overlap > 0 && page.Headers[0].Header.Height == overlap {
		// Authenticate signed evidence even if the unsigned tip is inconsistent.
		if err := s.CheckOverlap(ctx, page.Headers[0]); err != nil {
			return err
		}
	} else if len(page.Headers) > 0 {
		return s.importPage(ctx, id, parent, page)
	}
	if page.Head.H > parent.H {
		return ErrMissingHistory
	}
	return s.checkPageHead(ctx, parent, page.Head)
}

func (s HeaderExchange) checkPageHead(ctx context.Context, installed, advertised protocol.Head) error {
	if advertised.H < installed.H {
		historical, err := s.InstalledHeadAt(ctx, advertised.H)
		if err != nil {
			return err
		}
		installed = historical
	}
	if installed != advertised {
		return ErrInvalidHeaderPage
	}
	return nil
}

func (s HeaderExchange) importPage(ctx context.Context, id peer.ID, parent protocol.Head, page HeaderPage) error {
	if page.First == 0 || page.First > parent.H+1 || page.Head.H <= parent.H || uint64(len(page.Headers)) > page.Head.H-parent.H {
		return ErrInvalidHeaderPage
	}
	for _, h := range page.Headers {
		if err := s.importHeader(ctx, id, h); err != nil {
			return err
		}
	}
	installed := s.Head()
	if installed.H >= page.Head.H {
		return s.checkPageHead(ctx, installed, page.Head)
	}
	return nil
}

func (s HeaderExchange) importHeader(ctx context.Context, id peer.ID, h protocol.SignedHeader) error {
	if err := s.ObserveNext(ctx, h); err != nil {
		return err
	}
	// ObserveNext authenticates a late overlap under the coordinator lock.
	if h.Header.Height <= s.Head().H {
		return nil
	}
	b, err := s.Host.sharedReplay(ctx, id, h.Header.Height)
	if err != nil {
		return err
	}
	return s.Install(ctx, id, h, b)
}

type HistoryHead interface {
	Head() protocol.Head
	BlockIDAt(uint64) (common.Hash, error)
}

// ReconciliationHistory also resolves commitments overtaken by a range.
type ReconciliationHistory interface {
	HistoryHead
	InstalledHeadAt(uint64) (protocol.Head, error)
}

var ErrHeadMismatch = errors.New("peer head disagrees with installed commitments")

// PublicationProgress tracks consecutive Publish acknowledgments on
// one connection. A failed call leaves the last acknowledged height intact.
type PublicationProgress struct {
	Connection string
	Through    uint64
}

// ReconcileHistory authenticates the overlap and publishes an acknowledged
// suffix on the selected connection. Downloading a successor is a separate step.
func (h *Host) ReconcileHistory(ctx context.Context, id peer.ID, remote protocol.Head, history ReconciliationHistory, install func(context.Context, uint64, storage.SignedReplay) error, destination *PublicationProgress, publication func(uint64) (ReplayPublication, error)) error {
	local := history.Head()
	if remote.H > local.H {
		return ErrHeadMismatch
	}
	blockID, err := history.BlockIDAt(remote.H)
	if err != nil {
		return err
	}
	if blockID != remote.BlockID {
		return h.checkPeerConflict(ctx, id, remote.H, install)
	}
	overlap := local
	if remote.H < local.H {
		overlap, err = history.InstalledHeadAt(remote.H)
		if err != nil {
			return err
		}
	}
	if remote != overlap {
		return ErrHeadMismatch
	}
	if destination == nil {
		return nil
	}
	var conn network.Conn
	for _, c := range h.Network().ConnsToPeer(id) {
		if c.ID() == destination.Connection {
			conn = c
			break
		}
	}
	if conn == nil {
		return network.ErrNoConn
	}
	for height := max(remote.H, destination.Through); height < local.H; height++ {
		msg, err := publication(height + 1)
		if err != nil {
			return err
		}
		data, err := protocol.MarshalSSZ(&msg)
		if err != nil {
			return err
		}
		reply, err := h.exchange(ctx, streamTarget{circuit: conn}, Publish, data, nil)
		if err != nil {
			return err
		}
		if len(reply) != 0 {
			return errors.New("unexpected publication response")
		}
		destination.Through = height + 1
	}
	return nil
}

func (s HeaderExchange) ServeRange(_ peer.ID, data []byte) ([]byte, error) {
	var q HeaderRangeRequest
	if err := Decode(data, &q); err != nil {
		return nil, err
	}
	return s.Range(q)
}

func (s HeaderExchange) ValidateGossip(ctx context.Context, from peer.ID, m *pubsub.Message) pubsub.ValidationResult {
	var h protocol.SignedHeader
	if err := Decode(m.Data, &h); err != nil {
		return pubsub.ValidationReject
	}
	if from == s.Host.ID() {
		return pubsub.ValidationAccept
	}
	received, _ := m.ValidatorData.(time.Time)
	return s.Gossip(ctx, h, received)
}

func (m *PublicMesh) PublishHeader(ctx context.Context, header protocol.SignedHeader) error {
	raw, err := protocol.MarshalSSZ(&header)
	if err != nil {
		return err
	}
	return m.Blocks.Publish(ctx, raw)
}

var ErrInvalidHeaderPage = errors.New("invalid served header range")

var ErrMissingWitness = errors.New("peer lacks witness at required height")

var ErrMissingHistory = errors.New("range unavailable at local parent")

var ErrInvalidBundle = errors.New("invalid replay bundle")
