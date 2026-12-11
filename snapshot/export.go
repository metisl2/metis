package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

// Export reconstructs the finalized checkpoint from the locally retained history and execution state.
func (a Archive) Export(ctx context.Context, trust Trust, reg checkpoint.Registration, evidence checkpoint.AcceptedEvidence) (*Snapshot, error) {
	s := &Snapshot{Registration: reg, Evidence: evidence}
	accepted, err := s.Accepted(a.Image, trust)
	h := accepted.Head
	if err != nil {
		return nil, err
	}
	head, native, err := a.Replay(ctx, h.H)
	if err != nil {
		return nil, fmt.Errorf("replay snapshot history to H%d: %w", h.H, err)
	}
	h.Time = head.Time
	if h != head {
		return nil, errors.New("archive differs from finalized record")
	}
	if a.Image.FrozenExecution().OutboxDomain != (common.Hash{}) && h.E != a.Image.Execution.Number {
		s.OutboxRequests, err = a.History.ExecutionRequests(h.ExecutionHash)
		if err != nil {
			return nil, err
		}
	}
	record, err := a.History.InstalledReplay(h.H)
	if err != nil {
		return nil, err
	}
	s.Header = record.Header
	if err := s.CaptureNative(native); err != nil {
		return nil, err
	}
	if err := a.capturePublicKeys(s, h.H); err != nil {
		return nil, err
	}
	if err = a.CollectSources(&s.Base, h.H); err != nil {
		return nil, err
	}
	header := a.History.GetHeader(h.ExecutionHash, h.E)
	for range blockHashWindow {
		if header == nil {
			return nil, errors.New("missing BLOCKHASH ancestor")
		}
		s.Headers = append(s.Headers, header)
		if header.Number.Uint64() == a.Image.Execution.Number {
			break
		}
		header = a.History.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	}
	body := rawdb.ReadBody(a.Execution, h.ExecutionHash, h.E)
	if body == nil {
		return nil, errors.New("missing snapshot execution body")
	}
	s.Body, err = rlp.EncodeToBytes(body)
	if err != nil {
		return nil, err
	}
	s.Accounts, err = execution.ExportState(a.Execution, a.Trie, h.ExecutionRoot)
	return s, err
}

func (a Archive) capturePublicKeys(s *Snapshot, height uint64) error {
	keys, err := s.RegisteredKeys()
	if err != nil {
		return err
	}
	registered := make(map[protocol.Hash]bool, len(keys))
	for _, key := range keys {
		raw, err := a.History.PublicKey(key)
		if err != nil {
			return err
		}
		s.PublicKeys = append(s.PublicKeys, PublicKeyOpening{key, raw})
		registered[key.KeyID] = true
	}
	pending, err := s.PendingKeyIDs()
	if err != nil {
		return err
	}
	profile, _ := a.Image.ProfilesAt(height + 1)
	if protocol.SignaturePolicyFor(profile).Allows(protocol.MLDSA65Algorithm) {
		for id := range pending {
			if registered[id] {
				continue
			}
			key := protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: id}
			if raw, err := a.History.PublicKey(key); err == nil {
				s.PendingPublicKeys = append(s.PendingPublicKeys, PublicKeyOpening{key, raw})
			}
		}
	}
	slices.SortFunc(s.PendingPublicKeys, func(a, b PublicKeyOpening) int {
		return bytes.Compare(a.Key.KeyID[:], b.Key.KeyID[:])
	})
	return nil
}

type Archive struct {
	Image   *genesis.Image
	History interface {
		InstalledReplay(uint64) (protocol.ReplayRecord, error)
		PublicKey(protocol.KeyRecord) ([]byte, error)
		ExecutionRequests(common.Hash) ([][]byte, error)
		GetHeader(common.Hash, uint64) *types.Header
	}
	Execution      ethdb.Database
	Trie           *triedb.Database
	Replay         func(context.Context, uint64) (protocol.Head, state.BidState, error)
	CollectSources func(*Base, uint64) error
}

const blockHashWindow = 256
