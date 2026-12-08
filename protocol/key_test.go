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

// The independent byte layout covers both levels of SSZ offsets. Different
// component lengths identify accidental fixed-width framing or offset bases.
var signatureTestProfile = common.HexToHash("0x8f3052043db1d1c75777c570449e88d7ec751c2a57aac003976857d612749613")

func TestKeyRevealWire(t *testing.T) {
	spec, err := os.ReadFile("../spec/state/key-reveal.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		WireOnlyExample struct{ SSZ hexutil.Bytes }
		KeyIDExample    struct {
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
	rows := []KeyReveal{{1, 2, []byte{0xaa, 0xbb}, []byte{0xcc}}, {2, 3, []byte{0xdd}, []byte{0xee, 0xff}}}
	raw, err := MarshalSSZ(&rows)
	if err != nil || !bytes.Equal(raw, vector.WireOnlyExample.SSZ) {
		t.Fatalf("key reveal list encoding %x: %v", raw, err)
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
			v := KeyReveal{Sequence: 1, Algorithm: 2, PublicKey: make([]byte, tc.pub), Proof: make([]byte, tc.proof)}
			// Build bytes independently of the encoder so decoder-side limits are exercised.
			wire := []byte{1, 0, 0, 0, 0, 0, 0, 0, 2, 0, 18, 0, 0, 0}
			wire = binary.LittleEndian.AppendUint32(wire, uint32(18+tc.pub))
			wire = append(wire, v.PublicKey...)
			wire = append(wire, v.Proof...)
			var decoded KeyReveal
			err := UnmarshalSSZ(&decoded, wire)
			if tc.valid != (err == nil) {
				t.Fatalf("decoder error %v", err)
			}
			if tc.valid {
				request := HubRequest{Sequence: 1, KeyID: ConsensusKeyID(NetworkInstanceID{}, decoded.Algorithm, decoded.PublicKey)}
				if _, err := decoded.AuthenticatedKey(request, common.Address{}, SignaturePolicyFor(signatureTestProfile)); !errors.Is(err, ErrUnsupportedSignatureAlgorithm) {
					t.Fatalf("unknown algorithm: %v", err)
				}
			}
		})
	}
	// Offsets are relative to the start of each container. An SSZ decoder
	// must consume the whole fixed section before either ByteList.
	for _, offsets := range [][2]uint32{{17, 20}, {19, 20}, {18, 17}, {18, 22}} {
		item := bytes.Clone(raw[8:29])
		binary.LittleEndian.PutUint32(item[10:14], offsets[0])
		binary.LittleEndian.PutUint32(item[14:18], offsets[1])
		var decoded KeyReveal
		if err := UnmarshalSSZ(&decoded, item); err == nil {
			t.Fatalf("accepted key reveal with offsets %v", offsets)
		}
	}
	malformed := rows[0]
	malformed.Algorithm = MLDSA65Algorithm
	request := HubRequest{Sequence: 1, KeyID: ConsensusKeyID(NetworkInstanceID{}, malformed.Algorithm, malformed.PublicKey)}
	if _, err := malformed.AuthenticatedKey(request, common.Address{}, SignaturePolicyFor(signatureTestProfile)); err == nil || errors.Is(err, ErrInvalidSignatureValues) {
		t.Fatalf("ML-DSA encoding length: %v", err)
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
			Profile, Digest  common.Hash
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
	key := KeyRecord{v.Algorithm, v.PublicKey}
	encoded, err := MarshalSSZ(&key)
	if err != nil || !bytes.Equal(encoded, v.SSZ) {
		t.Fatalf("key record wire: %x %v", encoded, err)
	}
	var decoded KeyRecord
	if err := UnmarshalSSZ(&decoded, v.SSZ); err != nil || !decoded.Equal(key) {
		t.Fatalf("key record decode: %+v %v", decoded, err)
	}
	root, err := HashTreeRoot(&decoded)
	if err != nil || root != v.Root || common.Hash(decoded.ID(NetworkInstanceID(v.Network))) != v.KeyID {
		t.Fatalf("key record commitments: root %s, error %v", root, err)
	}
	pop := vector.ProofOfPossession
	policy := SignaturePolicyFor(pop.Profile)
	key = KeyRecord{pop.Algorithm, pop.PublicKey}
	digest := SignDigest(pop.Digest)
	if err := policy.VerifyDigest(digest, pop.Proof, key); err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(pop.Proof)
	bad[0] ^= 1
	for _, tc := range []struct {
		name   string
		policy SignaturePolicy
		key    KeyRecord
		proof  []byte
		want   error
	}{
		{"unknown profile", SignaturePolicyFor(common.Hash{}), key, pop.Proof, ErrUnknownSignatureProfile},
		{"disabled algorithm", SignaturePolicy{algorithms: []uint16{}}, key, pop.Proof, ErrUnsupportedSignatureAlgorithm},
		{"unknown algorithm", policy, KeyRecord{v.Algorithm, key.PublicKey}, pop.Proof, ErrUnsupportedSignatureAlgorithm},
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
	record := ReplayRecord{OriginalInput: make([]byte, 1<<20)}
	signature := make(NativeSignature, MaxNativeSignatureBytes)
	sigs := []NativeSignature{signature, signature, signature, signature}
	if _, err := record.WithSignatures(sigs); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]NativeSignature{sigs[:3], append(sigs, signature)} {
		if _, err := record.WithSignatures(invalid); err == nil {
			t.Fatal("accepted incorrect signature count")
		}
	}
	if _, err := DecodeRecord(make([]byte, MaxRecordBytes+1)); err == nil || err.Error() != "record exceeds development limit" {
		t.Fatalf("oversized record: %v", err)
	}
}
