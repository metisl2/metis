package p2p

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// HeaderExchange synchronizes signed headers with a locally coordinated history.
type HeaderExchange struct {
	Host         *Host
	Head         func() protocol.Head
	BlockIDAt    func(uint64) (common.Hash, error)
	CheckOverlap func(protocol.SignedHeader) (common.Hash, error)
	ObserveNext  func(protocol.SignedHeader) error
	Install      func(context.Context, peer.ID, protocol.SignedHeader, storage.ReplayBundle) error
	Range        func(HeaderRangeRequest) ([]byte, error)
	Gossip       func(protocol.SignedHeader) pubsub.ValidationResult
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
	if err != nil {
		return err
	}

	telemetry.From(ctx).ObserveRemote(page.Head.H, page.Head.E)
	overlap := min(parent.H, page.Head.H)
	var known common.Hash
	if len(page.Headers) == 1 && overlap > 0 && page.Headers[0].Header.Height == overlap {
		known, err = s.CheckOverlap(page.Headers[0])
	} else if len(page.Headers) > 0 {
		return s.importPage(ctx, id, parent, page)
	} else {
		known, err = s.BlockIDAt(overlap)
	}
	if err != nil {
		return err
	}
	if page.Head.H <= parent.H && known == page.Head.BlockID {
		return nil
	}
	return ErrMissingHistory
}

func (s HeaderExchange) importPage(ctx context.Context, id peer.ID, parent protocol.Head, page HeaderPage) error {
	if page.First == 0 || page.First > parent.H+1 || page.Head.H <= parent.H || uint64(len(page.Headers)) > page.Head.H-parent.H {
		return ErrInvalidHeaderPage
	}
	for i, h := range page.Headers {
		if err := s.importHeader(ctx, id, h, page.Witnesses&(1<<i) != 0); err != nil {
			return err
		}
	}
	installed := s.Head()
	if installed.H == page.Head.H && installed != page.Head {
		return errors.Join(ErrInvalidHeaderPage, errors.New("advertised head differs from verified range"))
	}
	return nil
}

func (s HeaderExchange) importHeader(ctx context.Context, id peer.ID, h protocol.SignedHeader, available bool) error {
	if err := s.ObserveNext(h); err != nil {
		return err
	}
	if !available {
		return ErrMissingWitness
	}
	b, err := s.Host.FetchBundle(ctx, id, h.Header.Height)
	if err != nil {
		return err
	}
	r, err := protocol.DecodeRecord(b.Record)
	// ObserveNext authenticates the announcement and Install independently verifies
	// the bundle signatures. The two signatures may differ for the same header.
	if err != nil || r.Header != h.Header {
		return ErrInvalidBundle
	}
	return s.Install(ctx, id, h, b)
}

func (h *Host) PeerHead(ctx context.Context, id peer.ID) (protocol.Head, error) {
	var remote protocol.Head
	raw, err := h.Call(ctx, id, Status, nil)
	if err == nil {
		err = Decode(raw, &remote)
	}
	if err == nil {
		telemetry.From(ctx).ObserveRemote(remote.H, remote.E)
	}
	return remote, err
}

type HistoryHead interface {
	Head() protocol.Head
	BlockIDAt(uint64) (common.Hash, error)
}

// SyncHistory reconciles a fetched status with local history. A publisher can
// supply signed publications when the peer is behind.
func (h *Host) SyncHistory(ctx context.Context, id peer.ID, remote protocol.Head, history HistoryHead, tryRange func(uint64) (bool, error), install func(context.Context, storage.ReplayBundle) error, publication func(uint64, uint64) (ReplayPublication, error)) error {
	local := history.Head()
	if remote.H > local.H {
		return h.pullHistory(ctx, id, remote, history, tryRange, install)
	}
	blockID, err := history.BlockIDAt(remote.H)
	if err != nil {
		return err
	}
	if blockID != remote.BlockID {
		return h.checkPeerConflict(ctx, id, remote.H, install)
	}
	if publication == nil {
		return nil
	}
	for height := remote.H; height < local.H; height++ {
		if err := h.publishHeight(ctx, id, height+1, publication); err != nil {
			return err
		}
	}
	return nil
}

func (h *Host) publishHeight(ctx context.Context, id peer.ID, height uint64, publication func(uint64, uint64) (ReplayPublication, error)) error {
	var base storage.ReplayBundle
	var part uint64
	for {
		msg, err := publication(height, part)
		if err != nil {
			return err
		}
		switch part {
		case 0:
			base = msg.Bundle
		case (msg.Witness.Length-1)/storage.WitnessSegmentBytes + 1:
			msg.Bundle.Record, msg.Bundle.Source = base.Record, base.Source
		}
		data, err := protocol.MarshalSSZ(&msg)
		if err != nil {
			return err
		}
		reply, err := h.Call(ctx, id, Publish, data)
		if err != nil {
			return err
		}
		if len(reply) == 0 {
			return nil
		}
		var next uint64
		if err = Decode(reply, &next); err != nil {
			return err
		}
		if next <= part {
			return errors.New("publication made no progress")
		}
		if _, err = msg.Witness.SizeAt(next - 1); err != nil {
			return err
		}
		part = next
	}
}

func (s HeaderExchange) ServeRange(_ peer.ID, data []byte) ([]byte, error) {
	var q HeaderRangeRequest
	if err := Decode(data, &q); err != nil {
		return nil, err
	}
	return s.Range(q)
}

func (s HeaderExchange) ValidateGossip(_ context.Context, from peer.ID, m *pubsub.Message) pubsub.ValidationResult {
	var h protocol.SignedHeader
	if err := Decode(m.Data, &h); err != nil {
		return pubsub.ValidationReject
	}
	if from == s.Host.ID() {
		return pubsub.ValidationAccept
	}
	return s.Gossip(h)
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
