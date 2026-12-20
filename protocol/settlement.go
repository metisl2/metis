package protocol

import "github.com/ethereum/go-ethereum/common"

// SettlementView is the atomic output of the node's settlement verifier.
type SettlementView struct {
	Network, Instance, Genesis, CanonicalView, SafeView common.Hash
	Safe, Accepted, Finalized                           *Head
	DAFinalized                                         *Head `json:"daFinalized"`
	DATracking                                          bool  `json:"-"`
	FinalizedRecords                                    []FinalizedRange
	SafeID, AcceptedID, FinalizedID                     common.Hash
	SafeOutbox, AcceptedOutbox                          *OutboxCheckpoint `json:"-"`
}

type FinalizedRange struct {
	ID              common.Hash
	BatchCommitment common.Hash    `json:",omitzero"`
	RegisteredID    common.Hash    `json:",omitzero"`
	HistoryVersion  HistoryVersion `json:",omitzero"` // Authenticated checkpointVersions[RegisteredID].
	Head            Head
	Outbox          *OutboxCheckpoint `json:",omitempty"`
}

// ExecutionAnchor selects a locally installed ancestor from the verified view.
func (v SettlementView) ExecutionAnchor(finalized bool) *Head {
	if !finalized && v.Safe != nil && (v.Finalized == nil || v.Safe.H > v.Finalized.H) {
		return v.Safe
	}
	return v.Finalized
}
