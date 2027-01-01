package p2p

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/protocol"
)

const signatureArtifactType = 4
const signatureArtifactLimit = protocol.MaxProofArtifactProofBytes + protocol.SignatureProofArtifactOverhead

var authenticationEvidence = method{"history/authentication-evidence", methodV1, controlLimit, controlLimit, false, false}

type signatureOffer struct {
	Start, End uint64
	ID         common.Hash
	Manifest   HistoryManifest
}

func (s *HistoryServer) ServeSignatureEvidence(get func(uint64) (*protocol.ProofArtifact, error), coverage func(uint64) (protocol.HistoryEvidenceRange, protocol.HistoryEvidenceRange, error)) {
	s.mu.Lock()
	s.proof = get
	s.coverage = coverage
	s.mu.Unlock()
	s.host.Handle(authenticationEvidence, func(_ peer.ID, raw []byte) ([]byte, error) {
		var h uint64
		if err := Decode(raw, &h); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		obj, err := s.signatureObject(h)
		if err != nil {
			return nil, err
		}
		return protocol.MarshalSSZ(&obj)
	})
}

func (s *HistoryServer) signatureObject(h uint64) (signatureOffer, error) {
	if s.proof == nil {
		return signatureOffer{}, errors.New("signature evidence unavailable")
	}
	if h != 0 && s.cachedHeight == h && s.cachedHistory != nil && s.cachedHistory.Manifest.Content.Kind == signatureArtifactType {
		return s.offer, nil
	}
	a, err := s.proof(h)
	if err != nil || a == nil {
		return signatureOffer{}, err
	}
	j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil {
		return signatureOffer{}, err
	}
	if a.Kind != protocol.SignatureRangeProof || j.NetworkInstanceID != s.host.instance || h < j.StartHeight || h > j.EndHeight {
		return signatureOffer{}, ErrInvalidBundle
	}
	id, err := a.ID()
	if err != nil {
		return signatureOffer{}, err
	}
	raw, err := protocol.MarshalSSZ(a)
	if err != nil {
		return signatureOffer{}, err
	}
	obj, err := s.host.historyObject(raw, signatureArtifactType)
	if err != nil {
		return signatureOffer{}, err
	}
	s.cachedHeight, s.cachedPart, s.cachedHistory = h, 0, obj
	s.offer = signatureOffer{j.StartHeight, j.EndHeight, id, obj.Manifest}
	return s.offer, nil
}

// FetchSignatureEvidence checks the advertised interval and size before requesting chunks.
// Archive audits disable failover to verify what the requested peer can supply alone.
func (h *Host) FetchSignatureEvidence(ctx context.Context, id peer.ID, height uint64, maxProof, maxHeights uint32, allowFailover bool) (*protocol.ProofArtifact, error) {
	raw, err := protocol.MarshalSSZ(&height)
	if err != nil {
		return nil, err
	}
	raw, err = h.Call(ctx, id, authenticationEvidence, raw)
	if err != nil {
		return nil, err
	}
	var o signatureOffer
	if err := Decode(raw, &o); err != nil {
		return nil, err
	}
	if o.Start == 0 || o.Start > height || o.End < height || o.End-o.Start >= uint64(maxHeights) || o.Manifest.Content.Length > uint64(maxProof)+protocol.SignatureProofArtifactOverhead {
		return nil, ErrMissingHistory
	}
	raw, err = h.fetchObject(ctx, id, height, 0, signatureArtifactType, o.Manifest, allowFailover, h.Call)
	if err != nil {
		return nil, err
	}
	var a protocol.ProofArtifact
	if err := Decode(raw, &a); err != nil {
		return nil, err
	}
	artifact, err := a.ID()
	if err != nil || artifact != o.ID || a.Kind != protocol.SignatureRangeProof {
		return nil, ErrInvalidBundle
	}
	j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil || j.StartHeight != o.Start || j.EndHeight != o.End || j.NetworkInstanceID != h.instance {
		return nil, ErrInvalidBundle
	}
	return &a, nil
}

// The receiver binds the ABI manifests of one settlement, in order, to the
// BatchCommitment of the Accepted record authenticated by its own Settlement verifier.
// A reply contains at most 64 consecutive 256-byte ABI Manifests.
var finalizedManifest = method{"history/finalized-manifest", methodV1, controlLimit, da.MaxSettlementBatches * da.ManifestABIBytes, false, false}

func (h *Host) ServeFinalizedManifests(get func(common.Hash) ([]byte, error)) {
	h.Handle(finalizedManifest, func(_ peer.ID, raw []byte) ([]byte, error) {
		var id common.Hash
		if err := Decode(raw, &id); err != nil {
			return nil, err
		}
		data, err := get(id)
		if err != nil {
			return nil, err
		}
		if _, err := h.checkedManifests(data, id); err != nil {
			return nil, err
		}
		return data, nil
	})
}
func (h *Host) FetchFinalizedManifest(ctx context.Context, id peer.ID, commitment common.Hash) (da.SettledManifests, error) {
	raw, err := h.Call(ctx, id, finalizedManifest, commitment[:])
	if err != nil {
		return nil, err
	}
	return h.checkedManifests(raw, commitment)
}

func (h *Host) checkedManifests(raw []byte, commitment common.Hash) (da.SettledManifests, error) {
	s, err := da.DecodeSettledManifests(raw)
	if err != nil {
		return nil, err
	}
	ref, err := s.ID()
	if err != nil || ref != commitment || s.First().NetworkInstanceID != h.instance {
		return nil, ErrInvalidBundle
	}
	return s, nil
}
