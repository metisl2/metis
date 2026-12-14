package consensus

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

// The bounded role table and the opened SMT paths authenticate the native parent.
// The EL read set comes from geth’s stateless witness.
type Witness struct {
	Parent       protocol.Head
	NativeValues [][]byte
	Proof        state.Frontier
	EL           *stateless.Witness
}

func (w *Witness) NativeParent(image *genesis.Image) (state.BidState, error) {
	var s state.BidState
	if len(w.NativeValues) == 0 || len(w.NativeValues) > 1+state.MaxFrontierLeaves {
		return s, errors.New("missing or excessive native witness values")
	}
	if err := rlp.DecodeBytes(w.NativeValues[0], &s.NativeConfig); err != nil {
		return s, err
	}
	if len(w.NativeValues) < 1+len(s.Registered) {
		return s, errors.New("missing native witness values")
	}
	s.Members = make(map[uint64]state.Member)
	var last uint64
	for j, raw := range w.NativeValues[1:] {
		var row memberRow
		if err := rlp.DecodeBytes(raw, &row); err != nil {
			return s, err
		}
		if j > 0 && row.Index <= last {
			return s, errors.New("unordered witness members")
		}
		last = row.Index
		s.Members[last] = row.Member
	}
	var err error
	s.Tree, err = state.OpenFrontier(protocol.NetworkInstanceID(image.ConsensusProfile().Instance), state.ConsensusStateRoot(w.Parent.ConsensusRoot), w.Proof)
	if err != nil {
		return s, err
	}
	s.Tree.Track()
	if err = s.RestoreCommitments(); err != nil {
		return s, err
	}
	if common.Hash(s.Tree.Root()) != w.Parent.ConsensusRoot {
		return s, errors.New("native witness root differs")
	}
	return s, nil
}

type memberRow struct {
	Index  uint64
	Member state.Member
}

func NativeValues(s state.BidState) ([][]byte, error) {
	rows := make([][]byte, 1, 1+len(s.Members))
	config, err := rlp.EncodeToBytes(s.NativeConfig)
	if err != nil {
		return nil, err
	}
	rows[0] = config
	for _, index := range slices.Sorted(maps.Keys(s.Members)) {
		v, err := rlp.EncodeToBytes(memberRow{index, s.Members[index]})
		if err != nil {
			return nil, err
		}
		rows = append(rows, v)
	}
	return rows, nil
}

// CandidateOpening proves an execution penalty without publishing a canonical block.
type CandidateOpening struct {
	Header   []byte
	Requests [][]byte
}

func NewCandidateOpening(c *execution.Candidate) (*CandidateOpening, error) {
	header, err := rlp.EncodeToBytes(c.Block.Header())
	if err != nil {
		return nil, err
	}
	return &CandidateOpening{Header: header, Requests: c.ExecutionRequests}, nil
}

// WitnessResult carries the authenticated successor and, for NORMAL, the new
// origin storage root needed for verifying the next record.
type WitnessResult struct {
	Candidate         *CandidateOpening
	Outbox            protocol.OutboxCheckpoint
	Head              protocol.Head
	OriginStorageRoot common.Hash
}

// VerifyWitness verifies the signed result using only the native opening and
// the headers, code and trie nodes carried in the execution witness.
func (round Round) VerifyWitness(ctx context.Context, r *protocol.Record, encoded []byte, headers func(ethdb.Database) core.ChainContext) (WitnessResult, error) {
	return round.withWitness(encoded, headers, func(isolated Round) (VerifiedResult, error) {
		return isolated.Verify(ctx, r, protocol.BlockIDDomain(round.Image.ConsensusProfile().BlockDomain))
	})
}

// ReplayProofWitness derives the conditional successor in an isolated state.
// Publication requires independently closing the entire signature journal.
func (round Round) ReplayProofWitness(ctx context.Context, r *protocol.ReplayRecord, encoded []byte, headers func(ethdb.Database) core.ChainContext) (WitnessResult, error) {
	return round.withWitness(encoded, headers, func(isolated Round) (VerifiedResult, error) {
		return isolated.ReplayAccepted(ctx, r, protocol.BlockIDDomain(round.Image.ConsensusProfile().BlockDomain))
	})
}

func (round Round) withWitness(encoded []byte, headers func(ethdb.Database) core.ChainContext, execute func(Round) (VerifiedResult, error)) (WitnessResult, error) {
	parent := round.Head
	var w Witness
	if err := rlp.DecodeBytes(encoded, &w); err != nil {
		return WitnessResult{}, err
	}
	if w.Parent != parent || w.EL == nil || len(w.EL.Headers) == 0 {
		return WitnessResult{}, errors.New("invalid witness parent")
	}
	hash := parent.ExecutionHash
	for i, h := range w.EL.Headers {
		if h == nil || h.MixDigest != (common.Hash{}) || h.Number == nil || uint64(i) > parent.E || !h.Number.IsUint64() || h.Number.Uint64() != parent.E-uint64(i) || h.Hash() != hash {
			return WitnessResult{}, errors.New("witness header chain mismatch")
		}
		hash = h.ParentHash
	}
	s, err := w.NativeParent(round.Image)
	if err != nil {
		return WitnessResult{}, err
	}
	disk := w.EL.MakeHashDB()
	defer func() { _ = disk.Close() }()
	trie := triedb.NewDatabase(disk, triedb.HashDefaults)
	defer func() { _ = trie.Close() }()
	db := elstate.NewDatabase(trie, elstate.NewCodeDB(disk))
	round.Native = &s
	round.PublicKey = nil // The portable record supplies its own signer-key openings.
	round.Chain = headers(disk)
	round.OpenCandidateState = func(root common.Hash) (*elstate.StateDB, error) { return elstate.New(root, db) }
	round.CollectWitness = false
	next, err := execute(round)
	if err != nil {
		return WitnessResult{}, err
	}
	expected, err := s.WitnessParent(&next.Native)
	if err != nil || !maps.Equal(s.Members, expected.Members) {
		return WitnessResult{}, errors.New("native witness member set mismatch")
	}
	if err := s.Tree.VerifyOpenings(w.Proof); err != nil {
		return WitnessResult{}, err
	}
	result := WitnessResult{Head: next.Head}
	if result.Head.E != parent.E {
		result.OriginStorageRoot = next.Candidate.OriginStorageRoot
		result.Outbox = next.Candidate.Outbox
	} else if c := next.Candidate; c != nil {
		result.Candidate, err = NewCandidateOpening(c)
		if err != nil {
			return WitnessResult{}, err
		}
	}
	return result, nil
}
