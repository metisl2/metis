package snapshot

import (
	"bytes"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

// Trust belongs to the importing operator. The ID and checkpointVersions[id]
// are authenticated at the approved Registry independently of the archive.
type Trust struct {
	Route                    checkpoint.AcceptedRoute
	RegisteredID, AcceptedID common.Hash
	HistoryVersion           protocol.HistoryVersion
}

type Source struct {
	Root    common.Hash
	History l1source.History
}

type Base struct {
	Header       protocol.ResultHeader
	Config       state.NativeConfig
	Members      []state.Member
	Ledger       []state.LedgerLeaf
	Sources      []Source
	Registration checkpoint.Registration
	Evidence     checkpoint.AcceptedEvidence
}

type PublicKeyOpening struct {
	Key       protocol.KeyRecord
	PublicKey []byte
}

type Snapshot struct {
	PublicKeys        []PublicKeyOpening
	PendingPublicKeys []PublicKeyOpening `json:",omitempty"`
	OutboxRequests    [][]byte           `json:",omitempty"`

	Base
	Body     []byte
	Accounts []execution.SnapshotAccount
	Headers  []*types.Header
}

func (s *Base) Accepted(image *genesis.Image, trust Trust) (checkpoint.VerifiedAccepted, error) {
	if trust.Route.Network != image.NetworkInstanceID() || s.Registration.Network != image.SourceAuthority().Genesis {
		return checkpoint.VerifiedAccepted{}, errors.New("snapshot network or settlement instance mismatch")
	}
	if route, ok := image.AcceptedRoute(); ok && route != trust.Route {
		return checkpoint.VerifiedAccepted{}, errors.New("unapproved snapshot settlement")
	}
	rules := checkpoint.ApprovedRules(image.SourceAuthority())
	var anchor checkpoint.Anchor
	var err error
	if registry, ok := image.RegistryRoute(); ok {
		anchor, err = registry.Anchor(s.Registration, trust.RegisteredID, trust.HistoryVersion, rules)
	} else {
		anchor, err = s.Registration.Anchor(trust.RegisteredID, trust.HistoryVersion, rules)
	}
	if err != nil {
		return checkpoint.VerifiedAccepted{}, err
	}
	if trust.Route.OutboxDomain != image.FrozenExecution().OutboxDomain {
		return checkpoint.VerifiedAccepted{}, errors.New("snapshot Outbox identity mismatch")
	}
	return anchor.VerifyAccepted(trust.Route, trust.AcceptedID, s.Evidence)
}

func (s *Base) CaptureNative(native state.BidState) error {
	s.Config = native.NativeConfig
	s.Members = nil
	members := make(map[uint64]state.Member)
	for i := uint64(0); native.HasSequencerIndex; i++ {
		m, ok, err := native.MemberAt(i)
		if err != nil || !ok {
			return errors.New("snapshot missing permanent member")
		}
		members[i] = m
		s.Members = append(s.Members, m)
		if i == native.LastSequencerIndex {
			break
		}
	}
	native.Members = members
	if err := native.AuditMembers(); err != nil {
		return err
	}
	rows, err := native.AuditLedger()
	if err != nil {
		return err
	}
	s.Ledger = rows
	return nil
}

func (s *Base) NativeState(image *genesis.Image, source, root common.Hash, outbox protocol.OutboxCheckpoint) (state.BidState, error) {
	native, err := image.BidState()
	if err != nil {
		return state.BidState{}, err
	}
	native.NativeConfig = s.Config
	if err = native.RestoreMembers(s.Members); err != nil {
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
	if err = native.AuditMembers(); err != nil {
		return state.BidState{}, err
	}
	return native.WitnessParent(nil)
}

// OpenHead binds the consensus time to the BlockID authenticated by settlement.
func (s *Base) OpenHead(image *genesis.Image, h protocol.StateAnchor) (protocol.Head, error) {
	hdr := s.Header
	if hdr.Time < hdr.ExecutionTime {
		return protocol.Head{}, errors.New("snapshot result predates execution time")
	}
	if _, err := image.Schedule.RequireVersion(hdr.ExecutionTime); err != nil {
		return protocol.Head{}, err
	}
	root, err := protocol.HashTreeRoot(&hdr)
	if err != nil {
		return protocol.Head{}, err
	}
	id := protocol.DeriveBlockID(protocol.HeaderRoot(root))
	if hdr.NetworkInstanceID != image.NetworkInstanceID() || common.Hash(id) != h.BlockID || hdr.Height != h.H || hdr.ConsensusRoot != h.ConsensusRoot || hdr.ExecutionHash != h.ExecutionHash {
		return protocol.Head{}, errors.New("snapshot result header differs from accepted anchor")
	}
	return protocol.Head{H: h.H, E: h.E, Time: hdr.Time, BlockID: h.BlockID, ConsensusRoot: h.ConsensusRoot, ExecutionHash: h.ExecutionHash, ExecutionRoot: h.ExecutionRoot}, nil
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

// RegisteredKeys derives the immutable historical key set from the ledger
// included in the authenticated snapshot. Roles and recovered signing history
// can refer to a key after its first activation.
func (s *Base) RegisteredKeys() ([]protocol.KeyRecord, error) {
	var keys []protocol.KeyRecord
	for _, leaf := range s.Ledger {
		if leaf.Namespace != state.KeyRecordNamespace {
			continue
		}
		var key protocol.KeyRecord
		if err := protocol.UnmarshalSSZ(&key, leaf.Data); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b protocol.KeyRecord) int { return bytes.Compare(a.KeyID[:], b.KeyID[:]) })
	for i := 1; i < len(keys); i++ {
		if keys[i-1].KeyID == keys[i].KeyID {
			return nil, errors.New("duplicate snapshot key record")
		}
	}
	return keys, nil
}

// PendingKeyIDs derives the network commitments that can still enter a future
// Candidate. A Hub request can be pending before its operator supplies any key.
func (s *Base) PendingKeyIDs(schedule protocol.Schedule) (map[protocol.Hash]bool, error) {
	ids := make(map[protocol.Hash]bool)
	for _, leaf := range s.Ledger {
		if leaf.Namespace != state.PendingKeyNamespace {
			continue
		}
		var item state.PendingKeyRecord
		if err := protocol.UnmarshalSSZ(&item, leaf.Data); err != nil {
			return nil, err
		}
		if item.ExpiresAtH <= 1 || s.Header.Height >= item.ExpiresAtH-1 {
			continue
		}
		request, err := schedule.DecodeHubItem(item.Request[:])
		if err != nil {
			return nil, err
		}
		ids[request.KeyID] = true
	}
	return ids, nil
}
