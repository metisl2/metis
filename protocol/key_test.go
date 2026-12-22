package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

func TestKeyRevealWire(t *testing.T) {
	spec, err := os.ReadFile("../spec/state/key-reveal.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		KeyIDExample struct {
			Network, ID common.Hash
			Algorithm   uint16
			Key         hexutil.Bytes
		}
	}
	if err = json.Unmarshal(spec, &vector); err != nil {
		t.Fatal(err)
	}
	example := vector.KeyIDExample
	if id := ConsensusKeyID(NetworkInstanceID(example.Network), example.Algorithm, example.Key); common.Hash(id) != example.ID {
		t.Fatalf("incorrect network and algorithm binding: %x", id)
	}
	for _, tc := range []struct {
		name       string
		pub, proof int
		valid      bool
	}{
		{"upper limits", MaxKeyPublicBytes, MaxKeyProofBytes, true},
		{"oversized key", MaxKeyPublicBytes + 1, 1, false},
		{"oversized proof", 1, MaxKeyProofBytes + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Independently construct the two sidecar offsets, exercising decoder bounds.
			wire := make([]byte, 74)
			wire = binary.LittleEndian.AppendUint32(wire, 82)
			wire = binary.LittleEndian.AppendUint32(wire, uint32(82+tc.pub))
			wire = append(wire, make([]byte, tc.pub+tc.proof)...)
			var decoded KeyRevealSidecar
			err := UnmarshalSSZ(&decoded, wire)
			if tc.valid != (err == nil) {
				t.Fatalf("sidecar decoder error: %v", err)
			}
		})
	}
	for _, offsets := range [][2]uint32{{81, 83}, {83, 83}, {82, 81}, {82, 86}} {
		wire := make([]byte, 74)
		wire = binary.LittleEndian.AppendUint32(wire, offsets[0])
		wire = binary.LittleEndian.AppendUint32(wire, offsets[1])
		wire = append(wire, 0xaa, 0xbb, 0xcc)
		var decoded KeyRevealSidecar
		if err := UnmarshalSSZ(&decoded, wire); err == nil {
			t.Fatalf("accepted sidecar with offsets %v", offsets)
		}
	}
}

func TestNativeSignaturePolicyVector(t *testing.T) {
	var vector struct {
		KeyRecord struct {
			Network, KeyID, Root common.Hash
			Algorithm            uint16
			PublicKey, SSZ       hexutil.Bytes
		}
		ProofOfPossession struct {
			ProtocolVersion  ProtocolVersion
			Digest           common.Hash
			Algorithm        uint16
			PublicKey, Proof hexutil.Bytes
		}
	}
	raw, err := os.ReadFile("../spec/testvectors/native-signatures.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	v := vector.KeyRecord
	record := (SigningKey{v.Algorithm, v.PublicKey}).Record(NetworkInstanceID(v.Network))
	encoded, err := MarshalSSZ(&record)
	if err != nil || !bytes.Equal(encoded, v.SSZ) {
		t.Fatalf("key record wire: %x %v", encoded, err)
	}
	var decoded KeyRecord
	if err := UnmarshalSSZ(&decoded, v.SSZ); err != nil || decoded != record {
		t.Fatalf("key record decode: %+v %v", decoded, err)
	}
	root, err := HashTreeRoot(&decoded)
	if err != nil || root != v.Root || common.Hash(decoded.KeyID) != v.KeyID {
		t.Fatalf("key record commitments: root %s, error %v", root, err)
	}
	pop := vector.ProofOfPossession
	policy := SignaturePolicyFor(pop.ProtocolVersion)
	key := SigningKey{pop.Algorithm, pop.PublicKey}
	digest := SignDigest(pop.Digest)
	if err := policy.VerifyDigest(digest, pop.Proof, key); err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(pop.Proof)
	bad[0] ^= 1
	for _, tc := range []struct {
		name   string
		policy SignaturePolicy
		key    SigningKey
		proof  []byte
		want   error
	}{
		{"unknown version", SignaturePolicyFor(0), key, pop.Proof, ErrUnknownProtocolVersion},
		{"disabled algorithm", SignaturePolicy{algorithms: []uint16{}}, key, pop.Proof, ErrUnsupportedSignatureAlgorithm},
		{"unknown algorithm", policy, SigningKey{v.Algorithm, key.PublicKey}, pop.Proof, ErrUnsupportedSignatureAlgorithm},
		{"wrong proof length", policy, key, pop.Proof[:len(pop.Proof)-1], ErrInvalidSignatureValues},
		{"corrupt proof", policy, key, bad, ErrInvalidSignatureValues},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.policy.VerifyDigest(digest, tc.proof, tc.key); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestReconstructedRecordLimit(t *testing.T) {
	record := ReplayRecord{ResultBody: ResultBody{AuctionBuild{}}, OriginalInput: make([]byte, MaxCandidateBytes)}
	signature := make(NativeSignature, MaxNativeSignatureBytes)
	sigs := []NativeSignature{signature, signature}
	keys := make([]SigningKey, MaxReplaySignatures)
	if _, err := record.WithWitnesses(sigs, keys, nil); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]NativeSignature{sigs[:1], append(sigs, signature)} {
		if _, err := record.WithWitnesses(invalid, keys, nil); err == nil {
			t.Fatal("accepted incorrect signature count")
		}
	}
	if _, err := DecodeRecord(make([]byte, MaxRecordBytes+1)); err == nil || err.Error() != "record exceeds development limit" {
		t.Fatalf("oversized record: %v", err)
	}
}

func TestCandidateDeliveryEnvelope(t *testing.T) {
	d := CandidateDelivery{OriginalInput: make([]byte, MaxCandidateBytes)}
	for range MaxKeyRevealsPerCandidate {
		d.KeyRevealWitnesses = append(d.KeyRevealWitnesses, KeyRevealSidecar{PublicKey: make([]byte, MaxKeyPublicBytes), Proof: make([]byte, MaxKeyProofBytes)})
	}
	raw, err := MarshalSSZ(&d)
	if err != nil || len(raw) != MaxCandidateDeliveryBytes {
		t.Fatal(len(raw), err)
	}
	desc := DescribeObject(CandidateObject, NativeSSZ, d.OriginalInput)
	if _, err := DecodeCandidateDelivery(raw, desc); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeCandidateDelivery(append(raw, 0), desc); err == nil {
		t.Fatal("accepted oversized delivery")
	}
	r := Record{OriginalInput: d.OriginalInput, KeyRevealWitnesses: d.KeyRevealWitnesses, Signature: make(NativeSignature, MaxNativeSignatureBytes)}
	r.Winner.Signature = r.Signature
	for range MaxReplaySignatures {
		r.SignerKeys = append(r.SignerKeys, SigningKey{PublicKey: make([]byte, MaxKeyPublicBytes)})
	}
	signed, err := MarshalSSZ(&r)
	if err != nil || len(signed) > MaxRecordBytes {
		t.Fatal(len(signed), err)
	}
	if _, err := DecodeRecord(signed); err != nil {
		t.Fatal(err)
	}
	replay, err := r.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	unsigned, err := MarshalSSZ(&replay)
	if err != nil || len(unsigned) > MaxRecordBytes {
		t.Fatal(len(unsigned), err)
	}
	t.Logf("delivery %d signed %d replay %d", len(raw), len(signed), len(unsigned))
}
