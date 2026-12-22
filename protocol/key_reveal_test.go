package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestKeyRevealCommitment(t *testing.T) {
	var vector struct {
		Network, KeyID, PoPCommitment, EmptyPoPCommitment, SidecarSHA256, RequestsHash common.Hash
		RevealSSZ, SidecarHeaderSSZ, FaultLocatorSSZ, Candidate17SSZ                   hexutil.Bytes
	}
	var signatures struct {
		ProofOfPossession struct {
			ProtocolVersion  ProtocolVersion
			Digest           common.Hash
			Algorithm        uint16
			PublicKey, Proof hexutil.Bytes
		}
	}
	for _, fixture := range []struct {
		path string
		dest any // JSON decodes each fixture into its own concrete schema.
	}{
		{"../spec/testvectors/requests/key-reveal-commitment.json", &vector},
		{"../spec/testvectors/native-signatures.json", &signatures},
	} {
		raw, err := os.ReadFile(fixture.path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, fixture.dest); err != nil {
			t.Fatal(err)
		}
	}
	proof := signatures.ProofOfPossession
	network := NetworkInstanceID(vector.Network)
	reveal := KeyRevealCommitment{
		Sequence: 0x0807060504030201, Algorithm: proof.Algorithm,
		KeyID: Hash(vector.KeyID), PoPCommitment: Hash(vector.PoPCommitment),
	}
	sidecar := KeyRevealSidecar{Reveal: reveal, PublicKey: proof.PublicKey, Proof: proof.Proof}
	wire, err := MarshalSSZ(&reveal)
	if err != nil || len(wire) != KeyRevealCommitmentBytes || !bytes.Equal(wire, vector.RevealSSZ) {
		t.Fatalf("reveal encoding %x: %v", wire, err)
	}
	if id := ConsensusKeyID(network, reveal.Algorithm, sidecar.PublicKey); id != reveal.KeyID {
		t.Fatalf("KeyID %x, want %x", id, reveal.KeyID)
	}
	if hash := types.CalcRequestsHash([][]byte{append([]byte{KeyRevealRequestType}, wire...)}); hash != vector.RequestsHash {
		t.Fatalf("RequestsHash %s, want %s", hash, vector.RequestsHash)
	}
	if raw, err := MarshalSSZ(&sidecar); err != nil || !bytes.HasPrefix(raw, vector.SidecarHeaderSSZ) || sha256.Sum256(raw) != vector.SidecarSHA256 {
		t.Fatalf("sidecar encoding length %d: %v", len(raw), err)
	}
	for _, count := range []int{0, 1, MaxKeyRevealsPerCandidate} {
		input := struct {
			Reveals []KeyRevealCommitment `ssz-max:"16"`
		}{make([]KeyRevealCommitment, count)}
		for i := range input.Reveals {
			input.Reveals[i] = reveal
		}
		raw, err := MarshalSSZ(&input)
		if err != nil || len(raw) != 4+count*KeyRevealCommitmentBytes || !bytes.Equal(raw[4:], bytes.Repeat(wire, count)) {
			t.Fatalf("list of %d, got %d bytes and %v", count, len(raw), err)
		}
	}
	full := vector.Candidate17SSZ
	if len(full) != 1266 {
		t.Fatalf("17-reveal candidate length %d", len(full))
	}
	var input CandidateInput
	if err := UnmarshalSSZ(&input, full[:1192]); err != nil || len(input.Transactions) != 0 || len(input.KeyReveals) != 16 {
		t.Fatal("invalid 16-reveal candidate", err)
	}
	for i, item := range input.KeyReveals {
		want := reveal
		want.Sequence = uint64(i + 1)
		if item != want {
			t.Fatalf("wrong commitment at %d", i)
		}
	}
	if err := UnmarshalSSZ(new(CandidateInput), full); err == nil {
		t.Fatal("accepted a 17-reveal candidate")
	}
	for _, malformed := range [][]byte{wire[:len(wire)-1], append(bytes.Clone(wire), 0)} {
		var decoded KeyRevealCommitment
		if UnmarshalSSZ(&decoded, malformed) == nil {
			t.Fatalf("accepted malformed length %d", len(malformed))
		}
	}
	locator := KeyRevealFaultLocator{Index: 15, Stage: KeyRevealFaultPoP}
	if raw, err := MarshalSSZ(&locator); !locator.Valid() || err != nil || !bytes.Equal(raw, vector.FaultLocatorSSZ) {
		t.Fatalf("incorrect fault locator %x: %v", raw, err)
	}
	for _, locator := range []KeyRevealFaultLocator{{0, 0}, {16, 1}, {0, 8}} {
		if locator.Valid() {
			t.Fatalf("accepted invalid locator %+v", locator)
		}
	}
	if commitment, err := KeyRevealPoPCommitment(nil); err != nil || commitment != Hash(vector.EmptyPoPCommitment) {
		t.Fatalf("empty commitment %x: %v", commitment, err)
	}
	if _, err := KeyRevealPoPCommitment(make([]byte, MaxKeyProofBytes+1)); !errors.Is(err, ErrKeyRevealUnavailable) {
		t.Fatalf("oversized PoP: %v", err)
	}
	policy := SignaturePolicyFor(proof.ProtocolVersion)
	if _, err := SignaturePolicyFor(0).VerifyKeyRevealWitness(network, reveal, SignDigest(proof.Digest), &sidecar); !errors.Is(err, ErrUnknownProtocolVersion) {
		t.Fatalf("unknown protocol version: %v", err)
	}
	disabled := reveal
	disabled.Algorithm++
	if _, err := policy.VerifyKeyRevealWitness(network, disabled, SignDigest(proof.Digest), nil); !errors.Is(err, ErrUnsupportedSignatureAlgorithm) {
		t.Fatalf("disallowed algorithm: %v", err)
	}
	for _, tc := range []struct {
		name    string
		update  func(*KeyRevealSidecar)
		bind    bool
		missing bool
		want    KeyRevealOutcome
	}{
		{name: "valid", want: KeyRevealValid},
		{name: "absent sidecar", missing: true},
		{name: "substituted proof", update: func(s *KeyRevealSidecar) { s.Proof[0] ^= 1 }},
		{name: "bound invalid proof", update: func(s *KeyRevealSidecar) { s.Proof[0] ^= 1 }, bind: true, want: KeyRevealInvalidPoP},
		{name: "bound empty proof", update: func(s *KeyRevealSidecar) { s.Proof = nil }, bind: true, want: KeyRevealInvalidPoP},
		{name: "substituted key", update: func(s *KeyRevealSidecar) { s.PublicKey[0] ^= 1 }},
		{name: "oversized public key", update: func(s *KeyRevealSidecar) { s.PublicKey = make([]byte, MaxKeyPublicBytes+1) }},
		{name: "oversized proof", update: func(s *KeyRevealSidecar) { s.Proof = make([]byte, MaxKeyProofBytes+1) }},
		{name: "bound invalid key without PoP", update: func(s *KeyRevealSidecar) { s.PublicKey, s.Proof = nil, nil }, bind: true, want: KeyRevealInvalidPublicKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := reveal
			witness := &KeyRevealSidecar{Reveal: reveal, PublicKey: bytes.Clone(sidecar.PublicKey), Proof: bytes.Clone(sidecar.Proof)}
			if tc.update != nil {
				tc.update(witness)
			}
			if tc.bind {
				candidate.KeyID = ConsensusKeyID(network, candidate.Algorithm, witness.PublicKey)
				if tc.want != KeyRevealInvalidPublicKey {
					candidate.PoPCommitment, _ = KeyRevealPoPCommitment(witness.Proof)
				}
				witness.Reveal = candidate
			}
			if tc.missing {
				witness = nil
			}
			outcome, err := policy.VerifyKeyRevealWitness(network, candidate, SignDigest(proof.Digest), witness)
			if outcome != tc.want || (tc.want == 0 && !errors.Is(err, ErrKeyRevealUnavailable)) || (tc.want != 0 && err != nil) {
				t.Fatalf("outcome %d, error %v, want %d", outcome, err, tc.want)
			}
		})
	}
}

// Benchmark the native verifier and each cryptographic KeyReveal outcome on
// the shared vector. Group measurements use sequential hot-key verification.
func BenchmarkReplayAuthentication(b *testing.B) {
	var vector struct {
		KeyRecord         struct{ Network common.Hash }
		ProofOfPossession struct {
			ProtocolVersion  ProtocolVersion
			Digest           common.Hash
			Algorithm        uint16
			PublicKey, Proof hexutil.Bytes
		}
	}
	raw, err := os.ReadFile("../spec/testvectors/native-signatures.json")
	if err != nil {
		b.Fatal(err)
	}
	if err = json.Unmarshal(raw, &vector); err != nil {
		b.Fatal(err)
	}
	v := vector.ProofOfPossession
	policy := SignaturePolicyFor(v.ProtocolVersion)
	key := SigningKey{Algorithm: v.Algorithm, PublicKey: v.PublicKey}
	digest := SignDigest(v.Digest)
	for _, size := range []int{1, 16} {
		b.Run(fmt.Sprintf("native_%d", size), func(b *testing.B) {
			for b.Loop() {
				for range size {
					if err := policy.VerifyDigest(digest, v.Proof, key); err != nil {
						b.Fatal(err)
					}
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*size), "ns/signature")
		})
	}
	bad := bytes.Clone(v.Proof)
	bad[0] ^= 1
	for _, tc := range []struct {
		name       string
		key, proof []byte
		want       KeyRevealOutcome
	}{
		{"valid", v.PublicKey, v.Proof, KeyRevealValid},
		{"invalid_key", nil, nil, KeyRevealInvalidPublicKey},
		{"invalid_proof", v.PublicKey, bad, KeyRevealInvalidPoP},
		{"empty_proof", v.PublicKey, nil, KeyRevealInvalidPoP},
	} {
		b.Run(tc.name, func(b *testing.B) {
			network := NetworkInstanceID(vector.KeyRecord.Network)
			w, err := NewKeyRevealSidecar(network, 1, v.Algorithm, tc.key, tc.proof)
			if err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				got, err := policy.VerifyKeyRevealWitness(network, w.Reveal, digest, &w)
				if err != nil || got != tc.want {
					b.Fatal(got, err)
				}
			}
		})
	}
}

func TestKeyRevealSidecarEqual(t *testing.T) {
	original := KeyRevealSidecar{Reveal: KeyRevealCommitment{Sequence: 1}, PublicKey: []byte{2}, Proof: []byte{3}}
	for _, tc := range []struct {
		name  string
		other KeyRevealSidecar
		want  bool
	}{
		{"same", KeyRevealSidecar{original.Reveal, bytes.Clone(original.PublicKey), bytes.Clone(original.Proof)}, true},
		{"commitment", KeyRevealSidecar{KeyRevealCommitment{Sequence: 2}, original.PublicKey, original.Proof}, false},
		{"key", KeyRevealSidecar{original.Reveal, []byte{4}, original.Proof}, false},
		{"proof", KeyRevealSidecar{original.Reveal, original.PublicKey, []byte{4}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := original.Equal(tc.other); got != tc.want {
				t.Fatalf("Equal = %v, want %v", got, tc.want)
			}
		})
	}
}
