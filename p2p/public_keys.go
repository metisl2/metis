package p2p

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/protocol"
)

const (
	maxPublicKeyResponseBytes = 128 << 10
	publicKeyReferenceBytes   = 2 + common.HashLength
	// Fifteen entries at the full key envelope fit within the response budget.
	MaxPublicKeyLookupItems = (maxPublicKeyResponseBytes - 4) / (publicKeyReferenceBytes + 8 + protocol.MaxKeyPublicBytes)
)

var PublicKeysByID = method{"public-keys/get", methodV1, MaxPublicKeyLookupItems * publicKeyReferenceBytes, maxPublicKeyResponseBytes, false, false}

type PublicKeyPreimage struct {
	Reference protocol.KeyRecord
	PublicKey []byte `ssz-max:"8192"`
}

type publicKeyResponse struct {
	Keys []PublicKeyPreimage `ssz-max:"15"`
}

func validatePublicKeyLookup(refs []protocol.KeyRecord) error {
	if len(refs) == 0 || len(refs) > MaxPublicKeyLookupItems {
		return errors.New("invalid public key lookup length")
	}
	seen := make(map[protocol.KeyRecord]bool, len(refs))
	for _, ref := range refs {
		if ref.Algorithm == 0 || ref.KeyID == (protocol.Hash{}) || seen[ref] {
			return errors.New("invalid public key reference")
		}
		seen[ref] = true
	}
	return nil
}

func (h *Host) ServePublicKeys(ctx context.Context, public bool, lookup func(protocol.KeyRecord) ([]byte, error)) {
	allow := func(id peer.ID) bool { return h.DataExchangePeer(id, public) }
	h.handleStream(ctx, PublicKeysByID, allow, func(ctx context.Context, stream network.Stream) error {
		return h.serve(ctx, stream, PublicKeysByID, func(_ context.Context, id peer.ID, raw []byte) ([]byte, error) {
			if !allow(id) {
				return nil, errors.New("unauthorized public key peer")
			}
			var refs []protocol.KeyRecord
			if err := Decode(raw, &refs); err != nil {
				return nil, err
			}
			if err := validatePublicKeyLookup(refs); err != nil {
				return nil, err
			}
			var response publicKeyResponse
			for _, ref := range refs {
				if raw, err := lookup(ref); err == nil {
					response.Keys = append(response.Keys, PublicKeyPreimage{Reference: ref, PublicKey: raw})
				}
			}
			return protocol.MarshalSSZ(&response)
		})
	})
}

func (h *Host) FetchPublicKeys(ctx context.Context, id peer.ID, refs []protocol.KeyRecord) ([]PublicKeyPreimage, error) {
	if err := validatePublicKeyLookup(refs); err != nil {
		return nil, err
	}
	request, err := protocol.MarshalSSZ(&refs)
	if err != nil {
		return nil, err
	}
	raw, err := h.Call(network.WithNoDial(ctx, PublicKeysByID.name), id, PublicKeysByID, request)
	if err != nil {
		return nil, err
	}
	var response publicKeyResponse
	if err := Decode(raw, &response); err != nil {
		return nil, err
	}
	network := protocol.NetworkInstanceID(h.instance)
	for _, entry := range response.Keys {
		for len(refs) > 0 && refs[0] != entry.Reference {
			refs = refs[1:]
		}
		if len(refs) == 0 {
			return nil, errors.New("unrequested public key or unordered response")
		}
		ref := refs[0]
		if err := protocol.ValidatePublicKeyPreimage(network, ref.Algorithm, ref.KeyID, entry.PublicKey); err != nil {
			return nil, err
		}
		refs = refs[1:]
	}
	return response.Keys, nil
}
