package prover

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

var v1Schedule, _ = protocol.NewSchedule(protocol.ProtocolV1, 0, nil)

func TestTaskIdentity(t *testing.T) {
	f, err := jsonfile.Read[struct {
		Inputs                      hexutil.Bytes
		Kind                        TaskKind
		Program, VK, Format, TaskID common.Hash
	}]("../spec/testvectors/da/prover-task.json")
	if err != nil {
		t.Fatal(err)
	}
	task := Task{Kind: f.Kind, Route: ProgramRoute{f.Program, f.VK, f.Format}}
	if err := protocol.UnmarshalSSZ(&task.Inputs, f.Inputs); err != nil {
		t.Fatal(err)
	}
	id, err := task.ID(v1Schedule)
	if err != nil || id != TaskID(f.TaskID) {
		t.Fatal("task identity", id, err)
	}
	task.Objects = []ObjectRef{{Kind: 1, Hash: common.Hash{9}, Length: 103}}
	if next, err := task.ID(v1Schedule); err != nil || next != id {
		t.Fatal("transport changed semantic identity", err)
	}
	for _, tc := range []struct {
		name   string
		change func(*Task)
	}{
		{"child task", func(t *Task) { t.Inputs.Dependencies[0].Task[0] ^= 1 }},
		{"child program", func(t *Task) { t.Inputs.Dependencies[0].Route.ProgramID[0] ^= 1 }},
		{"child VK", func(t *Task) { t.Inputs.Dependencies[0].Route.VerifyingKeyID[0] ^= 1 }},
		{"child format", func(t *Task) { t.Inputs.Dependencies[0].Route.FormatID[0] ^= 1 }},
		{"range", func(t *Task) { t.Inputs.EndHeight++ }},
		{"checkpoint", func(t *Task) { t.Inputs.HistoryCheckpoint[0] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := task
			changed.Inputs.Dependencies = slices.Clone(task.Inputs.Dependencies)
			tc.change(&changed)
			if next, err := changed.ID(v1Schedule); err != nil || next == id {
				t.Fatal("semantic change did not produce a distinct task", err)
			}
		})
	}
}

type deliveryVerifier struct {
	calls  int
	result error
}

func (v *deliveryVerifier) Verify(context.Context, protocol.SignaturePublicValues, *protocol.ProofArtifact) error {
	v.calls++
	return v.result
}

var errProofRejected = errors.New("proof rejected by local verifier")

func TestSignatureDelivery(t *testing.T) {
	vector, err := jsonfile.Read[struct {
		ArtifactID common.Hash
		SSZ        hexutil.Bytes
	}]("../spec/testvectors/da/proof-artifact.json")
	if err != nil {
		t.Fatal(err)
	}
	var a protocol.ProofArtifact
	if err := protocol.UnmarshalSSZ(&a, vector.SSZ); err != nil {
		t.Fatal(err)
	}
	j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil {
		t.Fatal(err)
	}
	task := Task{Kind: PublicSignatureRange, Route: ProgramRoute{a.ProgramID, a.VerifyingKeyID, a.FormatID}, Inputs: Inputs{Network: j.NetworkInstanceID, ProtocolVersion: j.ProtocolVersion, StartHeight: j.StartHeight, EndHeight: j.EndHeight, ParentBlockID: j.ParentBlockID, LastBlockID: j.LastBlockID, Statement: j.ContextID()}}
	id, err := task.ID(v1Schedule)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*ArtifactDelivery)
		invoke bool
	}{
		{"exact statement", func(*ArtifactDelivery) {}, true},
		{"task", func(d *ArtifactDelivery) { d.Task[0] ^= 1 }, false},
		{"route", func(d *ArtifactDelivery) { d.Artifact.ProgramID[0] ^= 1 }, false},
		{"journal", func(d *ArtifactDelivery) { d.Artifact.PublicValues = nil }, false},
		{"artifact", func(d *ArtifactDelivery) { d.ArtifactID[0] ^= 1 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := ArtifactDelivery{Task: id, ArtifactID: vector.ArtifactID, Artifact: a}
			tc.mutate(&d)
			v := &deliveryVerifier{result: errProofRejected}
			err := task.VerifySignatureDelivery(t.Context(), v1Schedule, &d, j, v)
			if err == nil || errors.Is(err, errProofRejected) != tc.invoke || (v.calls == 1) != tc.invoke {
				t.Fatal(err, v.calls)
			}
		})
	}
	// Two independently accepted proof encodings can fulfil this same task.
	v := &deliveryVerifier{}
	first := ArtifactDelivery{Task: id, ArtifactID: vector.ArtifactID, Artifact: a}
	if err := task.VerifySignatureDelivery(t.Context(), v1Schedule, &first, j, v); err != nil {
		t.Fatal(err)
	}
	replacement := first
	replacement.Artifact.Proof = bytes.Clone(a.Proof)
	replacement.Artifact.Proof[0] ^= 1
	replacement.ArtifactID, err = replacement.Artifact.ID()
	if err != nil || replacement.ArtifactID == first.ArtifactID {
		t.Fatal("replacement artifact identity", err)
	}
	if err := task.VerifySignatureDelivery(t.Context(), v1Schedule, &replacement, j, v); err != nil || v.calls != 2 {
		t.Fatal("replacement must pass the verifier again", err, v.calls)
	}

}
