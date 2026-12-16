package p2p

import (
	"context"
	"errors"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// SignedReplay has two SSZ offsets of four bytes each.
const (
	signedReplayFixedBytes = 8
	signedReplayLimit      = protocol.MaxRecordBytes + storage.ReplaySourceLimit + signedReplayFixedBytes
)

type replayRequest struct {
	from   peer.ID
	height uint64
}

type replayDownload struct {
	done    chan struct{}
	aborted bool
	replay  storage.SignedReplay
	err     error
}

// Share only the immutable download, never an installation decision. Each
// waiter keeps its own budget and can switch Gateways independently.
func (h *Host) sharedReplay(ctx context.Context, from peer.ID, height uint64) (storage.SignedReplay, error) {
	key := replayRequest{from, height}
	for {
		h.lock.Lock()
		if active := h.replayDownloads[key]; active != nil {
			h.lock.Unlock()
			select {
			case <-ctx.Done():
				return storage.SignedReplay{}, ctx.Err()
			case <-active.done:
				// A short Open budget cannot cancel a longer background request.
				if ctx.Err() == nil && active.aborted {
					continue
				}
				return active.replay, active.err
			}
		}
		if h.replayDownloads == nil {
			h.replayDownloads = make(map[replayRequest]*replayDownload)
		}
		call := &replayDownload{done: make(chan struct{})}
		h.replayDownloads[key] = call
		h.lock.Unlock()
		call.replay, call.err = h.FetchSignedReplay(ctx, from, height)
		// The stream deadline may fire before the context timer.
		deadline, limited := ctx.Deadline()
		call.aborted = call.err != nil && (ctx.Err() != nil || (limited && !time.Now().Before(deadline)))
		h.lock.Lock()
		delete(h.replayDownloads, key)
		close(call.done)
		h.lock.Unlock()
		return call.replay, call.err
	}
}

func (h *Host) FetchSignedReplay(ctx context.Context, from peer.ID, height uint64) (b storage.SignedReplay, retErr error) {
	ctx, end := telemetry.Start(ctx, "sync", "bundle_fetch")
	defer func() { end(telemetry.Result(retErr)) }()
	query, err := protocol.MarshalSSZ(&height)
	if err != nil {
		return b, err
	}
	raw, err := h.Call(ctx, from, SignedReplayManifest, query)
	if err != nil {
		return b, err
	}
	var m HistoryManifest
	if err := Decode(raw, &m); err != nil {
		return b, errors.Join(ErrInvalidBundle, err)
	}
	if m.Witness != (storage.WitnessIndex{}) {
		return b, ErrInvalidBundle
	}
	raw, err = h.fetchObject(ctx, from, height, 0, signedReplayType, m, false, h.Call)
	if err != nil {
		return b, err
	}
	if err := Decode(raw, &b); err != nil {
		return b, errors.Join(ErrInvalidBundle, err)
	}
	return b, nil
}

func (s *HistoryServer) ServeSignedReplay(export func(uint64) (storage.SignedReplay, error)) {
	s.mu.Lock()
	s.signedReplay = export
	if s.cachedHistory != nil && s.cachedHistory.Manifest.Content.Kind == signedReplayType {
		s.cachedHistory = nil
	}
	s.mu.Unlock()
	s.host.Handle(SignedReplayManifest, func(_ peer.ID, raw []byte) ([]byte, error) {
		var height uint64
		if err := Decode(raw, &height); err != nil {
			return nil, err
		}
		obj, err := s.signedReplayObject(height)
		if err != nil {
			return nil, err
		}
		return protocol.MarshalSSZ(&obj.Manifest)
	})
}

func (s *HistoryServer) signedReplayObject(height uint64) (*HistoryObject, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachedHistory != nil && s.cachedHeight == height && s.cachedHistory.Manifest.Content.Kind == signedReplayType {
		return s.cachedHistory, nil
	}
	if s.signedReplay == nil {
		return nil, ErrMissingHistory
	}
	b, err := s.signedReplay(height)
	if err != nil {
		return nil, err
	}
	raw, err := protocol.MarshalSSZ(&b)
	if err != nil {
		return nil, err
	}
	obj, err := s.host.historyObject(raw, signedReplayType)
	if err != nil {
		return nil, err
	}
	s.cachedHeight, s.cachedPart, s.cachedHistory = height, 0, obj
	return obj, nil
}
