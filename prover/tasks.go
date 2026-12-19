// Package prover defines the pull contract between the durable witness
// provider, external workers and the local artifact verifier.
package prover

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/protocol"
)

type TaskKind uint8

const (
	SignatureLeaf TaskKind = iota + 1
	SignatureRecursive
	PublicSignatureRange
	State
	DataAvailability
	History
	SettlementAggregation
)

type TaskID = common.Hash

const MaxTaskDependencies = 1024

// ProgramRoute pins the verifier used for this task or one of its dependencies.
type ProgramRoute struct {
	ProgramID, VerifyingKeyID, FormatID common.Hash
}

type Dependency struct {
	Task  TaskID
	Route ProgramRoute
}

// Inputs fixes the semantic work. The owned statement includes every
// guest-specific input commitment. Equivalent witness locators live in Task.
type Inputs struct {
	Network, Settlement                      common.Hash
	ProtocolVersion                          protocol.ProtocolVersion
	StartHeight, EndHeight                   uint64
	ParentBlockID, LastBlockID, ParentAnchor common.Hash
	// One SSZ word. BatchID for per-Batch work and the ordered list's
	// BatchCommitment for History and SettlementAggregation.
	BatchRef, HistoryCheckpoint, Statement common.Hash
	Dependencies                           []Dependency `ssz-max:"1024"`
}

type Task struct {
	Kind    TaskKind
	Route   ProgramRoute
	Inputs  Inputs
	Objects []ObjectRef `ssz-max:"1024"`
}

type ObjectRef struct {
	Kind   uint16
	Hash   common.Hash
	Length uint64
}

var inputDomain = crypto.Keccak256Hash([]byte("METIS_PROVER_INPUT_V1"))
var taskDomain = crypto.Keccak256Hash([]byte("METIS_TASK_ID_V1"))

// ID excludes transport objects. A new approved verifying route or a changed
// child statement creates a different task. The local rules must support the
// task version. Only the applicable schedule prefix enters its statement.
func (t *Task) ID(schedule protocol.Schedule) (TaskID, error) {
	if !schedule.Rules(t.Inputs.ProtocolVersion).Signing.Known() || t.Kind < SignatureLeaf || t.Kind > SettlementAggregation || t.Inputs.StartHeight == 0 || t.Inputs.StartHeight > t.Inputs.EndHeight {
		return TaskID{}, errors.New("invalid prover task kind or range")
	}
	if slices.Contains([]common.Hash{t.Route.ProgramID, t.Route.VerifyingKeyID, t.Route.FormatID, t.Inputs.Network, t.Inputs.ParentBlockID, t.Inputs.LastBlockID, t.Inputs.Statement}, common.Hash{}) {
		return TaskID{}, errors.New("incomplete prover task identity")
	}
	if t.Kind >= State && (t.Inputs.BatchRef == (common.Hash{}) || t.Inputs.Settlement == (common.Hash{})) ||
		(t.Kind == State || t.Kind == SettlementAggregation) && t.Inputs.ParentAnchor == (common.Hash{}) ||
		(t.Kind == History || t.Kind == SettlementAggregation) && t.Inputs.HistoryCheckpoint == (common.Hash{}) {
		return TaskID{}, errors.New("incomplete batch statement")
	}
	if (t.Kind == SignatureRecursive || t.Kind == SettlementAggregation) && len(t.Inputs.Dependencies) == 0 {
		return TaskID{}, errors.New("missing child proof dependencies")
	}
	if len(t.Inputs.Dependencies) > MaxTaskDependencies {
		return TaskID{}, errors.New("too many proof dependencies")
	}
	for _, child := range t.Inputs.Dependencies {
		if child.Task == (TaskID{}) || child.Route.ProgramID == (common.Hash{}) || child.Route.VerifyingKeyID == (common.Hash{}) || child.Route.FormatID == (common.Hash{}) {
			return TaskID{}, errors.New("incomplete child proof identity")
		}
	}
	raw, err := protocol.MarshalSSZ(&t.Inputs)
	if err != nil {
		return TaskID{}, err
	}
	input := crypto.Keccak256Hash(inputDomain[:], t.Route.VerifyingKeyID[:], t.Route.FormatID[:], raw)
	return TaskID(crypto.Keccak256Hash(taskDomain[:], []byte{byte(t.Kind)}, t.Route.ProgramID[:], input[:])), nil
}

type TaskQuery struct {
	Network, Settlement common.Hash
	Kind                TaskKind
	After               uint64
	Limit               uint32
}
type TaskPage struct {
	IDs  []TaskID
	Next uint64
}

// TaskState describes local scheduling observations.
type TaskState uint8

const (
	TaskWaitingForInputs TaskState = iota + 1
	TaskPrepared
	TaskRunning
	TaskVerified
	TaskFailed
	TaskCancelled
)

type TaskStatus struct {
	State               TaskState
	Missing             []ObjectRef
	VerifiedArtifactIDs []common.Hash
}
type ArtifactDelivery struct {
	Task       TaskID
	ArtifactID common.Hash
	Artifact   protocol.ProofArtifact
}

// SettlementStatus identifies the observed L1 view and the evidence a client
// must authenticate to establish Accepted or Finalized history.
type SettlementStatus struct {
	Network, BatchCommitment, ProofConfigHash, AcceptedID common.Hash
	StartHeight, EndHeight                                uint64
	L1BlockHash                                           common.Hash
	Finalized                                             bool
	Evidence                                              []ObjectRef
}

// PullAPI exposes only durable available tasks. Implementations authenticate
// workers and bound pages and object ranges. PublishArtifact verifies the
// approved proof and task statement before making the artifact retrievable.
type PullAPI interface {
	ListPreparedTasks(context.Context, TaskQuery) (TaskPage, error)
	GetTask(context.Context, TaskID) (Task, error)
	GetObject(ctx context.Context, object ObjectRef, offset, length uint64) (io.ReadCloser, error)
	PublishArtifact(context.Context, ArtifactDelivery) error
	GetArtifact(ctx context.Context, task TaskID, artifactID common.Hash) (ArtifactDelivery, error)
	GetTaskStatus(context.Context, TaskID) (TaskStatus, error)
	// GetSettlementStatus looks up the entire range by its ordered list
	// commitment. A single Batch also uses BatchCommitment([BatchID]).
	GetSettlementStatus(ctx context.Context, target da.SettlementTarget, batchCommitment common.Hash) (SettlementStatus, error)
}

// VerifySignatureDelivery verifies the worker's delivery for a locally prepared
// public signature task. expected must be derived from local historical state.
func (t *Task) VerifySignatureDelivery(ctx context.Context, schedule protocol.Schedule, delivery *ArtifactDelivery, expected protocol.SignaturePublicValues, verifier protocol.SignatureProofVerifier) error {
	id, err := t.ID(schedule)
	if err != nil {
		return err
	}
	if delivery == nil || verifier == nil || t.Kind != PublicSignatureRange || delivery.Task != id {
		return errors.New("public signature delivery differs from requested task")
	}
	a := &delivery.Artifact
	if a.Kind != protocol.SignatureRangeProof || a.ProgramID != t.Route.ProgramID || a.VerifyingKeyID != t.Route.VerifyingKeyID || a.FormatID != t.Route.FormatID {
		return errors.New("unapproved signature artifact route")
	}
	if expected.NetworkInstanceID != t.Inputs.Network || expected.ProtocolVersion != t.Inputs.ProtocolVersion || expected.SignatureProofVersion != protocol.SignatureProofV1 ||
		expected.StartHeight != t.Inputs.StartHeight || expected.EndHeight != t.Inputs.EndHeight || expected.ParentBlockID != t.Inputs.ParentBlockID ||
		expected.LastBlockID != t.Inputs.LastBlockID || expected.ContextID() != t.Inputs.Statement || !bytes.Equal(a.PublicValues, expected.Bytes()) {
		return errors.New("signature artifact differs from local task statement")
	}
	artifactID, err := a.ID()
	if err != nil {
		return err
	}
	if delivery.ArtifactID != artifactID {
		return errors.New("signature artifact content address mismatch")
	}
	return verifier.Verify(ctx, expected, a)
}
