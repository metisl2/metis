package p2p

import (
	"slices"
	"sync"

	"github.com/metisl2/metis/protocol"
)

type headSnapshot struct {
	head       protocol.Head
	generation uint64
	encode     func() ([]byte, error)
}

func (h *Host) newSnapshot(head protocol.Head, gen uint64) *headSnapshot {
	return &headSnapshot{head: head, generation: gen, encode: sync.OnceValues(func() ([]byte, error) {
		raw, err := protocol.MarshalSSZ(&head)
		if err == nil {
			if n := h.metrics.Load(); n != nil {
				n.HeadEncodings.WithLabelValues().Inc()
			}
		}
		return raw, err
	})}
}

// Each membership change publishes a new slice. A slow walk can retain an
// old list, but sending still checks membership under the Host lock.
func (h *Host) removeRecipient(st *connectionState) {
	if i := slices.Index(h.recipients, st); i >= 0 {
		h.recipients = slices.Concat(h.recipients[:i], h.recipients[i+1:])
	}
}

func (h *Host) broadcastHeads() {
	for {
		select {
		case <-h.stopBroadcast:
			return
		case <-h.broadcast:
			h.lock.RLock()
			list := h.recipients
			h.lock.RUnlock()
			for _, st := range list {
				signal(st.send)
			}
		}
	}
}

func (h *Host) sampleStatus(st *connectionState) Status {
	h.lock.Lock()
	defer h.lock.Unlock()
	if st != nil && !st.admitted {
		st.sentGeneration = h.snapshot.generation
	}
	return Status{h.instance, h.consensusGenesis, h.executionGenesis, h.snapshot.head}
}
