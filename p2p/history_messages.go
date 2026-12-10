package p2p

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

const HeaderPageSize = 16

type HeaderRangeRequest struct {
	Start, Limit uint64
	Parent       common.Hash
}

type HeaderPage struct {
	Witnesses uint16 // bit i indicates the bundle for Headers[i] is servable
	First     uint64
	Head      protocol.Head
	Headers   []protocol.SignedHeader `ssz-max:"16"`
}

type ReplayPublication struct {
	Height, Part uint64
	Witness      storage.WitnessIndex
	Route        protocol.SignedRoute
	Bundle       storage.ReplayBundle
}

func (h *Host) FetchBundle(ctx context.Context, id peer.ID, height uint64) (b storage.ReplayBundle, retErr error) {
	ctx, end := telemetry.Start(ctx, "sync", "bundle_fetch")
	defer func() { end(telemetry.Result(retErr)) }()
	m, err := h.historyManifest(ctx, id, height, 0, storage.WitnessIndex{})
	if err != nil {
		return b, err
	}
	raw, err := h.fetchObject(ctx, id, height, 0, replayBundleType, m)
	if err != nil {
		return b, err
	}
	if err = Decode(raw, &b); err != nil {
		return b, errors.Join(ErrInvalidBundle, err)
	}
	if m.Witness == (storage.WitnessIndex{}) {
		return b, nil
	}
	if len(b.Witness) != 0 {
		return b, errors.Join(ErrInvalidBundle, errors.New("inline and segmented witness supplied together"))
	}
	ctx, endWitness := telemetry.Start(ctx, "sync", "witness_fetch")
	defer func() { endWitness(telemetry.Result(retErr)) }()
	stage := &h.witnesses
	if !stage.mu.TryLock() {
		return b, errBackgroundBusy
	}
	defer stage.mu.Unlock()
	f, err := stage.open(m.Witness)
	if err != nil {
		return b, err
	}
	defer func() { _ = f.Close() }()
	for f.offset < m.Witness.Length {
		part := 1 + f.offset/storage.WitnessSegmentBytes
		page, err := h.historyManifest(ctx, id, height, part, m.Witness)
		if err != nil {
			return b, err
		}
		size, err := m.Witness.SizeAt(part - 1)
		if err != nil || page.Witness != m.Witness || page.Content.Length != size {
			return b, errors.Join(ErrInvalidBundle, errors.New("witness page differs from archive index"))
		}
		if err = f.pullPage(ctx, h, id, height, part, page); err != nil {
			return b, err
		}
	}
	b.Witness, err = f.complete()
	return b, err
}

type HeaderSource interface {
	HistoryHead
	FirstSignedRecord() (uint64, error)
	SignedHeaderAt(uint64) (protocol.SignedHeader, error)
	HasWitness(uint64) (bool, error)
}

func (q HeaderRangeRequest) EncodePage(node HeaderSource) ([]byte, error) {
	if q.Start == 0 || q.Limit == 0 || q.Limit > HeaderPageSize {
		return nil, errors.New("invalid header range")
	}
	firstSigned, err := node.FirstSignedRecord()
	if err != nil {
		return nil, err
	}
	page := HeaderPage{Head: node.Head(), First: firstSigned}
	if page.First == 0 || q.Start < page.First {
		return protocol.MarshalSSZ(&page)
	}
	overlap := min(q.Start-1, page.Head.H)
	parent, err := node.BlockIDAt(overlap)
	if err != nil {
		return nil, err
	}
	first, last := q.Start, page.Head.H
	if overlap != q.Start-1 || parent != q.Parent {
		// Return the retained signed overlap even when its witness was pruned.
		if overlap < page.First {
			return protocol.MarshalSSZ(&page)
		}
		first, last = overlap, overlap
	}
	for i := first; i <= last && uint64(len(page.Headers)) < q.Limit; i++ {
		h, err := node.SignedHeaderAt(i)
		if errors.Is(err, chainview.ErrSignedRecordUnavailable) {
			break
		}
		if err != nil {
			return nil, err
		}
		available, err := node.HasWitness(i)
		if err != nil {
			return nil, err
		}
		if available {
			page.Witnesses |= 1 << len(page.Headers)
		}
		page.Headers = append(page.Headers, h)
	}
	return protocol.MarshalSSZ(&page)
}

func (h *Host) pullHistory(ctx context.Context, id peer.ID, remote protocol.Head, history HistoryHead, tryRange func(uint64) (bool, error), install func(context.Context, storage.ReplayBundle) error) error {
	local := history.Head()
	for local.H < remote.H {
		advanced, err := tryRange(local.H)
		if err != nil {
			return err
		}
		if advanced {
			next := history.Head()
			if next.H <= local.H {
				return errors.New("evidence range made no progress")
			}
			local = next
			continue
		}
		b, err := h.FetchBundle(ctx, id, local.H+1)
		if err != nil {
			return err
		}
		if err = install(ctx, b); err != nil {
			r, decodeErr := protocol.DecodeRecord(b.Record)
			if decodeErr == nil && r.Open.Parent.H == local.H && r.Open.Parent.BlockID != local.BlockID {
				return h.checkPeerConflict(ctx, id, local.H, install)
			}
			return err
		}
		next := history.Head()
		if next.H != local.H+1 {
			return errors.New("peer returned wrong height")
		}
		local = next
	}
	if local.H > remote.H {
		// A complete proof can extend beyond the peer's earlier status sample.
		id, err := history.BlockIDAt(remote.H)
		if err != nil {
			return err
		}
		if id == remote.BlockID {
			return nil
		}
	}
	if local != remote {
		return errors.New("advertised head differs from signed history")
	}
	return nil
}

// An unsigned status can prompt a lookup. Only a conflicting signed result
// checked by Import can persist a safety halt.
func (h *Host) checkPeerConflict(ctx context.Context, id peer.ID, height uint64, install func(context.Context, storage.ReplayBundle) error) error {
	if height > 0 {
		b, err := h.FetchBundle(ctx, id, height)
		if err != nil {
			return err
		}
		r, err := protocol.DecodeRecord(b.Record)
		if err != nil || r.Header.Height != height {
			return errors.New("peer returned wrong conflict record")
		}
		if err := install(ctx, b); err != nil {
			return err
		}
	}
	return errors.New("advertised history differs from common head")
}

func (h *Host) ServeStatus(head func() protocol.Head) {
	h.Handle(Status, func(_ peer.ID, raw []byte) ([]byte, error) {
		if len(raw) != 0 {
			return nil, errors.New("invalid status request")
		}
		current := head()
		return protocol.MarshalSSZ(&current)
	})
}

func (h *Host) ServePublication(ctx context.Context, authorize func(peer.ID, *ReplayPublication) error, accept func(context.Context, peer.ID, *ReplayPublication) error) {
	h.handle(ctx, Publish, func(ctx context.Context, p peer.ID, raw []byte) ([]byte, error) {
		var msg ReplayPublication
		if err := Decode(raw, &msg); err != nil {
			return nil, err
		}
		if err := authorize(p, &msg); err != nil {
			return nil, err
		}
		if msg.Witness == (storage.WitnessIndex{}) {
			if msg.Part != 0 {
				return nil, errors.New("missing published witness index")
			}
			return nil, accept(ctx, p, &msg)
		}
		return h.receiveWitness(p, &msg, func(id peer.ID, m *ReplayPublication) error { return accept(ctx, id, m) })
	})
}

func (h *Host) receiveWitness(p peer.ID, msg *ReplayPublication, accept func(peer.ID, *ReplayPublication) error) ([]byte, error) {
	stage := &h.witnesses
	if !stage.mu.TryLock() {
		return nil, errBackgroundBusy
	}
	defer stage.mu.Unlock()
	f, err := stage.open(msg.Witness)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if msg.Part != 0 {
		size, err := msg.Witness.SizeAt(msg.Part - 1)
		if err != nil || uint64(len(msg.Bundle.Witness)) != size || f.offset != (msg.Part-1)*storage.WitnessSegmentBytes {
			return nil, errors.New("incorrect published witness segment")
		}
		if err = f.append(msg.Bundle.Witness); err != nil {
			return nil, err
		}
	} else if len(msg.Bundle.Witness) != 0 {
		return nil, errors.New("unexpected inline witness")
	}
	if f.offset == msg.Witness.Length {
		if len(msg.Bundle.Record) == 0 {
			return nil, errors.New("missing signed record at witness completion")
		}
		msg.Bundle.Witness, err = f.complete()
		if err != nil {
			return nil, err
		}
		return nil, accept(p, msg)
	}
	// A pull may have left a partial segment. A publisher resumes at a segment boundary.
	if rem := f.offset % storage.WitnessSegmentBytes; rem != 0 {
		f.offset -= rem
		if err = f.Truncate(int64(f.offset)); err != nil { // #nosec G115 -- offset is within the addressable stage.
			return nil, err
		}
	}
	next := 1 + f.offset/storage.WitnessSegmentBytes
	return protocol.MarshalSSZ(&next)
}
