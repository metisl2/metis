package p2p

import (
	"context"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

const canonicalReplayType = 3

var historyAvailability = method{"history/availability", methodV1, controlLimit, controlLimit, false, false}

var replayRecords = method{"history/replay-records", methodV1, controlLimit, controlLimit, false, false}

// EvidenceSources keeps auxiliary peers scoped to the services they offer.
// The selected range provider remains the first candidate during discovery.
type EvidenceSources struct {
	Records, Witnesses, Relays, Keys []peer.ID
}

func (h *Host) EvidenceSources(primary peer.ID) EvidenceSources {
	var sources EvidenceSources
	peers := h.Network().Peers()
	for i, id := range append([]peer.ID{primary}, peers...) {
		if i > 0 && id == primary {
			continue
		}
		ids, _ := h.Peerstore().GetProtocols(id)
		has := func(m method) bool { return slices.Contains(ids, m.ID()) }
		if id == primary || (has(historyAvailability) && has(replayRecords) && has(Chunk)) {
			sources.Records = append(sources.Records, id)
		}
		if id == primary || (has(History) && has(Chunk)) {
			sources.Witnesses = append(sources.Witnesses, id)
		}
		if has(archiveWitnessRelay) {
			sources.Relays = append(sources.Relays, id)
		}
		if id == primary || has(PublicKeysByID) {
			sources.Keys = append(sources.Keys, id)
		}
	}
	return sources
}

// ReplayRecordRequest selects a one-height page by its exact endpoints.
type ReplayRecordRequest struct {
	Height                      uint64
	Parent, BlockID, RecordHash common.Hash
}

// A zero view selects the current head. Next pages name that immutable endpoint.
type AvailabilityRequest struct {
	Height, ViewHeight uint64
	ViewBlockID        common.Hash
}

type AvailabilityPage struct {
	ViewHeight                     uint64
	ViewBlockID                    common.Hash
	FirstReplay                    uint64
	Record                         ReplayRecordRequest
	HasRawSignatures               bool
	SignatureRange, FinalizedRange protocol.HistoryEvidenceRange
}

type CanonicalReplaySource interface {
	Head() protocol.Head
	FirstRecord() uint64
	InstalledRecord(uint64) ([]byte, error)
	BlockIDAt(uint64) (common.Hash, error)
	InstalledReplay(uint64) (protocol.ReplayRecord, error)
}

// ServeReplayRecords uses the published history view and the existing bounded
// chunk transport. No original signatures or execution witness are needed.
func (s *HistoryServer) ServeReplayRecords(view func() CanonicalReplaySource) {
	s.mu.Lock()
	s.replayView = view
	s.mu.Unlock()
	s.host.Handle(historyAvailability, func(_ peer.ID, raw []byte) ([]byte, error) {
		var q AvailabilityRequest
		if err := Decode(raw, &q); err != nil {
			return nil, err
		}
		page, err := q.page(view(), s.host.instance)
		if err != nil {
			return nil, err
		}
		if err := s.addCoverage(&page); err != nil {
			return nil, err
		}
		return protocol.MarshalSSZ(&page)
	})
	s.host.Handle(replayRecords, func(_ peer.ID, raw []byte) ([]byte, error) {
		var q ReplayRecordRequest
		if err := Decode(raw, &q); err != nil {
			return nil, err
		}
		if q.Height == 0 || q.RecordHash == (common.Hash{}) {
			return nil, errors.New("invalid replay height")
		}
		v := view()
		last, err := v.BlockIDAt(q.Height)
		if err != nil {
			return nil, err
		}
		parent, err := v.BlockIDAt(q.Height - 1)
		if err != nil {
			return nil, err
		}
		if parent != q.Parent || last != q.BlockID {
			return nil, errors.New("replay endpoints unavailable")
		}
		o, err := s.replayObject(q.Height)
		if err != nil {
			return nil, err
		}
		hash, err := protocol.ReplayRecordHash(q.Height, o.raw)
		if err != nil || hash != q.RecordHash {
			return nil, errors.New("replay identity unavailable")
		}
		return protocol.MarshalSSZ(&o.Manifest)
	})
}

func (s *HistoryServer) addCoverage(page *AvailabilityPage) error {
	s.mu.Lock()
	coverage := s.coverage
	s.mu.Unlock()
	if page.Record.Height != 0 && coverage != nil {
		var err error
		page.SignatureRange, page.FinalizedRange, err = coverage(page.Record.Height)
		if err != nil {
			return err
		}
		for _, ref := range []*protocol.HistoryEvidenceRange{&page.SignatureRange, &page.FinalizedRange} {
			if ref.End > page.ViewHeight {
				*ref = protocol.HistoryEvidenceRange{}
			}
		}
	}
	return nil
}

func (q AvailabilityRequest) page(v CanonicalReplaySource, instance common.Hash) (AvailabilityPage, error) {
	head := v.Head()
	page := AvailabilityPage{ViewHeight: head.H, ViewBlockID: head.BlockID, FirstReplay: v.FirstRecord()}
	if q.ViewBlockID != (common.Hash{}) {
		id, err := v.BlockIDAt(q.ViewHeight)
		if err != nil || id != q.ViewBlockID {
			return AvailabilityPage{}, errors.New("history view unavailable")
		}
		page.ViewHeight, page.ViewBlockID = q.ViewHeight, id
	} else if q.ViewHeight != 0 {
		return AvailabilityPage{}, errors.New("missing view identity")
	}
	if page.FirstReplay > page.ViewHeight {
		page.FirstReplay = 0
	}
	if page.FirstReplay == 0 || q.Height < page.FirstReplay || q.Height > page.ViewHeight {
		return page, nil
	}
	ref, raw, err := transportReplay(v, instance, q.Height)
	if err != nil {
		return AvailabilityPage{}, err
	}
	ref.RecordHash, err = protocol.ReplayRecordHash(q.Height, raw)
	if err != nil {
		return AvailabilityPage{}, err
	}
	page.Record = ref
	_, err = v.InstalledRecord(q.Height)
	if err != nil && !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		return AvailabilityPage{}, err
	}
	page.HasRawSignatures = err == nil
	return page, nil
}

// HistoryAvailability returns a discovery hint, scoped to the selected peer and
// view. The caller authenticates selected records and evidence independently.
func (h *Host) HistoryAvailability(ctx context.Context, from peer.ID, q AvailabilityRequest) (AvailabilityPage, error) {
	var page AvailabilityPage
	raw, err := protocol.MarshalSSZ(&q)
	if err != nil {
		return page, err
	}
	raw, err = h.Call(ctx, from, historyAvailability, raw)
	if err != nil {
		return page, err
	}
	if err := Decode(raw, &page); err != nil {
		return AvailabilityPage{}, err
	}
	if (q.ViewBlockID != (common.Hash{}) && (q.ViewBlockID != page.ViewBlockID || q.ViewHeight != page.ViewHeight)) || page.FirstReplay > page.ViewHeight {
		return AvailabilityPage{}, ErrInvalidBundle
	}
	hasRecord := q.Height > 0 && page.FirstReplay > 0 && q.Height >= page.FirstReplay && q.Height <= page.ViewHeight
	for _, ref := range []protocol.HistoryEvidenceRange{page.SignatureRange, page.FinalizedRange} {
		if ref != (protocol.HistoryEvidenceRange{}) && (!hasRecord || ref.Start == 0 || ref.Start > q.Height || ref.End < q.Height || ref.End > page.ViewHeight || ref.ID == (common.Hash{})) {
			return AvailabilityPage{}, ErrInvalidBundle
		}
	}
	if hasRecord {
		if page.Record.Height != q.Height || page.Record.RecordHash == (common.Hash{}) || page.Record.BlockID == (common.Hash{}) {
			return AvailabilityPage{}, ErrInvalidBundle
		}
		if q.Height == page.ViewHeight && page.Record.BlockID != page.ViewBlockID {
			return AvailabilityPage{}, ErrInvalidBundle
		}
	} else if page.Record != (ReplayRecordRequest{}) || page.HasRawSignatures {
		return AvailabilityPage{}, ErrInvalidBundle
	}
	return page, nil
}

func (s *HistoryServer) replayObject(height uint64) (*HistoryObject, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayView == nil {
		return nil, errors.New("canonical replay unavailable")
	}
	if s.cachedHistory != nil && s.cachedHistory.Manifest.Content.Kind == canonicalReplayType && s.cachedHeight == height {
		return s.cachedHistory, nil
	}
	_, raw, err := transportReplay(s.replayView(), s.host.instance, height)
	if err != nil {
		return nil, err
	}
	o, err := s.host.historyObject(raw, canonicalReplayType)
	if err == nil {
		s.cachedHistory, s.cachedHeight, s.cachedPart = o, height, 0
	}
	return o, err
}

// FetchReplayRecord checks the transport identity and requested header endpoints.
// Installation still requires historical authentication and execution.
func (h *Host) FetchReplayRecord(ctx context.Context, from peer.ID, q ReplayRecordRequest) (*protocol.ReplayRecord, error) {
	raw, err := protocol.MarshalSSZ(&q)
	if err != nil {
		return nil, err
	}
	raw, err = h.Call(ctx, from, replayRecords, raw)
	if err != nil {
		return nil, err
	}
	var m HistoryManifest
	if err := Decode(raw, &m); err != nil {
		return nil, err
	}
	if m.Content.Length > protocol.MaxRecordBytes || m.Witness != (storage.WitnessIndex{}) {
		return nil, ErrInvalidBundle
	}
	raw, err = h.fetchObject(ctx, from, q.Height, 0, canonicalReplayType, m, false, h.Call)
	if err != nil {
		return nil, err
	}
	hash, err := protocol.ReplayRecordHash(q.Height, raw)
	if err != nil || hash != q.RecordHash {
		return nil, ErrInvalidBundle
	}
	var r protocol.ReplayRecord
	if err := Decode(raw, &r); err != nil {
		return nil, err
	}
	if err := q.checkEndpoints(h.instance, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// A discovery or chunk request checks the content and its two local
// locators. It must not cause a peer to open an entire proof interval.
func transportReplay(v CanonicalReplaySource, instance common.Hash, height uint64) (ReplayRecordRequest, []byte, error) {
	q := ReplayRecordRequest{Height: height}
	if height == 0 {
		return q, nil, ErrMissingHistory
	}
	r, err := v.InstalledReplay(height)
	if err != nil {
		return q, nil, err
	}
	if q.Parent, err = v.BlockIDAt(height - 1); err != nil {
		return q, nil, err
	}
	if q.BlockID, err = v.BlockIDAt(height); err != nil {
		return q, nil, err
	}
	if err := q.checkEndpoints(instance, &r); err != nil {
		return q, nil, err
	}
	raw, err := protocol.MarshalSSZ(&r)
	return q, raw, err
}

func (q ReplayRecordRequest) checkEndpoints(instance common.Hash, r *protocol.ReplayRecord) error {
	root, err := protocol.HashTreeRoot(&r.Header)
	if err != nil {
		return err
	}
	body, err := r.BodyRoot()
	if err != nil {
		return err
	}
	if r.Header.Height != q.Height || r.Header.NetworkInstanceID != instance || r.Header.ParentID != q.Parent || r.Header.BodyRoot != body || common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root))) != q.BlockID {
		return ErrInvalidBundle
	}
	return nil
}
