package p2p

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

const archiveWitnessRelayRequestLimit = 1 + 4 + 256 // SSZ selector, offset and bounded request.
const archiveWitnessSourceTimeout = 3 * time.Second // Two attempts fit in the caller's stream deadline.

var archiveWitnessRelay = method{"history/archive-witness-relay", methodV1, archiveWitnessRelayRequestLimit, chunkBytes, false, true}

const (
	relayBundleManifest uint8 = iota + 1
	relayWitnessManifest
	relayBundleChunk
)

type archiveWitnessRequest struct {
	Kind    uint8
	Request []byte `ssz-max:"256"`
}

func (q archiveWitnessRequest) historyRoute() (method, uint64, error) {
	switch q.Kind {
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
func (h *Host) FetchRelayedBundle(ctx context.Context, gateway peer.ID, height uint64) (storage.ReplayBundle, error) {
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
		request, err := protocol.MarshalSSZ(&archiveWitnessRequest{Kind: kind, Request: raw})
		if err != nil {
			return nil, err
		}
		return h.Call(ctx, from, archiveWitnessRelay, request)
	}, true)
}

// ServeArchiveWitnessRelay forwards one bounded request to a locally verified
// Archive via its regular history service. Relayed requests cannot be relayed again.
func (h *Host) ServeArchiveWitnessRelay(ctx context.Context, sources func(uint64) []peer.ID, connect func(context.Context, peer.ID) error) {
	var forwarding sync.Mutex
	type transfer struct {
		requester peer.ID
		height    uint64
	}
	recent := lru.NewCache[transfer, peer.ID](backgroundStreams)
	h.handle(ctx, archiveWitnessRelay, func(ctx context.Context, requester peer.ID, raw []byte) ([]byte, error) {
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
		// Only the receiver can tell whether a decoded base carries the
		// required UPDATE source. On a repeated base request try the other
		// verified Archive first. A chunk always names its original content
		// and is checked against that manifest regardless of the serving peer.
		archives := sources(height)
		start := 0
		key := transfer{requester, height}
		if lastArchive, ok := recent.Get(key); len(archives) == 2 && ok {
			if q.Kind == relayBundleManifest && archives[0] == lastArchive {
				start = 1
			} else if q.Kind != relayBundleManifest && archives[1] == lastArchive {
				start = 1
			}
		}
		for i := range archives {
			id := archives[(start+i)%len(archives)]
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			attempt, cancel := context.WithTimeout(ctx, archiveWitnessSourceTimeout)
			if err := connect(attempt, id); err != nil {
				cancel()
				continue
			}
			response, err := h.Call(attempt, id, m, q.Request)
			cancel()
			if err == nil {
				if q.Kind == relayBundleManifest {
					recent.Add(key, id)
				}
				return response, nil
			}
		}
		return nil, ErrMissingWitness
	})
}
