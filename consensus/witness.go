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
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

// ErrWitnessMemberSet indicates that the witness did not supply exactly the members used by replay.
var ErrWitnessMemberSet = errors.New("native witness member set mismatch")

// The bounded role table and the opened SMT paths authenticate the native parent.
// The EL read set comes from geth’s stateless witness.
type Witness struct {
	Parent       protocol.Head
	NativeValues [][]byte
	Proof        state.Frontier
	EL           *stateless.Witness
}

// EncodeWitness captures the same joint parent for local verification and archive replay.
func (round Round) EncodeWitness(el *stateless.Witness, next *state.BidState) ([]byte, error) {
	parent, err := round.Native.WitnessParent(next)
	if err != nil {
		return nil, err
	}
	rows, err := NativeValues(parent)
	if err != nil {
		return nil, err
	}
	proof, err := parent.SnapshotProof(next)
	if err != nil {
		return nil, err
	}
	return rlp.EncodeToBytes(&Witness{Parent: round.Head, NativeValues: rows, Proof: proof, EL: el})
}

func (w *Witness) NativeParent(image *genesis.Image) (state.BidState, error) {
	s := state.BidState{Schedule: image.Schedule}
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
	s.Tree, err = state.OpenFrontier(protocol.NetworkInstanceID(image.NetworkInstanceID()), state.ConsensusStateRoot(w.Parent.ConsensusRoot), w.Proof)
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

// Check returns an error unless the header of the opening commits to its
// requests.
func (o CandidateOpening) Check() error {
	return CheckRequests(o.Header, o.Requests)
}

// ReplaysCandidate reports whether the replay of r executes the candidate
// its height rejected: one rejected for its execution hash or its block size,
// which the node had to execute first. Such a height keeps the candidate's
// opening with its Witness.
func ReplaysCandidate(r *protocol.ReplayRecord) bool {
	if protocol.CommitResult(r.Header.Kind) != protocol.InvalidPayload {
		return false
	}

	switch r.Decision().Predicate {
	case InvalidExecutionHash, InvalidExecutionBlockSize:
		return true
	}

	return false
}

// PlansUpdate reports whether r plans another L1 source than the one its
// parent height published. The History of that source is archived with r.
func PlansUpdate(r *protocol.ReplayRecord, parent *protocol.SourcePublication) bool {
	return parent == nil || parent.AnchorRoot != r.BuildContext().PublicationPlan
}

// CheckRequests returns an error unless the RLP execution header commits to
// the ordered execution requests.
func CheckRequests(header []byte, requests [][]byte) error {
	var h types.Header
	if err := rlp.DecodeBytes(header, &h); err != nil {
		return err
	}
	if h.RequestsHash == nil || *h.RequestsHash != types.CalcRequestsHash(requests) {
		return errors.New("execution requests differ from header")
	}

	return nil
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
	return round.withWitness(encoded, headers, func(isolated Round) (Successor, error) {
		signed, err := isolated.Verify(ctx, r)
		return signed.Successor, err
	})
}

// ReplayProofWitness derives the conditional successor in an isolated state.
// Publication requires independently closing the entire signature journal.
func (round Round) ReplayProofWitness(ctx context.Context, r *protocol.ReplayRecord, encoded []byte, headers func(ethdb.Database) core.ChainContext) (WitnessResult, error) {
	return round.withWitness(encoded, headers, func(isolated Round) (Successor, error) {
		return isolated.ReplayConditional(ctx, r)
	})
}

func (round Round) withWitness(encoded []byte, headers func(ethdb.Database) core.ChainContext, execute func(Round) (Successor, error)) (WitnessResult, error) {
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
	round.Candidates = execution.ReplayFrom(func(root common.Hash) (*elstate.StateDB, error) { return elstate.New(root, db) })
	next, err := execute(round)
	if err != nil {
		return WitnessResult{}, err
	}
	expected, err := s.WitnessParent(&next.Native)
	if err != nil || !maps.Equal(s.Members, expected.Members) {
		return WitnessResult{}, ErrWitnessMemberSet
	}
	if err := s.Tree.VerifyOpenings(w.Proof); err != nil {
		return WitnessResult{}, err
	}
	result := WitnessResult{Head: next.Head}
	if c := next.Execution.Block(); c != nil {
		result.OriginStorageRoot = c.OriginStorageRoot
		result.Outbox = c.Outbox
	} else if c := next.Execution.Opening(); c != nil {
		result.Candidate, err = NewCandidateOpening(c)
		if err != nil {
			return WitnessResult{}, err
		}
	}
	return result, nil
}
