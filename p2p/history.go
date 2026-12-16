package p2p

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/metisl2/metis/storage"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/protocol"
)

const (
	chunkBytes         = 64 << 10
	replayBundleType   = 1
	replayBundleLimit  = protocol.MaxRecordBytes + storage.WitnessSegmentBytes + storage.ReplaySourceLimit + 3*4
	bundleSSZ          = 1
	witnessSegmentType = 2
	signedReplayType   = 5
)

type HistoryManifest struct {
	Witness storage.WitnessIndex
	Content ContentRef
	Chunks  []common.Hash `ssz-max:"512"`
}

func objectLimit(kind uint16) uint64 {
	switch kind {
	case canonicalReplayType:
		return protocol.MaxRecordBytes
	case witnessSegmentType:
		return storage.WitnessSegmentBytes

	case signatureArtifactType:
		return signatureArtifactLimit
	case signedReplayType:
		return signedReplayLimit
	default:
		return historyLimit
	}
}

type HistoryObject struct {
	Manifest HistoryManifest
	raw      []byte
}
type ChunkRequest struct {
	Height, Position, Part uint64
	Content                ContentRef
}

func (h *Host) HistoryObject(raw []byte) (*HistoryObject, error) {
	return h.historyObject(raw, replayBundleType)
}
func (h *Host) historyObject(raw []byte, kind uint16) (*HistoryObject, error) {
	if len(raw) == 0 || uint64(len(raw)) > objectLimit(kind) {
		return nil, errors.New("history object size outside limit")
	}
	m := HistoryManifest{Content: Content(h.instance, kind, bundleSSZ, raw)}
	for start := 0; start < len(raw); start += chunkBytes {
		pos := uint64(len(m.Chunks))
		m.Chunks = append(m.Chunks, m.Content.ChunkHash(pos, raw[start:min(start+chunkBytes, len(raw))]))
	}
	return &HistoryObject{m, raw}, nil
}
func (o *HistoryObject) Chunk(req ChunkRequest) ([]byte, error) {
	if req.Content != o.Manifest.Content || req.Position >= uint64(len(o.Manifest.Chunks)) {
		return nil, errors.New("chunk outside referenced object")
	}
	start := req.Position * chunkBytes
	return o.raw[start:min(start+chunkBytes, uint64(len(o.raw)))], nil
}
func (h *Host) FetchHistory(ctx context.Context, from peer.ID, height uint64) ([]byte, error) {
	m, err := h.historyManifest(ctx, from, height, 0, storage.WitnessIndex{}, h.Call)
	if err != nil {
		return nil, err
	}
	if m.Witness.Length != 0 {
		return nil, errors.New("segmented history requires FetchBundle")
	}
	return h.fetchObject(ctx, from, height, 0, replayBundleType, m, false, h.Call)
}

type segmentRequest struct {
	Height, Part uint64
	Witness      storage.WitnessIndex
}

type historyCall func(context.Context, peer.ID, method, []byte) ([]byte, error)

func (h *Host) historyManifest(ctx context.Context, from peer.ID, height, part uint64, index storage.WitnessIndex, call historyCall) (HistoryManifest, error) {
	var m HistoryManifest
	method := History
	var request []byte
	var err error
	if part == 0 {
		request, err = protocol.MarshalSSZ(&height)
	} else {
		method = WitnessPage
		request, err = protocol.MarshalSSZ(&segmentRequest{height, part, index})
	}
	if err != nil {
		return m, err
	}
	raw, err := call(ctx, from, method, request)
	if err != nil {
		return m, err
	}
	if err = Decode(raw, &m); err != nil {
		return m, errors.Join(ErrInvalidBundle, err)
	}
	return m, nil
}
func (h *Host) fetchObject(ctx context.Context, from peer.ID, height, part uint64, kind uint16, m HistoryManifest, allowFailover bool, call historyCall) ([]byte, error) {
	ref := m.Content
	if err := m.validate(kind); err != nil {
		return nil, err
	}
	// The assembly outlives each chunk stream. Account for concurrent objects
	// separately from the bounded encoded and decoded frames.
	b := &h.background
	b.mu.Lock()
	size := int(ref.Length) // #nosec G115 -- bounded by historyLimit
	if b.usage.ObjectBytes+size > backgroundObjectBytes {
		b.usage.Rejected++
		b.mu.Unlock()
		return nil, errBackgroundBusy
	}
	b.usage.ObjectBytes += size
	b.usage.PeakObjectBytes = max(b.usage.PeakObjectBytes, b.usage.ObjectBytes)
	b.mu.Unlock()
	defer func() { b.mu.Lock(); b.usage.ObjectBytes -= size; b.mu.Unlock() }()
	data := make([]byte, 0, ref.Length)
	for i := range m.Chunks {
		chunk, err := h.fetchChunk(ctx, from, height, part, uint64(i), m, call)
		if err != nil && allowFailover && ctx.Err() == nil {
			for _, alternate := range h.Network().Peers() {
				if support, _ := h.Peerstore().FirstSupportedProtocol(alternate, Chunk.ID()); alternate == from || support == "" {
					continue
				}
				chunk, err = h.fetchChunk(ctx, alternate, height, part, uint64(i), m, call)
				if err == nil {
					from = alternate
					break
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
		}
		if err != nil {
			return nil, err
		}
		data = append(data, chunk...)
	}
	if Content(h.instance, kind, bundleSSZ, data) != ref {
		return nil, fmt.Errorf("%w: history content hash mismatch", ErrInvalidBundle)
	}
	return data, nil
}

func (m HistoryManifest) validate(kind uint16) error {
	ref := m.Content
	if ref.Kind != kind || ref.Version != bundleSSZ || ref.Length == 0 || ref.Length > objectLimit(kind) || uint64(len(m.Chunks)) != (ref.Length+chunkBytes-1)/chunkBytes {
		return fmt.Errorf("%w: invalid history manifest", ErrInvalidBundle)
	}
	return nil
}
func (h *Host) fetchChunk(ctx context.Context, from peer.ID, height, part, pos uint64, m HistoryManifest, call historyCall) ([]byte, error) {
	raw, err := protocol.MarshalSSZ(&ChunkRequest{height, pos, part, m.Content})
	if err != nil {
		return nil, err
	}
	chunk, err := call(ctx, from, Chunk, raw)
	if err != nil {
		return nil, err
	}
	size := min(uint64(chunkBytes), m.Content.Length-pos*chunkBytes)
	if uint64(len(chunk)) != size || m.Content.ChunkHash(pos, chunk) != m.Chunks[pos] {
		return nil, fmt.Errorf("%w: history chunk differs from manifest", ErrInvalidBundle)
	}
	return chunk, nil
}

// HistoryServer serves manifests and chunks from the same cached replay object.
type HistoryServer struct {
	coverage      func(uint64) (protocol.HistoryEvidenceRange, protocol.HistoryEvidenceRange, error)
	mu            sync.Mutex
	host          *Host
	signedReplay  func(uint64) (storage.SignedReplay, error)
	export        func(uint64, uint64) (storage.ReplayBundle, storage.WitnessIndex, error)
	replayView    func() CanonicalReplaySource
	proof         func(uint64) (*protocol.ProofArtifact, error)
	offer         signatureOffer
	cachedPart    uint64
	cachedHeight  uint64
	cachedHistory *HistoryObject
}

func (h *Host) ServeHistory(export func(uint64) (storage.ReplayBundle, error)) *HistoryServer {
	return h.ServeHistoryParts(func(height, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
		b, err := export(height)
		if err != nil {
			return b, storage.WitnessIndex{}, err
		}
		return b.TransportPart(part)
	})
}
func (h *Host) ServeHistoryParts(export func(uint64, uint64) (storage.ReplayBundle, storage.WitnessIndex, error)) *HistoryServer {
	server := &HistoryServer{host: h, export: export}
	h.Handle(History, server.Manifest)
	h.Handle(WitnessPage, server.WitnessPage)
	h.Handle(Chunk, server.Chunk)
	return server
}

// Prune excludes cache fills while the corresponding durable witnesses are removed.
func (s *HistoryServer) Prune(from, to uint64, remove func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachedHeight >= from && s.cachedHeight <= to {
		s.cachedHistory = nil
	}
	return remove()
}

func (s *HistoryServer) Object(h uint64) (*HistoryObject, error) {
	return s.object(h, 0)
}
func (s *HistoryServer) object(h, part uint64) (*HistoryObject, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachedHistory != nil && s.cachedHeight == h && s.cachedPart == part && (s.cachedHistory.Manifest.Content.Kind == replayBundleType || s.cachedHistory.Manifest.Content.Kind == witnessSegmentType) {
		return s.cachedHistory, nil
	}
	b, index, err := s.export(h, part)
	if err != nil {
		return nil, err
	}
	raw := b.Witness
	kind := uint16(witnessSegmentType)
	if part == 0 {
		kind = replayBundleType
		raw, err = protocol.MarshalSSZ(&b)
		if err != nil {
			return nil, err
		}
	}
	obj, err := s.host.historyObject(raw, kind)
	if err != nil {
		return nil, err
	}
	obj.Manifest.Witness = index
	s.cachedHeight, s.cachedPart, s.cachedHistory = h, part, obj
	return obj, nil
}
func (s *HistoryServer) Manifest(_ peer.ID, raw []byte) ([]byte, error) {
	var h uint64
	if err := Decode(raw, &h); err != nil {
		return nil, err
	}
	obj, err := s.Object(h)
	if err != nil {
		return nil, err
	}
	return protocol.MarshalSSZ(&obj.Manifest)
}
func (s *HistoryServer) WitnessPage(_ peer.ID, raw []byte) ([]byte, error) {
	var q segmentRequest
	if err := Decode(raw, &q); err != nil {
		return nil, err
	}
	if q.Part == 0 {
		return nil, errors.New("missing witness segment")
	}
	if _, err := q.Witness.SizeAt(q.Part - 1); err != nil {
		return nil, err
	}
	obj, err := s.object(q.Height, q.Part)
	if err != nil {
		return nil, err
	}
	if obj.Manifest.Witness != q.Witness {
		return nil, errors.New("archive witness changed")
	}
	return protocol.MarshalSSZ(&obj.Manifest)
}
func (s *HistoryServer) Chunk(_ peer.ID, raw []byte) ([]byte, error) {
	var req ChunkRequest
	if err := Decode(raw, &req); err != nil {
		return nil, err
	}
	kind, limit := uint16(replayBundleType), uint64(replayBundleLimit)
	if req.Content.Kind == canonicalReplayType && req.Part == 0 {
		kind, limit = canonicalReplayType, protocol.MaxRecordBytes
	} else if req.Content.Kind == signatureArtifactType && req.Part == 0 {
		kind, limit = signatureArtifactType, signatureArtifactLimit
	} else if req.Content.Kind == signedReplayType && req.Part == 0 {
		kind, limit = signedReplayType, objectLimit(signedReplayType)
	} else if req.Part > 0 {
		kind, limit = witnessSegmentType, storage.WitnessSegmentBytes
	}
	if req.Content.Kind != kind || req.Content.Version != bundleSSZ || req.Content.Length == 0 || req.Content.Length > limit || req.Position > (req.Content.Length-1)/chunkBytes {
		return nil, errors.New("chunk outside referenced object")
	}
	var obj *HistoryObject
	var err error
	if kind == signatureArtifactType {
		s.mu.Lock()
		defer s.mu.Unlock()
		offer, err := s.signatureObject(req.Height)
		if err != nil {
			return nil, err
		}
		if offer.ID == (common.Hash{}) {
			return nil, ErrMissingHistory
		}
		obj = s.cachedHistory
		if obj == nil {
			return nil, ErrMissingHistory
		}
		return obj.Chunk(req)
	}
	switch kind {
	case signedReplayType:
		obj, err = s.signedReplayObject(req.Height)
	case canonicalReplayType:
		obj, err = s.replayObject(req.Height)
	default:
		obj, err = s.object(req.Height, req.Part)
	}
	if err != nil {
		return nil, err
	}
	return obj.Chunk(req)
}
