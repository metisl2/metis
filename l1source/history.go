package l1source

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

// History authenticates the new finalized endpoint and connects it to a known
// parent. Both lists exclude the endpoints and descend from newest to oldest.
type History struct {
	Evidence  Evidence
	Beacon    []BeaconHeader
	Execution []*types.Header
}

var (
	ErrFinalityConflict = errors.New("conflicting authenticated finalized history")
	ErrNotSuccessor     = errors.New("UPDATE must advance the finalized anchor")
)

// Successor verifies an UPDATE against an already authenticated parent.
// After endpoint authentication, return the child even if the ancestry fails so
// callers can independently detect a contradiction with another known endpoint.
func (h *History) Successor(a Authority, parent Anchor) (Anchor, error) {
	child, err := Authenticate(a, h.Evidence)
	if err != nil {
		return Anchor{}, err
	}
	return child, h.checkSuccessor(parent, child)
}

func (h *History) checkSuccessor(parent, child Anchor) error {
	order, err := child.CompareFinalized(parent)
	if err != nil {
		return err
	}
	if order > 0 && child.Number == parent.Number {
		if len(h.Execution) > 0 {
			return errors.New("redundant execution ancestry")
		}
		if err := h.verifyBeaconParent(parent); err != nil {
			return err
		}
		return ErrNotSuccessor
	}
	if order <= 0 {
		return ErrNotSuccessor
	}
	if err = h.verifyAncestry(parent, child); err != nil {
		return err
	}
	return nil
}

// CompareFinalized orders authenticated Beacon endpoints. Gloas can advance
// the finalized Beacon slot while retaining an earlier execution block.
func (child Anchor) CompareFinalized(parent Anchor) (int, error) {
	order := cmp.Compare(child.BeaconSlot, parent.BeaconSlot)
	executionOrder := cmp.Compare(child.Number, parent.Number)
	if executionOrder != 0 && executionOrder != order {
		return 0, ErrFinalityConflict
	}
	if executionOrder == 0 && child.Execution != parent.Execution {
		return 0, ErrFinalityConflict
	}
	if order == 0 && child.Finality != parent.Finality {
		return 0, ErrFinalityConflict
	}
	return order, nil
}

func (h *History) verifyAncestry(parent, child Anchor) error {
	if uint64(len(h.Execution)) != child.Number-parent.Number-1 {
		return errors.New("incomplete execution ancestry")
	}
	hash := h.Evidence.Header.ParentHash
	for i, header := range h.Execution {
		if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != child.Number-uint64(i)-1 || header.Hash() != hash {
			return errors.New("invalid execution ancestor")
		}
		hash = header.ParentHash
	}
	if hash != parent.Execution {
		return ErrFinalityConflict
	}
	return h.verifyBeaconParent(parent)
}

func (h *History) verifyBeaconParent(parent Anchor) error {
	b := h.Evidence.Light.Data.Finalized.Beacon
	for _, ancestor := range h.Beacon {
		if ancestor.Hash() != b.ParentRoot || ancestor.Slot >= b.Slot {
			return errors.New("invalid Beacon ancestor")
		}
		if ancestor.Slot <= parent.BeaconSlot {
			if ancestor.Hash() != parent.Finality {
				return ErrFinalityConflict
			}
			return errors.New("redundant Beacon parent in ancestry")
		}
		b = ancestor
	}
	if b.ParentRoot != parent.Finality {
		if b.Slot-parent.BeaconSlot == 1 {
			return ErrFinalityConflict
		}
		return errors.New("incomplete Beacon ancestry")
	}
	return nil
}

func (r Reference) beacon(ctx context.Context, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, referenceRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.BeaconURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req) // #nosec G704 -- configured Beacon endpoint.
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("beacon %s: %w", path, rpc.HTTPError{StatusCode: resp.StatusCode, Status: resp.Status})
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Blobs returns the Beacon node's untrusted Blob bytes in block order.
func (r Reference) Blobs(ctx context.Context, slot uint64) ([]hexutil.Bytes, error) {
	var response struct{ Data []hexutil.Bytes }
	err := r.beacon(ctx, "/eth/v1/beacon/blobs/"+strconv.FormatUint(slot, 10), &response)
	return response.Data, err
}

func (r Reference) finalityEvidence(ctx context.Context, a Authority, el *ethclient.Client) (*History, error) {
	const light = "/eth/v1/beacon/light_client/"
	h := new(History)
	e := &h.Evidence
	if err := r.beacon(ctx, light+"bootstrap/"+a.LightClient.Checkpoint.Hex(), &e.Bootstrap); err != nil {
		return nil, err
	}
	if err := r.beacon(ctx, light+"finality_update", &e.Light); err != nil {
		return nil, err
	}
	// A sub-threshold response has no usable fact to collect.
	if aggregate := e.Light.Data.Aggregate; aggregate != nil {
		if len(aggregate.Signers)*8 != a.Preset.committeeSize() {
			return nil, errors.New("wrong sync committee bitvector length")
		}
		if !aggregate.quorum(a.Preset) {
			return nil, nil
		}
	}
	for p := a.Preset.period(e.Bootstrap.Data.Header.Beacon.Slot); p < a.Preset.period(e.Light.Data.SignatureSlot); p++ {
		var updates []json.RawMessage
		if err := r.beacon(ctx, fmt.Sprintf("%supdates?start_period=%d&count=1", light, p), &updates); err != nil {
			return nil, err
		}
		if len(updates) != 1 {
			return nil, errors.New("missing committee update")
		}
		e.Updates = append(e.Updates, updates[0])
	}
	payload, err := e.Light.Data.Finalized.executionProof(e.Light.Version)
	if err != nil {
		return nil, err
	}
	if e.Header, err = referenceHeader(ctx, el, payload.BlockHash()); err != nil {
		return nil, err
	}
	if e.ExecutionGenesis, err = referenceHeaderAt(ctx, el, 0); err != nil {
		return nil, err
	}
	return h, nil
}

// FinalizedExecution authenticates the execution endpoint used for a fixed-state
// read without walking the intervening execution headers.
func (r Reference) FinalizedExecution(ctx context.Context, a Authority) (Anchor, error) {
	_, anchor, err := r.FinalizedEvidence(ctx, a)
	return anchor, err
}

// FinalizedEvidence authenticates a finalized endpoint without fetching ancestry.
func (r Reference) FinalizedEvidence(ctx context.Context, a Authority) (*History, Anchor, error) {
	el, err := r.execution(ctx)
	if err != nil {
		return nil, Anchor{}, err
	}
	defer el.Close()
	h, err := r.finalityEvidence(ctx, a, el)
	if err != nil {
		return nil, Anchor{}, err
	}
	if h == nil {
		return nil, Anchor{}, ErrReferencePending
	}
	child, err := Authenticate(a, h.Evidence)
	if err != nil {
		return nil, Anchor{}, err
	}
	return h, child, nil
}

// Collect authenticates the observed endpoint and, when it advances, its
// ancestry. Conflicts retain their evidence. A stale observation contains only
// its finalized endpoint, which the caller can compare to its archived history.
func (r Reference) Collect(ctx context.Context, a Authority, parent Anchor) (*History, Anchor, error) {
	h, child, err := r.FinalizedEvidence(ctx, a)
	if errors.Is(err, ErrReferencePending) {
		return nil, Anchor{}, nil
	}
	if err != nil {
		return h, child, err
	}
	return r.connectHistory(ctx, parent, child, h, 0)
}

// ConnectHistory builds an exact interval from an already authenticated endpoint.
// The limit bounds the serialized proof while fetching ancestors.
func (r Reference) ConnectHistory(ctx context.Context, parent, child Anchor, evidence Evidence, limit int) (*History, error) {
	h, _, err := r.connectHistory(ctx, parent, child, &History{Evidence: evidence}, limit)
	return h, err
}

func (r Reference) connectHistory(ctx context.Context, parent, child Anchor, h *History, limit int) (*History, Anchor, error) {
	order, err := child.CompareFinalized(parent)
	if err != nil {
		return h, child, err
	}
	if order <= 0 {
		return h, child, nil
	}
	var size int
	if limit > 0 {
		raw, err := json.Marshal(h)
		if err != nil {
			return h, child, err
		}
		// Account for separators and the replacement of null arrays.
		size = len(raw)
		if size > limit {
			return h, child, ErrHistoryTooLarge
		}
	}
	if child.Number > parent.Number {
		el, err := r.execution(ctx)
		if err != nil {
			return h, child, err
		}
		defer el.Close()
		if err = h.collectExecutionParents(ctx, el, parent, limit, &size); err != nil {
			return h, child, err
		}
	}
	return h, child, r.collectBeaconParents(ctx, h, parent, limit, &size)
}

func (r Reference) collectBeaconParents(ctx context.Context, h *History, parent Anchor, limit int, size *int) error {
	b := h.Evidence.Light.Data.Finalized.Beacon
	for b.ParentRoot != parent.Finality {
		if b.Slot-parent.BeaconSlot == 1 {
			return ErrFinalityConflict
		}
		var response struct {
			Data struct {
				Header struct{ Message BeaconHeader }
			}
		}
		if err := r.beacon(ctx, "/eth/v1/beacon/headers/"+b.ParentRoot.Hex(), &response); err != nil {
			return err
		}
		prev := response.Data.Header.Message
		if prev.Hash() != b.ParentRoot || prev.Slot >= b.Slot {
			return errors.New("invalid Beacon ancestor response")
		}
		if limit > 0 {
			data, err := json.Marshal(prev)
			if err != nil {
				return err
			}
			*size += len(data) + 1
			if *size > limit {
				return ErrHistoryTooLarge
			}
		}
		h.Beacon = append(h.Beacon, prev)
		if prev.Slot <= parent.BeaconSlot {
			return ErrFinalityConflict
		}
		b = prev
	}
	return nil
}

// FinalizedSlot identifies the tip of an authenticated History interval.
func (h *History) FinalizedSlot() uint64 {
	return h.Evidence.Light.Data.Finalized.Beacon.Slot
}

func (h *History) endpoint() Anchor {
	tip, el := h.Evidence.Light.Data.Finalized.Beacon, h.Evidence.Header
	return Anchor{BeaconSlot: tip.Slot, Finality: tip.Hash(), Number: el.Number.Uint64(), Execution: el.Hash()}
}

// CheckEndpoint compares a newly authenticated endpoint above this interval's
// starting slot with the already verified interval. Even an incomplete incoming
// witness cannot undo a contradiction established by the two signed endpoints.
func (h *History) CheckEndpoint(child Anchor) (int, error) {
	order, err := child.CompareFinalized(h.endpoint())
	if err == nil && order < 0 && !h.Contains(child) {
		return 0, ErrFinalityConflict
	}
	return order, err
}

// CompareInterval compares two verified intervals from the same published parent.
func (h *History) CompareInterval(other *History) (int, error) {
	order, err := other.CheckEndpoint(h.endpoint())
	if err != nil || order <= 0 {
		return order, err
	}
	if !h.Contains(other.endpoint()) {
		return 0, ErrFinalityConflict
	}
	return order, nil
}

// CheckCoveredEndpoint requires the parent used to verify this interval.
// The oldest child links directly to it, even across skipped slots.
func (h *History) CheckCoveredEndpoint(parent, child Anchor) (bool, error) {
	if child.BeaconSlot < parent.BeaconSlot || child.BeaconSlot > h.endpoint().BeaconSlot {
		return false, nil
	}
	if child.BeaconSlot == parent.BeaconSlot {
		_, err := child.CompareFinalized(parent)
		return true, err
	}
	if !h.Contains(child) {
		return true, ErrFinalityConflict
	}
	return true, nil
}

// Contains checks whether an already authenticated interval includes a previously
// authenticated endpoint above its starting parent, including an equal tip.
func (h *History) Contains(anchor Anchor) bool {
	hash := h.Evidence.Header.Hash()
	if anchor.Number > h.Evidence.Header.Number.Uint64() {
		return false
	}
	distance := h.Evidence.Header.Number.Uint64() - anchor.Number
	if distance > 0 {
		if distance-1 > uint64(len(h.Execution)) {
			return false
		}
		// A later Beacon slot may still select the interval's starting EL parent.
		if distance == 1 {
			hash = h.Evidence.Header.ParentHash
		} else {
			hash = h.Execution[distance-2].ParentHash
		}
	}
	if hash != anchor.Execution {
		return false
	}
	b := h.Evidence.Light.Data.Finalized.Beacon
	if b.Slot == anchor.BeaconSlot {
		return b.Hash() == anchor.Finality
	}
	for _, b := range h.Beacon {
		if b.Slot == anchor.BeaconSlot {
			return b.Hash() == anchor.Finality
		}
	}
	return false
}

func (h *History) collectExecutionParents(ctx context.Context, el *ethclient.Client, parent Anchor, limit int, size *int) error {
	header := h.Evidence.Header
	for header.Number.Uint64()-parent.Number > 1 {
		next, err := referenceHeader(ctx, el, header.ParentHash)
		if err != nil {
			return err
		}
		if next.Hash() != header.ParentHash || next.Number.Uint64() != header.Number.Uint64()-1 {
			return errors.New("invalid execution ancestor response")
		}
		if limit > 0 {
			data, err := json.Marshal(next)
			if err != nil {
				return err
			}
			*size += len(data) + 1
			if *size > limit {
				return ErrHistoryTooLarge
			}
		}
		h.Execution = append(h.Execution, next)
		header = next
	}
	if header.ParentHash != parent.Execution {
		return ErrFinalityConflict
	}
	return nil
}
