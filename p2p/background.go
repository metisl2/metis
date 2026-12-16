package p2p

import (
	"context"
	"errors"
	"sync"

	"github.com/libp2p/go-libp2p/core/network"
)

// Development profile. Both directions draw from the same per-host pool.
// Bytes are reservations for wire payloads and decoded frames, not process RSS.
const (
	backgroundStreams     = 4
	backgroundConnections = 3
	backgroundObjectBytes = 64 << 20 // aggregate in-flight history assemblies
	backgroundBytes       = 4 * (controlLimit + TxResponseLimit)
)

type BackgroundUsage struct {
	Streams, Connections, Bytes                   int
	PeakStreams, PeakConnections, PeakBytes       int
	StreamLimit, ConnectionLimit, ByteLimit       int
	ObjectBytes, PeakObjectBytes, ObjectByteLimit int
	Rejected                                      uint64
}

type backgroundBudget struct {
	mu          sync.Mutex
	connections map[string]int
	usage       BackgroundUsage
}

func (h *Host) BackgroundUsage() BackgroundUsage {
	b := &h.background
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.usage
	u.StreamLimit, u.ConnectionLimit, u.ByteLimit = backgroundStreams, backgroundConnections, backgroundBytes
	u.ObjectByteLimit = backgroundObjectBytes
	return u
}

var errBackgroundBusy = errors.New("background service budget exhausted")

// HistoryInterrupted reports local admission pressure or an interrupted
// stream. Neither contradicts the remote Head. Retry history independently.
func HistoryInterrupted(err error) bool {
	return errors.Is(err, errBackgroundBusy) || errors.Is(err, network.ErrReset) || errors.Is(err, context.Canceled)
}

func (h *Host) admitBackground(id string, m method) (func(), error) {
	switch m {
	case History, SignedReplayManifest, historyAvailability, authenticationEvidence, finalizedManifest, replayRecords, WitnessPage, Chunk, archiveWitnessRelay, recoverySnapshotPage, HeadersByRange, SubmitTransaction, AnnounceTransactions, TransactionsByHash, TransactionInventory,
		AnnounceKeyReveals, KeyRevealInventory, KeyRevealsByRequest, PublicKeysByID:
	default:
		return nil, nil
	}
	cost := int(m.requestLimit + m.responseLimit)
	if m.compressRequest {
		cost += int(m.requestLimit)
	}
	if m.compressResponse {
		cost += int(m.responseLimit)
	}
	b := &h.background
	b.mu.Lock()
	defer b.mu.Unlock()
	u := &b.usage
	if u.Streams >= backgroundStreams || u.Bytes+cost > backgroundBytes || b.connections[id] == 0 && len(b.connections) >= backgroundConnections {
		u.Rejected++
		return nil, errBackgroundBusy
	}
	if b.connections == nil {
		b.connections = make(map[string]int)
	}
	b.connections[id]++
	u.Streams++
	u.Bytes += cost
	u.Connections = len(b.connections)
	u.PeakConnections = max(u.PeakConnections, u.Connections)
	u.PeakStreams = max(u.PeakStreams, u.Streams)
	u.PeakBytes = max(u.PeakBytes, u.Bytes)
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.connections[id]--
		if b.connections[id] == 0 {
			delete(b.connections, id)
		}
		u.Connections = len(b.connections)
		u.Streams--
		u.Bytes -= cost
	}, nil
}
