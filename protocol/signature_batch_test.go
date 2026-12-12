package protocol

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

func TestSignaturePublicValues(t *testing.T) {
	const fixture = "../spec/testvectors/da/signature-public-values.json"
	raw, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Values    SignaturePublicValues `json:"values"`
		Journal   hexutil.Bytes         `json:"journal"`
		ContextID common.Hash           `json:"contextID"`
	}
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open("../spec/testvectors/requests/TestMaximumRecoveryRecords.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	})
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
	})
	var history struct {
		Steps []struct{ Record hexutil.Bytes }
	}
	if err := json.NewDecoder(z).Decode(&history); err != nil {
		t.Fatal(err)
	}
	var domain BlockIDDomain
	copy(domain[:], "METIS_BLOCK_ID")
	if len(history.Steps) == 0 {
		t.Fatal("signature vector lacks signed history")
	}
	replays := make([]ReplayRecord, len(history.Steps))
	for i, step := range history.Steps {
		record, err := DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
		}
		replays[i], err = record.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
	}
	first, last := replays[0], replays[len(replays)-1]
	lastRoot, err := HashTreeRoot(&last.Header)
	if err != nil {
		t.Fatal(err)
	}
	derived := SignaturePublicValues{
		NetworkInstanceID: first.Open.Instance, SourceProfileID: first.Open.ProtocolProfile,
		SignatureProfileID: vector.Values.SignatureProfileID, StartHeight: first.Header.Height, EndHeight: last.Header.Height,
		ParentBlockID: first.Header.ParentID, LastBlockID: common.Hash(DeriveBlockID(HeaderRoot(lastRoot), domain)),
	}
	auth := InitialAuthListCommitment(derived.NetworkInstanceID, derived.SourceProfileID, derived.StartHeight, derived.EndHeight, derived.ParentBlockID)
	for i := range replays {
		auth, err = replays[i].AppendAuthHeight(auth, domain)
		if err != nil {
			t.Fatal(err)
		}
	}
	derived.AuthListCommitment = auth
	if os.Getenv("METIS_EXPORT_SIGNATURE_VECTOR") == "1" {
		vector.Values, vector.Journal, vector.ContextID = derived, derived.Bytes(), derived.ContextID()
		writeSignatureVector(t, fixture, vector)
		refreshSignatureArtifactVector(t, derived)
	}
	values, err := ParseSignaturePublicValues(vector.Journal)
	if err != nil || values != vector.Values || values != derived || !bytes.Equal(values.Bytes(), vector.Journal) || values.ContextID() != vector.ContextID {
		t.Fatalf("signature journal mismatch: %v", err)
	}
	for _, invalid := range [][]byte{
		vector.Journal[:len(vector.Journal)-1],
		append(bytes.Clone(vector.Journal), 0),
		append(make([]byte, common.HashLength), vector.Journal[common.HashLength:]...),
	} {
		if _, err := ParseSignaturePublicValues(invalid); err == nil {
			t.Fatal("accepted malformed signature journal")
		}
	}
	badRange := values
	badRange.StartHeight = badRange.EndHeight + 1
	if _, err := ParseSignaturePublicValues(badRange.Bytes()); err == nil {
		t.Fatal("accepted reversed signature range")
	}
}

func refreshSignatureArtifactVector(t *testing.T, values SignaturePublicValues) {
	t.Helper()
	const fixture = "../spec/testvectors/da/proof-artifact.json"
	raw, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		ArtifactID  common.Hash   `json:"artifactID"`
		Description string        `json:"description"`
		SSZ         hexutil.Bytes `json:"ssz"`
	}
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	var artifact ProofArtifact
	if err := UnmarshalSSZ(&artifact, vector.SSZ); err != nil {
		t.Fatal(err)
	}
	artifact.PublicValues = values.Bytes()
	vector.ArtifactID, err = artifact.ID()
	if err != nil {
		t.Fatal(err)
	}
	vector.SSZ, err = MarshalSSZ(&artifact)
	if err != nil {
		t.Fatal(err)
	}
	writeSignatureVector(t, fixture, vector)
}

func writeSignatureVector[T any](t *testing.T, path string, vector T) {
	t.Helper()
	raw, err := json.MarshalIndent(vector, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestSignatureSidecarEncoding(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/da/signature-sidecar.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct{ SSZ hexutil.Bytes }
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	var sidecar SignatureSidecar
	if err := UnmarshalSSZ(&sidecar, fixture.SSZ); err != nil {
		t.Fatal(err)
	}
	if len(sidecar.Signatures) != 2 || !bytes.Equal(sidecar.Signatures[1], []byte{0xbb, 0xcc}) || len(sidecar.KeyRevealWitnesses) != 1 || sidecar.KeyRevealWitnesses[0].Reveal.Sequence != 7 || !bytes.Equal(sidecar.KeyRevealWitnesses[0].Proof, []byte{3}) {
		t.Fatal("decoded different sidecar")
	}
	encoded, err := MarshalSSZ(&sidecar)
	if err != nil || !bytes.Equal(encoded, fixture.SSZ) {
		t.Fatal("sidecar round trip", err)
	}
}
