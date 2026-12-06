package p2p

import (
	"context"
	"errors"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/protocol"
)

const (
	KeyRevealInventoryLimit = 64
	KeyRevealPullLimit      = 16
	keyRevealResponseBytes  = 128 << 10
	keyRevealListOffset     = 4 // Offset to the response list, and one offset per variable-size item.
	keyRevealMetadataBytes  = uint32(8 + len(protocol.Hash{}) + 4)
)

var (
	AnnounceKeyReveals  = method{"announce-key-reveals", KeyRevealInventoryLimit * keyRevealMetadataBytes, 0, false, false}
	KeyRevealInventory  = method{"get-key-reveal-inventory", 8, KeyRevealInventoryLimit * keyRevealMetadataBytes, false, false}
	KeyRevealsByRequest = method{"get-key-reveals", KeyRevealPullLimit * keyRevealMetadataBytes, keyRevealResponseBytes, false, false}
)

type KeyRevealAnnouncement struct {
	Sequence uint64
	KeyID    protocol.Hash
	Size     uint32
}

type keyRevealResponse struct {
	Reveals []protocol.KeyReveal `ssz-max:"16"`
}

func keyRevealMethod(m method) bool {
	return m == AnnounceKeyReveals || m == KeyRevealInventory || m == KeyRevealsByRequest
}

// KeyRevealPeer admits configured core links or peers advertising this instance's public mesh.
// Callers use existing connections in both cases.
func (h *Host) KeyRevealPeer(id peer.ID, public bool) bool {
	if h.gate != nil {
		return h.gate[id] != nil
	}
	if h.relay != nil {
		h.lock.RLock()
		index, ok := h.active(id)
		h.lock.RUnlock()
		if ok {
			return index != 0
		}
	}
	if public {
		mesh := h.IDFor(method{name: "public"}) + publicMeshProtocol
		supported, err := h.Peerstore().SupportsProtocols(id, mesh)
		return err == nil && len(supported) != 0
	}
	return false
}

func checkKeyRevealAnnouncements(items []KeyRevealAnnouncement, after uint64, limit int) error {
	if len(items) > limit {
		return errors.New("too many key reveal references")
	}
	for _, item := range items {
		if item.Sequence <= after || item.KeyID == (protocol.Hash{}) || item.Size == 0 || item.Size > protocol.MaxKeyRevealBytes {
			return errors.New("invalid key reveal reference")
		}
		after = item.Sequence
	}
	return nil
}

func (h *Host) ServeKeyReveals(ctx context.Context, public bool, inventory func(uint64) []KeyRevealAnnouncement, lookup func([]KeyRevealAnnouncement) []protocol.KeyReveal, announced func(peer.ID, []KeyRevealAnnouncement)) {
	allowPeer := func(id peer.ID) bool { return h.KeyRevealPeer(id, public) }
	serve := func(m method, reply func(peer.ID, []byte) ([]byte, error)) {
		h.handleStream(ctx, m, allowPeer, func(ctx context.Context, s network.Stream) error {
			return h.serve(ctx, s, m, func(_ context.Context, id peer.ID, raw []byte) ([]byte, error) {
				if !allowPeer(id) {
					return nil, errors.New("unauthorized key reveal peer")
				}
				return reply(id, raw)
			})
		})
	}
	serve(AnnounceKeyReveals, func(id peer.ID, raw []byte) ([]byte, error) {
		var items []KeyRevealAnnouncement
		if err := Decode(raw, &items); err != nil {
			return nil, err
		}
		if err := checkKeyRevealAnnouncements(items, 0, KeyRevealInventoryLimit); err != nil {
			return nil, err
		}
		if len(items) != 0 {
			announced(id, items)
		}
		return nil, nil
	})
	serve(KeyRevealInventory, func(_ peer.ID, raw []byte) ([]byte, error) {
		var after uint64
		if err := Decode(raw, &after); err != nil {
			return nil, err
		}
		items := inventory(after)
		return protocol.MarshalSSZ(&items)
	})
	serve(KeyRevealsByRequest, func(_ peer.ID, raw []byte) ([]byte, error) {
		var items []KeyRevealAnnouncement
		if err := Decode(raw, &items); err != nil {
			return nil, err
		}
		if err := checkKeyRevealAnnouncements(items, 0, KeyRevealPullLimit); err != nil {
			return nil, err
		}
		if len(items) == 0 || keyRevealPullCount(items) != len(items) {
			return nil, errors.New("invalid key reveal pull size")
		}
		return protocol.MarshalSSZ(&keyRevealResponse{Reveals: lookup(items)})
	})
}

// keyRevealPullCount returns the largest prefix that fits one bounded response.
func keyRevealPullCount(items []KeyRevealAnnouncement) int {
	size := keyRevealListOffset
	for i, item := range items {
		size += int(item.Size) + keyRevealListOffset
		if i == KeyRevealPullLimit || size > keyRevealResponseBytes {
			return i
		}
	}
	return len(items)
}

// PlanKeyRevealPull includes only wanted entries and returns the number of
// metadata entries examined, leaving the rest for a subsequent batch.
func PlanKeyRevealPull(items []KeyRevealAnnouncement, wants func(KeyRevealAnnouncement) bool) ([]KeyRevealAnnouncement, int) {
	var wanted []KeyRevealAnnouncement
	for i, item := range items {
		if wants(item) {
			wanted = append(wanted, item)
			if keyRevealPullCount(wanted) < len(wanted) {
				return wanted[:len(wanted)-1], i
			}
		}
	}
	return wanted, len(items)
}

func (h *Host) FetchKeyRevealInventory(ctx context.Context, id peer.ID, after uint64) ([]KeyRevealAnnouncement, error) {
	request, err := protocol.MarshalSSZ(&after)
	if err != nil {
		return nil, err
	}
	raw, err := h.Call(network.WithNoDial(ctx, KeyRevealInventory.name), id, KeyRevealInventory, request)
	if err != nil {
		return nil, err
	}
	var items []KeyRevealAnnouncement
	if err := Decode(raw, &items); err != nil {
		return nil, err
	}
	return items, checkKeyRevealAnnouncements(items, after, KeyRevealInventoryLimit)
}

func (h *Host) FetchKeyReveals(ctx context.Context, id peer.ID, items []KeyRevealAnnouncement) ([]protocol.KeyReveal, error) {
	request, err := protocol.MarshalSSZ(&items)
	if err != nil {
		return nil, err
	}
	raw, err := h.Call(network.WithNoDial(ctx, KeyRevealsByRequest.name), id, KeyRevealsByRequest, request)
	if err != nil {
		return nil, err
	}
	var response keyRevealResponse
	if err := Decode(raw, &response); err != nil {
		return nil, err
	}
	if err := response.validate(protocol.NetworkInstanceID(h.instance), items); err != nil {
		return nil, err
	}
	return response.Reveals, nil
}

func (r keyRevealResponse) validate(instance protocol.NetworkInstanceID, items []KeyRevealAnnouncement) error {
	for _, reveal := range r.Reveals {
		for len(items) > 0 && items[0].Sequence < reveal.Sequence {
			items = items[1:]
		}
		if len(items) == 0 || items[0].Sequence != reveal.Sequence ||
			protocol.ConsensusKeyID(instance, reveal.Algorithm, reveal.PublicKey) != items[0].KeyID {
			return errors.New("unrequested key reveal")
		}
		size, err := protocol.SizeSSZ(&reveal)
		if err != nil || size != int(items[0].Size) {
			return errors.New("key reveal size differs from announcement")
		}
		items = items[1:]
	}
	return nil
}
