package protocol

import "github.com/ethereum/go-ethereum/common"

// SettlementView is the atomic output of the node's local DA/history verifier.
// The L1 observation may be ahead of local installation.
type SettlementView struct {
	OfficialDARecovery                                  *DARecovery `json:"officialDARecovery"`
	Network, Instance, Genesis, CanonicalView, SafeView common.Hash
	StrictDASafe, Accepted, Finalized                   *Head
	DAPrefix                                            []Head
	FinalizedRecords                                    []FinalizedRange
	AcceptedID, FinalizedID                             common.Hash
	AcceptedOutbox                                      *OutboxCheckpoint `json:"-"`
}

// DARecovery records the continuous prefix of fully verified official batches.
type DARecovery struct {
	SafeView common.Hash `json:"safeView"`
	Height   uint64      `json:"height"`
	Next     DABlocker   `json:"next"`
}

type DABlocker struct {
	Height      uint64       `json:"height"`
	Reason      string       `json:"reason,omitempty"`
	BatchID     *common.Hash `json:"batchID,omitempty"`
	StartHeight uint64       `json:"startHeight,omitempty"`
	EndHeight   uint64       `json:"endHeight,omitempty"`
	BlobIndex   *uint32      `json:"blobIndex,omitempty"`
}

type FinalizedRange struct {
	ID           common.Hash
	RegisteredID common.Hash `json:",omitzero"`
	Head         Head
	Outbox       *OutboxCheckpoint `json:",omitempty"`
}

// ExecutionAnchor selects a locally installed ancestor from the verified view.
func (v SettlementView) ExecutionAnchor(finalized bool) *Head {
	if !finalized && v.StrictDASafe != nil && (v.Finalized == nil || v.StrictDASafe.H > v.Finalized.H) {
		return v.StrictDASafe
	}
	return v.Finalized
}
