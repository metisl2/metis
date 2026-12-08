package snapshot

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

// Trust belongs to the importing operator. RegisteredID is obtained
// from the trusted registry independently of the archive.
type Trust struct {
	Route                    checkpoint.AcceptedRoute
	RegisteredID, AcceptedID common.Hash
}

type Base struct {
	Header       protocol.ResultHeader
	Config       state.NativeConfig
	Members      []state.Member
	Ledger       []state.LedgerLeaf
	Sources      []l1source.History
	Registration checkpoint.Registration
	Evidence     checkpoint.AcceptedEvidence
}

type Snapshot struct {
	OutboxRequests [][]byte `json:",omitempty"`

	Base
	Body     []byte
	Accounts []execution.SnapshotAccount
	Headers  []*types.Header
}

func (s *Base) Accepted(image *genesis.Image, trust Trust) (checkpoint.VerifiedAccepted, error) {
	if trust.Route.Network != image.ConsensusProfile().Instance || s.Registration.Network != image.SourceAuthority().Genesis {
		return checkpoint.VerifiedAccepted{}, errors.New("snapshot network or settlement instance mismatch")
	}
	auth := image.SourceAuthority()
	anchor, err := s.Registration.Anchor(trust.RegisteredID, auth.GloasEpoch, auth.Preset)
	if err != nil {
		return checkpoint.VerifiedAccepted{}, err
	}
	if trust.Route.OutboxSchedule != image.FrozenExecution().OutboxSchedule {
		return checkpoint.VerifiedAccepted{}, errors.New("snapshot Outbox profile mismatch")
	}
	return anchor.VerifyAccepted(trust.Route, trust.AcceptedID, s.Evidence)
}

func (s *Base) CaptureNative(native state.BidState) {
	s.Config = native.NativeConfig
	for i := uint64(1); i <= uint64(len(native.Members)); i++ {
		s.Members = append(s.Members, native.Members[i])
	}
	s.Ledger = native.Tree.LedgerLeaves()
}

func (s *Base) NativeState(image *genesis.Image, source, root common.Hash, outbox protocol.OutboxCheckpoint) (state.BidState, error) {
	native, err := image.BidState()
	if err != nil {
		return state.BidState{}, err
	}
	native.NativeConfig = s.Config
	native.Members = make(map[uint64]state.Member, len(s.Members))
	for i, m := range s.Members {
		native.Members[uint64(i)+1] = m
	}
	if err = native.RestoreCommitments(); err != nil {
		return state.BidState{}, err
	}
	if err = image.PublishAnchor(&native, source); err != nil {
		return state.BidState{}, err
	}
	if err = native.CommitOutbox(outbox); err != nil {
		return state.BidState{}, err
	}
	if err := native.RestoreLedger(s.Ledger, state.ConsensusStateRoot(root)); err != nil {
		return state.BidState{}, err
	}
	return native, nil
}

func (s *Base) VerifyHeader(image *genesis.Image, h protocol.Head) error {
	hdr := s.Header
	root, err := protocol.HashTreeRoot(&hdr)
	if err != nil {
		return err
	}
	id := protocol.DeriveBlockID(protocol.HeaderRoot(root), protocol.BlockIDDomain(image.ConsensusProfile().BlockDomain))
	if hdr.NetworkID != image.ConsensusProfile().Instance || common.Hash(id) != h.BlockID || hdr.Height != h.H || hdr.ConsensusRoot != h.ConsensusRoot || hdr.ExecutionHash != h.ExecutionHash {
		return errors.New("snapshot result header differs from accepted anchor")
	}
	return nil
}

func (s *Snapshot) VerifyOutbox(domain common.Hash, expected protocol.OutboxCheckpoint) error {
	if len(s.Headers) == 0 || s.Headers[0] == nil || s.Headers[0].RequestsHash == nil || *s.Headers[0].RequestsHash != types.CalcRequestsHash(s.OutboxRequests) {
		return errors.New("snapshot execution requests mismatch")
	}
	box, err := protocol.OutboxFromRequests(s.OutboxRequests, domain)
	if err != nil {
		return err
	}
	if box != expected {
		return errors.New("snapshot checkpoint differs from finalized record")
	}
	return nil
}
