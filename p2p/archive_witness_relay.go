package p2p

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

const archiveWitnessRelayRequestLimit = 1 + 4 + 256 // SSZ selector, offset and bounded request.
const archiveWitnessSourceTimeout = 3 * time.Second

var archiveWitnessRelay = method{"history/archive-witness-relay", methodV1, archiveWitnessRelayRequestLimit, chunkBytes, false, true}

const (
	relayBundleManifest uint8 = iota + 1
	relayWitnessManifest
	relayBundleChunk

	// The receiver chooses the preference for the entire transfer, including
	// its pages and chunks. It never needs to know either Archive's PeerID.
	relayAlternate uint8 = 1 << 7
)

type archiveWitnessRequest struct {
	Kind    uint8
	Request []byte `ssz-max:"256"`
}

func (q archiveWitnessRequest) historyRoute() (method, uint64, error) {
	switch q.Kind &^ relayAlternate {
	case relayBundleManifest:
		var height uint64
		err := Decode(q.Request, &height)
		return History, height, err
	case relayWitnessManifest:
		var part segmentRequest
		err := Decode(q.Request, &part)
		return WitnessPage, part.Height, err
	case relayBundleChunk:
		var chunk ChunkRequest
		if err := Decode(q.Request, &chunk); err != nil {
			return method{}, 0, err
		}
		if chunk.Part == 0 && chunk.Content.Kind != replayBundleType ||
			chunk.Part != 0 && chunk.Content.Kind != witnessSegmentType {
			return method{}, 0, errors.New("archive relay only serves replay bundles and Witness segments")
		}
		return Chunk, chunk.Height, nil
	default:
		return method{}, 0, errors.New("invalid archive relay request")
	}
}

// FetchRelayedBundle requests evicted Witness data through a configured Gateway.
// Archive audits use FetchBundle, which only accepts the peer's own data.
func (h *Host) FetchRelayedBundle(ctx context.Context, gateway peer.ID, height uint64, alternate bool) (storage.ReplayBundle, error) {
	route := primaryRelay
	if alternate {
		route = alternateRelay
	}
	return h.fetchBundle(ctx, gateway, height, func(ctx context.Context, from peer.ID, m method, raw []byte) ([]byte, error) {
		var kind uint8
		switch m {
		case History:
			kind = relayBundleManifest
		case WitnessPage:
			kind = relayWitnessManifest
		case Chunk:
			kind = relayBundleChunk
		default:
			return nil, errors.New("unsupported archive relay request")
		}
		if alternate {
			kind |= relayAlternate
		}
		request, err := protocol.MarshalSSZ(&archiveWitnessRequest{Kind: kind, Request: raw})
		if err != nil {
			return nil, err
		}
		return h.Call(ctx, from, archiveWitnessRelay, request)
	}, route)
}

// ServeArchiveWitnessRelay forwards one bounded request to a locally verified
// Archive via its regular history service. Relayed requests cannot be relayed again.
func (h *Host) ServeArchiveWitnessRelay(ctx context.Context, sources func(uint64) []peer.ID, connect func(context.Context, peer.ID) error) {
	var forwarding sync.Mutex
	h.handle(ctx, archiveWitnessRelay, func(ctx context.Context, _ peer.ID, raw []byte) ([]byte, error) {
		var q archiveWitnessRequest
		if err := Decode(raw, &q); err != nil {
			return nil, err
		}
		m, height, err := q.historyRoute()
		if err != nil {
			return nil, err
		}
		// Forwarding also uses an outbound slot in the shared history budget.
		if !forwarding.TryLock() {
			return nil, errBackgroundBusy
		}
		defer forwarding.Unlock()
		// Keep an entire transfer on one verified Archive. A missing chunk
		// requires a fresh Manifest on the other route, even for the same H.
		archives := sources(height)
		slot := 0
		if q.Kind&relayAlternate != 0 {
			slot = 1
		}
		if slot >= len(archives) || archives[slot] == "" {
			return nil, ErrMissingWitness
		}
		id := archives[slot]
		attempt, cancel := context.WithTimeout(ctx, archiveWitnessSourceTimeout)
		defer cancel()
		if err := connect(attempt, id); err != nil {
			return nil, err
		}
		return h.Call(attempt, id, m, q.Request)
	})
}
