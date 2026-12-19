package protocol

import (
	"bytes"
	"crypto/mldsa"
	"encoding/json"
	"os"
	"testing"
)

func TestNativeSignatureSpec(t *testing.T) {
	type algorithm struct {
		Name                   string `json:"name"`
		Encoding               string `json:"encoding"`
		PublicKeyBytes         int    `json:"publicKeyBytes"`
		SignatureBytes         int    `json:"signatureBytes"`
		ProofOfPossessionBytes int    `json:"proofOfPossessionBytes"`
	}
	type policy struct {
		Signing    []uint16 `json:"signingAlgorithms"`
		Enrollment []uint16 `json:"enrollmentAlgorithms"`
	}
	spec := struct {
		Algorithms map[uint16]algorithm       `json:"algorithms"`
		Versions   map[ProtocolVersion]policy `json:"versions"`
	}{
		Algorithms: map[uint16]algorithm{
			MLDSA65Algorithm: {
				Name:                   "ML-DSA-65",
				Encoding:               "FIPS 204 pure, empty context, Metis 32-byte signing digest",
				PublicKeyBytes:         PublicKeySize(MLDSA65Algorithm),
				SignatureBytes:         mldsa.MLDSA65SignatureSize,
				ProofOfPossessionBytes: mldsa.MLDSA65SignatureSize,
			},
		},
		Versions: map[ProtocolVersion]policy{
			ProtocolV1: {SignaturePolicyFor(ProtocolV1).algorithms, EnrollmentPolicyFor(ProtocolV1).algorithms},
		},
	}
	for _, id := range ImplementedAlgorithms().algorithms {
		if _, ok := spec.Algorithms[id]; !ok {
			t.Fatalf("missing specification for algorithm %d", id)
		}
	}
	const path = "../spec/protocol/signatures.json"
	want, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	if os.Getenv("METIS_EXPORT_SIGNATURE_SPEC") == "1" {
		if err := os.WriteFile(path, want, 0644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("stale signature spec, regenerate with METIS_EXPORT_SIGNATURE_SPEC=1 go test -count=1 ./protocol -run '^TestNativeSignatureSpec$'")
	}
}
