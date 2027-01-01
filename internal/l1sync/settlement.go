package l1sync

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

func point(h *types.Header) publication.Point {
	return publication.Point{Number: h.Number.Uint64(), Hash: h.Hash()}
}

const (
	finalizedKeyPrefix  = "final:"
	finalityProofPrefix = "proof:"
	finalityConflictKey = "finality-conflict"
)

type finalizedRecord struct {
	Range        protocol.FinalizedRange
	Registration publication.Point
	BeaconSlot   uint64
}

func (s *Sync) opening(f protocol.FinalizedRange) (*publication.NativeOpening, error) {
	raw, err := s.db.Get(finalityProofKey(f.ID, f.RegisteredID))
	if err != nil {
		return nil, err
	}
	var index publication.Index
	if err := json.Unmarshal(raw, &index); err != nil {
		return nil, err
	}
	return &publication.NativeOpening{Route: s.route.Identity, Index: index}, nil
}

func finalityProofKey(id, checkpoint common.Hash) []byte {
	return append(append([]byte(finalityProofPrefix), id[:]...), checkpoint[:]...)
}

// PollSettlement authenticates finality independently of DA and updates the
// observable Accepted record on the primary pair's current canonical chain.
func (s *Sync) PollSettlement(ctx context.Context) error {
	anchor, err := s.finalizedAnchor()
	if err != nil {
		return err
	}
	el, err := s.primary.OpenExecution(ctx)
	if err != nil {
		return err
	}
	defer el.Close()
	finalErr := s.pollFinality(ctx, anchor)
	if s.node.History().Halted() {
		return finalErr
	}
	return errors.Join(finalErr, s.pollAccepted(ctx, el, anchor))
}

func (s *Sync) pollFinality(ctx context.Context, anchor l1source.Anchor) error {
	if s.evidence == "" || anchor.Number < s.route.FromBlock {
		return s.publishFinalized()
	}
	entries, err := os.ReadDir(s.evidence)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var rejected error
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if err := s.processEvidence(anchor, entry.Name()); err != nil {
			if s.node.History().Halted() || ctx.Err() != nil {
				return err
			}
			if rejected == nil {
				rejected = err
			}
		}
	}
	return errors.Join(rejected, s.publishFinalized())
}

func (s *Sync) processEvidence(anchor l1source.Anchor, file string) error {
	pieces := strings.Split(file, ".")
	if len(pieces) != 4 || pieces[2] != "evidence" || pieces[3] != "json" {
		return nil
	}
	var id, registered common.Hash
	if err := id.UnmarshalText([]byte(pieces[0])); err != nil {
		return fmt.Errorf("invalid Accepted evidence filename %q: %w", file, err)
	}
	if err := registered.UnmarshalText([]byte(pieces[1])); err != nil {
		return fmt.Errorf("invalid checkpoint evidence filename %q: %w", file, err)
	}
	if known, err := s.db.Has(finalityProofKey(id, registered)); err != nil || known {
		return err
	}
	index, err := publication.ReadNativeOpening(s.evidence, id, registered)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	final, accepted, err := index.VerifyTarget(s.authority, s.route)
	if err != nil {
		return fmt.Errorf("accepted record %s: %w", id, err)
	}
	// Do not advance beyond the node's independently authenticated L1 view.
	if final.Number > anchor.Number {
		return nil
	}
	record := finalizedRecord{
		Range:        protocol.FinalizedRange{ID: id, ProofConfigHash: accepted.ProofConfigHash, BatchCommitment: accepted.BatchCommitment, RegisteredID: registered, HistoryVersion: index.Registration.HistoryVersion, Head: accepted.BlockAnchor, Outbox: &accepted.Outbox},
		Registration: publication.Point{Number: final.Number, Hash: final.Execution}, BeaconSlot: index.Registration.Slot,
	}
	return s.retainFinalized(anchor, record, final, index)
}

func (s *Sync) retainFinalized(anchor l1source.Anchor, r finalizedRecord, final l1source.Anchor, index publication.Index) error {
	h := r.Range.Head.H
	old, known := s.finalized[h]
	l1Conflict := final.Number == anchor.Number && final.Execution != anchor.Execution
	conflict := l1Conflict || known && old.Range.ID != r.Range.ID
	promote := !conflict && (!known || old.BeaconSlot < r.BeaconSlot)
	updates := s.db.NewBatch()
	defer updates.Close()
	var conflictEvidence []byte
	if conflict {
		var evidence []byte
		var err error
		if l1Conflict {
			evidence, err = json.Marshal(struct {
				Node, Registry l1source.Anchor
				Record         finalizedRecord
			}{anchor, final, r})
		} else {
			evidence, err = json.Marshal([2]finalizedRecord{old, r})
		}
		if err != nil {
			return err
		}
		conflictEvidence = evidence
		if err := updates.Put([]byte(finalityConflictKey), conflictEvidence); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(index)
	if err != nil {
		return err
	}
	if err := updates.Put(finalityProofKey(r.Range.ID, r.Range.RegisteredID), raw); err != nil {
		return err
	}
	if promote {
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if err := updates.Put(binary.BigEndian.AppendUint64([]byte(finalizedKeyPrefix), h), raw); err != nil {
			return err
		}
	}
	if err := updates.Write(); err != nil {
		return err
	}
	if err := s.db.SyncKeyValue(); err != nil {
		return err
	}
	if conflict {
		return errors.Join(l1source.ErrFinalityConflict, s.node.HaltSettlement(conflictEvidence))
	}
	if promote {
		s.indexFinalized(r)
	}
	return nil
}

// A newer registration for an existing height also changes the observation.
func (s *Sync) indexFinalized(record finalizedRecord) {
	s.finalized[record.Range.Head.H] = record
	s.ordered = nil
}

func (s *Sync) publishFinalized() error {
	// Order the heights before taking the publication lock. Unchanged polls
	// still publish so the node can retry failed matches and recheck history.
	if s.ordered == nil {
		heights := make([]uint64, 0, len(s.finalized))
		for h := range s.finalized {
			heights = append(heights, h)
		}
		slices.Sort(heights)
		s.ordered = make([]protocol.FinalizedRange, len(heights))
		for i, h := range heights {
			s.ordered[i] = s.finalized[h].Range
		}
	}
	return s.publish(func(v *protocol.SettlementFacts) {
		v.FinalizedRecords = s.ordered
		v.Finalized, v.FinalizedID = nil, common.Hash{}
		if len(s.ordered) != 0 {
			tip := &s.ordered[len(s.ordered)-1]
			v.Finalized, v.FinalizedID = &tip.Head, tip.ID
		}
	})
}

func (s *Sync) pollAccepted(ctx context.Context, el *ethclient.Client, finalized l1source.Anchor) error {
	if err := s.discardOrphanedAccepted(ctx, el); err != nil {
		return err
	}
	h, err := s.canonicalHead(ctx, el, finalized)
	if err != nil {
		return err
	}
	at := point(h)
	if at == s.canonical {
		return nil
	}
	if !zeroPoint(s.canonical) {
		reuse, err := continuesView(ctx, s.canonical, at, el)
		if err != nil {
			return err
		}
		if !reuse {
			if err := s.setAccepted(publication.Point{}, nil, common.Hash{}); err != nil {
				return err
			}
		}
	}
	if at.Number < s.route.FromBlock {
		return s.setAccepted(at, nil, common.Hash{})
	}
	genesisAnchor := s.node.History().Records().GenesisHead().BlockAnchor()
	if err := s.route.Verify(ctx, el, h, genesisAnchor); err != nil {
		return errors.Join(err, s.discardOrphanedAccepted(ctx, el))
	}
	record, id, err := s.route.Latest(ctx, el, at.Hash)
	if err != nil {
		return errors.Join(err, s.discardOrphanedAccepted(ctx, el))
	}
	end, err := l1source.ExecutionHeader(ctx, el, at.Number)
	if err != nil {
		return err
	}
	if end.Hash() != at.Hash {
		return errors.Join(l1source.ErrReferencePending, s.discardOrphanedAccepted(ctx, el))
	}
	if record.H == 0 {
		return s.setAccepted(at, nil, common.Hash{})
	}
	return s.setAccepted(at, &record, id)
}

func (s *Sync) discardOrphanedAccepted(ctx context.Context, el *ethclient.Client) error {
	if zeroPoint(s.canonical) {
		return nil
	}
	canonical, err := publication.CanonicalOn(ctx, s.canonical, el)
	switch {
	case errors.Is(err, ethereum.NotFound):
		return nil // lag alone is not a conflicting canonical header
	case err != nil:
		return err
	case canonical:
		return nil
	default:
		return s.setAccepted(publication.Point{}, nil, common.Hash{})
	}
}

func (s *Sync) canonicalHead(ctx context.Context, el *ethclient.Client, finalized l1source.Anchor) (*types.Header, error) {
	h, err := s.primary.SettlementHead(ctx, el, s.authority, false)
	if err != nil {
		return nil, err
	}
	if h.Number.Uint64() < finalized.Number {
		return nil, l1source.ErrReferencePending
	}
	base, err := l1source.ExecutionHeader(ctx, el, finalized.Number)
	if err != nil {
		return nil, err
	}
	if base.Hash() != finalized.Execution {
		return nil, fmt.Errorf("%w: canonical view does not inherit authenticated finality", l1source.ErrReferencePending)
	}
	return h, nil
}

func (s *Sync) setAccepted(at publication.Point, record *checkpoint.VerifiedAccepted, id common.Hash) error {
	var h *protocol.BlockAnchor
	var outbox *protocol.OutboxCheckpoint
	if record != nil {
		h, outbox = &record.BlockAnchor, &record.Outbox
	}
	if err := s.publish(func(v *protocol.SettlementFacts) {
		v.CanonicalView, v.Accepted, v.AcceptedID, v.AcceptedOutbox = at.Hash, h, id, outbox
	}); err != nil {
		return err
	}
	s.canonical = at
	return nil
}
