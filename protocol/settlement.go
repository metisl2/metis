package protocol

import (
	"encoding/json"

	"github.com/ethereum/go-ethereum/common"
)

// BlockAnchor identifies the block fields disclosed by Settlement. BlockID
// binds the consensus header, but the tuple does not disclose consensus time.
type BlockAnchor struct {
	H, E                                                 uint64
	BlockID, ConsensusRoot, ExecutionHash, ExecutionRoot common.Hash
}

// StateAnchor is the StateAnchor tuple authenticated by Settlement.
type StateAnchor struct {
	BlockAnchor
	Outbox OutboxCheckpoint
}

func (h Head) BlockAnchor() BlockAnchor {
	return BlockAnchor{h.H, h.E, h.BlockID, h.ConsensusRoot, h.ExecutionHash, h.ExecutionRoot}
}

func (h Head) Anchor(outbox OutboxCheckpoint) StateAnchor {
	return StateAnchor{h.BlockAnchor(), outbox}
}

// SettlementFacts is the verifier input to local history matching. Only a
// locally opened DA endpoint already has consensus time.
type SettlementFacts settlement[BlockAnchor, BlockAnchor]

// ObservedBlock preserves the RPC shape without granting a remote anchor
// the semantics of an installed Head. Time is zero until locally matched.
type ObservedBlock struct {
	BlockAnchor
	Time uint64
}

func (h Head) Observation() *ObservedBlock {
	return &ObservedBlock{BlockAnchor: h.BlockAnchor(), Time: h.Time}
}

// SettlementView is the projection for a pinned history and the RPC wire.
// An Accepted observation above the local tip has no disclosed time.
type SettlementView settlement[Head, ObservedBlock]

type settlement[T Head | BlockAnchor, A ObservedBlock | BlockAnchor] struct {
	Network, Instance, Genesis, CanonicalView, SafeView common.Hash
	Safe, Finalized                                     *T
	Accepted                                            *A
	DAFinalized                                         *Head `json:"daFinalized"`
	DATracking                                          bool  `json:"-"`
	FinalizedRecords                                    []FinalizedRange
	SafeID, AcceptedID, FinalizedID                     common.Hash
	SafeOutbox, AcceptedOutbox                          *OutboxCheckpoint `json:"-"`
}

type FinalizedRange struct {
	ProofConfigHash common.Hash `json:",omitzero"`
	ID              common.Hash
	BatchCommitment common.Hash    `json:",omitzero"`
	RegisteredID    common.Hash    `json:",omitzero"`
	HistoryVersion  HistoryVersion `json:",omitzero"` // Authenticated checkpointVersions[RegisteredID].
	Head            BlockAnchor
	Outbox          *OutboxCheckpoint `json:",omitempty"`
}

// MarshalJSON preserves the public Head shape of an L1 observation.
func (r FinalizedRange) MarshalJSON() ([]byte, error) {
	type fields FinalizedRange
	return json.Marshal(struct {
		fields
		Head ObservedBlock
	}{fields(r), ObservedBlock{BlockAnchor: r.Head}})
}

// ExecutionAnchors holds only locally authenticated endpoints. DA coverage
// and an unmatched Accepted tip cannot move an Ethereum block tag.
type ExecutionAnchors struct{ Safe, Finalized *Head }

// NewExecutionAnchors applies the Safe fallback for both RPC paths.
func NewExecutionAnchors(safe, finalized *Head) ExecutionAnchors {
	if safe == nil || finalized != nil && safe.H <= finalized.H {
		safe = finalized
	}
	return ExecutionAnchors{Safe: safe, Finalized: finalized}
}

func (v SettlementView) ExecutionAnchors() ExecutionAnchors {
	return NewExecutionAnchors(v.Safe, v.Finalized)
}
