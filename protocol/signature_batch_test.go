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
	raw, err := os.ReadFile("../spec/testvectors/da/signature-public-values.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Values    SignaturePublicValues
		Journal   hexutil.Bytes
		ContextID common.Hash
	}
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	values, err := ParseSignaturePublicValues(vector.Journal)
	if err != nil || values != vector.Values || !bytes.Equal(values.Bytes(), vector.Journal) || values.ContextID() != vector.ContextID {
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
	auth := InitialAuthListCommitment(values.NetworkInstanceID, values.SourceProfileID, values.StartHeight, values.EndHeight, values.ParentBlockID)
	for _, step := range history.Steps {
		record, err := DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := record.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		auth, err = replay.AppendAuthHeight(auth, domain)
		if err != nil {
			t.Fatal(err)
		}
	}
	if auth != values.AuthListCommitment {
		t.Fatalf("signature list commitment: got %s, want %s", auth, values.AuthListCommitment)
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
	if len(sidecar.Signatures) != 3 || !bytes.Equal(sidecar.Signatures[1], []byte{0xbb, 0xcc}) || len(sidecar.KeyRevealWitnesses) != 1 || sidecar.KeyRevealWitnesses[0].Reveal.Sequence != 7 || !bytes.Equal(sidecar.KeyRevealWitnesses[0].Proof, []byte{3}) {
		t.Fatal("decoded different sidecar")
	}
	encoded, err := MarshalSSZ(&sidecar)
	if err != nil || !bytes.Equal(encoded, fixture.SSZ) {
		t.Fatal("sidecar round trip", err)
	}
}
