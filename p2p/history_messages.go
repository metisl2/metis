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
	First   uint64
	Head    protocol.Head
	Headers []protocol.SignedHeader `ssz-max:"16"`
}

type ReplayPublication struct {
	Route  protocol.SignedRoute
	Replay storage.SignedReplay
}

func (h *Host) FetchBundle(ctx context.Context, id peer.ID, height uint64) (storage.ReplayBundle, error) {
	return h.fetchBundle(ctx, id, height, h.Call, false)
}

func (h *Host) fetchBundle(ctx context.Context, id peer.ID, height uint64, call historyCall, relayed bool) (b storage.ReplayBundle, retErr error) {
	ctx, end := telemetry.Start(ctx, "sync", "bundle_fetch")
	defer func() { end(telemetry.Result(retErr)) }()
	m, err := h.historyManifest(ctx, id, height, 0, storage.WitnessIndex{}, call)
	if err != nil {
		return b, err
	}
	if m.Content.Length > replayBundleLimit {
		return b, errors.Join(ErrInvalidBundle, errors.New("replay bundle exceeds encoded limit"))
	}
	raw, err := h.fetchObject(ctx, id, height, 0, replayBundleType, m, false, call)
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
	f, err := stage.open(m.Witness, id, relayed)
	if err != nil {
		return b, err
	}
	defer func() { _ = f.Close() }()
	for f.offset < m.Witness.Length {
		part := 1 + f.offset/storage.WitnessSegmentBytes
		page, err := h.historyManifest(ctx, id, height, part, m.Witness, call)
		if err != nil {
			return b, err
		}
		size, err := m.Witness.SizeAt(part - 1)
		if err != nil || page.Witness != m.Witness || page.Content.Length != size {
			return b, errors.Join(ErrInvalidBundle, errors.New("witness page differs from archive index"))
		}
		if err = f.pullPage(ctx, h, id, height, part, page, call); err != nil {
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
		// Return the retained signed overlap for fork detection.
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
		page.Headers = append(page.Headers, h)
	}
	return protocol.MarshalSSZ(&page)
}

func (h *Host) pullHistory(ctx context.Context, id peer.ID, remote protocol.Head, history HistoryHead, tryRange func(uint64) (bool, error), install func(context.Context, uint64, storage.SignedReplay) error) error {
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
		// A concurrent Open or a background import can advance the local
		// history during evidence lookup. Resume from its verified suffix.
		if next := history.Head(); next.H > local.H {
			local = next
			continue
		}
		b, err := h.sharedReplay(ctx, id, local.H+1)
		if err != nil {
			return err
		}
		// Install also authenticates overlaps. Never skip a late signed
		// record merely because another source installed that height.
		if err = install(ctx, local.H+1, b); err != nil {
			if errors.Is(err, ErrInvalidBundle) {
				return err
			}
			r, decodeErr := protocol.DecodeRecord(b.Record)
			if decodeErr == nil && r.Open.Parent.H == local.H && r.Open.Parent.BlockID != local.BlockID {
				return h.checkPeerConflict(ctx, id, local.H, install)
			}
			return err
		}
		next := history.Head()
		if next.H <= local.H {
			return errors.New("peer returned wrong height")
		}
		local = next
	}
	if local.H > remote.H {
		// A concurrent import or complete proof can extend beyond the peer's earlier Head sample.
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

// An unsigned Head can prompt an overlap lookup. A conflicting signed
// result at that height can persist a safety halt.
func (h *Host) checkPeerConflict(ctx context.Context, id peer.ID, height uint64, install func(context.Context, uint64, storage.SignedReplay) error) error {
	if height > 0 {
		b, err := h.FetchSignedReplay(ctx, id, height)
		if err != nil {
			return err
		}
		if err := install(ctx, height, b); err != nil {
			return err
		}
	}
	return errors.New("advertised history differs from common head")
}

func (h *Host) ServePublication(ctx context.Context, mesh *PublicMesh, accept func(context.Context, peer.ID, *ReplayPublication, PublicationArrival) error) {
	h.handle(ctx, Publish, func(ctx context.Context, p peer.ID, raw []byte) ([]byte, error) {
		var arrival PublicationArrival
		if mesh != nil {
			var done func()
			arrival, done = mesh.headers.beginPublication()
			defer done()
		}
		var msg ReplayPublication
		if err := Decode(raw, &msg); err != nil {
			return nil, err
		}
		return nil, accept(ctx, p, &msg, arrival)
	})
}
