package p2p

import (
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/protocol"
)

// ProgressPath is a point-in-time observation. Revision changes on a
// commitment change, including a return to an earlier announcement.
type ProgressPath struct {
	Connection string
	Head       protocol.Head
	Revision   uint64
}

// ProgressPaths never waits for admission or opens a stream.
func (h *Host) ProgressPaths(id peer.ID) []ProgressPath {
	conns := h.Network().ConnsToPeer(id)
	paths := make([]ProgressPath, 0, len(conns))
	h.lock.RLock()
	defer h.lock.RUnlock()
	for _, c := range conns {
		st := h.connections[c.ID()]
		if st != nil && st.admitted && st.drained == nil && !st.stale && !c.IsClosed() {
			paths = append(paths, ProgressPath{c.ID(), st.remote, st.headRevision})
		}
	}
	return paths
}
