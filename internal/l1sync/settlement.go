package l1sync

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

type l1Point struct {
	Number uint64
	Hash   common.Hash
}

func point(h *types.Header) l1Point { return l1Point{h.Number.Uint64(), h.Hash()} }

const (
	finalizedKeyPrefix  = "final:"
	finalityProofPrefix = "proof:"
	finalityConflictKey = "finality-conflict"
)

type finalizedRecord struct {
	Range        protocol.FinalizedRange
	Registration l1Point
	BeaconSlot   uint64
}

type finalityProof struct {
	L1       l1source.Anchor
	Registry checkpoint.AccountOpening
	Metadata checkpoint.Registration
	Accepted checkpoint.AcceptedEvidence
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
	el, err := openExecution(ctx, s.primary)
	if err != nil {
		return err
	}
	defer el.Close()
	finalErr := s.pollFinality(ctx, el, anchor)
	if s.node.History().Halted() {
		return finalErr
	}
	return errors.Join(finalErr, s.pollAccepted(ctx, el, anchor))
}

func (s *Sync) pollFinality(ctx context.Context, el *ethclient.Client, anchor l1source.Anchor) error {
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
		if err := s.processEvidence(ctx, el, anchor, entry.Name()); err != nil {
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

func (s *Sync) processEvidence(ctx context.Context, el *ethclient.Client, anchor l1source.Anchor, file string) error {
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
	record, proof, err := s.verifyFinalized(ctx, el, anchor, id, registered, file)
	if err != nil {
		return fmt.Errorf("accepted record %s: %w", id, err)
	}
	if proof == nil {
		return nil
	}
	return s.retainFinalized(record, *proof)
}

func (s *Sync) verifyFinalized(ctx context.Context, el *ethclient.Client, tip l1source.Anchor, id, registered common.Hash, file string) (finalizedRecord, *finalityProof, error) {
	var result finalizedRecord
	key := checkpoint.RegistrationSlot(registered)
	var proof checkpoint.AccountOpening
	err := request(ctx, func(ctx context.Context) error {
		return el.Client().CallContext(ctx, &proof, "eth_getProof", s.route.Registry, []common.Hash{key}, rpc.BlockNumberOrHashWithHash(tip.Execution, true))
	})
	if err != nil {
		return result, nil, err
	}
	registeredOnL1, err := verifyRegistryOpening(tip.State, s.route, key, proof)
	if err != nil || !registeredOnL1 {
		return result, nil, err
	}
	reg, err := jsonfile.Read[checkpoint.Registration](filepath.Join(s.evidence, registered.Hex()+".registration.json"))
	if err != nil {
		return result, nil, err
	}
	if reg.Network != s.authority.Genesis {
		return result, nil, errors.New("registered checkpoint belongs to a different Ethereum genesis")
	}
	checkpointAnchor, err := reg.Anchor(registered, s.authority.GloasEpoch, s.authority.Preset)
	if err != nil {
		return result, nil, err
	}
	evidence, err := jsonfile.Read[checkpoint.AcceptedEvidence](filepath.Join(s.evidence, file))
	if err != nil {
		return result, nil, err
	}
	accepted, err := checkpointAnchor.VerifyAccepted(s.route.AcceptedRoute, id, evidence)
	if err != nil {
		return result, nil, err
	}
	return finalizedRecord{
		Range:        protocol.FinalizedRange{ID: id, BatchID: accepted.BatchID, RegisteredID: registered, Head: accepted.Head, Outbox: &accepted.Outbox},
		Registration: l1Point{tip.Number, tip.Execution}, BeaconSlot: reg.Slot,
	}, &finalityProof{tip, proof, reg, evidence}, nil
}

func verifyRegistryOpening(root common.Hash, r route, key common.Hash, proof checkpoint.AccountOpening) (bool, error) {
	account, err := proof.Open(root, r.Registry)
	if err != nil {
		return false, err
	}
	if account == nil || account.CodeHash != r.RegistryCodeHash {
		return false, errors.New("finalized HistoryRegistry code differs")
	}
	return account.Words[key] == word(1), nil
}

func (s *Sync) retainFinalized(r finalizedRecord, proof finalityProof) error {
	h := r.Range.Head.H
	old, known := s.finalized[h]
	conflict := known && old.Range.ID != r.Range.ID
	promote := !known || !conflict && old.BeaconSlot < r.BeaconSlot
	updates := s.db.NewBatch()
	defer updates.Close()
	var conflictEvidence []byte
	if conflict {
		evidence, err := json.Marshal([2]finalizedRecord{old, r})
		if err != nil {
			return err
		}
		conflictEvidence = evidence
		if err := updates.Put([]byte(finalityConflictKey), conflictEvidence); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(proof)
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
		return s.node.HaltSettlement(conflictEvidence)
	}
	if promote {
		s.finalized[h] = r
	}
	return nil
}

func (s *Sync) publishFinalized() error {
	return s.publish(func(v *protocol.SettlementView) {
		v.FinalizedRecords = make([]protocol.FinalizedRange, 0, len(s.finalized))
		v.Finalized, v.FinalizedID = nil, common.Hash{}
		for _, r := range s.finalized {
			v.FinalizedRecords = append(v.FinalizedRecords, r.Range)
			if v.Finalized == nil || r.Range.Head.H > v.Finalized.H {
				head := r.Range.Head
				v.Finalized, v.FinalizedID = &head, r.Range.ID
			}
		}
		// State retention and diagnostics see a stable L2 order.
		slices.SortFunc(v.FinalizedRecords, func(a, b protocol.FinalizedRange) int { return cmp.Compare(a.Head.H, b.Head.H) })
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
			if err := s.setAccepted(l1Point{}, nil, common.Hash{}); err != nil {
				return err
			}
		}
	}
	if at.Number < s.route.FromBlock {
		return s.setAccepted(at, nil, common.Hash{})
	}
	genesis := s.node.History().Records().GenesisHead()
	if err := s.route.verify(ctx, el, h, genesis); err != nil {
		return errors.Join(err, s.discardOrphanedAccepted(ctx, el))
	}
	record, id, err := s.route.accepted(ctx, el, at.Hash)
	if err != nil {
		return errors.Join(err, s.discardOrphanedAccepted(ctx, el))
	}
	end, err := atNumber(ctx, el, at.Number)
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
	canonical, err := canonicalOn(ctx, s.canonical, el)
	switch {
	case errors.Is(err, ethereum.NotFound):
		return nil // lag alone is not a conflicting canonical header
	case err != nil:
		return err
	case canonical:
		return nil
	default:
		return s.setAccepted(l1Point{}, nil, common.Hash{})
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
	base, err := atNumber(ctx, el, finalized.Number)
	if err != nil {
		return nil, err
	}
	if base.Hash() != finalized.Execution {
		return nil, fmt.Errorf("%w: canonical view does not inherit authenticated finality", l1source.ErrReferencePending)
	}
	return h, nil
}

func (s *Sync) setAccepted(at l1Point, record *checkpoint.VerifiedAccepted, id common.Hash) error {
	var h *protocol.Head
	var outbox *protocol.OutboxCheckpoint
	if record != nil {
		h, outbox = &record.Head, &record.Outbox
	}
	if err := s.publish(func(v *protocol.SettlementView) {
		v.CanonicalView, v.Accepted, v.AcceptedID, v.AcceptedOutbox = at.Hash, h, id, outbox
	}); err != nil {
		return err
	}
	s.canonical = at
	return nil
}
