package protocol_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

func TestBlockDigests(t *testing.T) {
	data, err := os.ReadFile("../spec/testvectors/block.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Name               string
		HeaderRoot         string `json:"header_root"`
		BlockIDDomain      string `json:"block_id_domain"`
		BlockSigningDomain string `json:"block_signing_domain"`
		BlockID            string `json:"block_id"`
		SignDigest         string `json:"sign_digest"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors {
		t.Run(v.Name, func(t *testing.T) {
			parse := func(s string) protocol.Hash {
				t.Helper()
				b, err := hex.DecodeString(s)
				if err != nil {
					t.Fatal(err)
				}
				h, err := protocol.HashFromBytes(b)
				if err != nil {
					t.Fatal(err)
				}
				return h
			}
			root := protocol.HeaderRoot(parse(v.HeaderRoot))
			id := protocol.DeriveBlockID(root, protocol.BlockIDDomain(parse(v.BlockIDDomain)))
			if want := protocol.BlockID(parse(v.BlockID)); id != want {
				t.Errorf("BlockID: got %x, want %x", id, want)
			}
			digest := protocol.DeriveSignDigest(root, protocol.BlockSigningDomain(parse(v.BlockSigningDomain)))
			if want := protocol.SignDigest(parse(v.SignDigest)); digest != want {
				t.Errorf("SignDigest: got %x, want %x", digest, want)
			}
		})
	}
}

func TestKeccak256(t *testing.T) {
	var vectors []struct {
		InputHex string `json:"input_hex"`
		Digest   string
	}
	data, err := os.ReadFile("../spec/testvectors/keccak256.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors {
		input, err := hex.DecodeString(v.InputHex)
		if err != nil {
			t.Fatal(err)
		}
		digest := protocol.Keccak256(input)
		if hex.EncodeToString(digest[:]) != v.Digest {
			t.Errorf("Keccak256(%x) = %x, want %s", input, digest, v.Digest)
		}
	}
}

func TestResultHeaderVector(t *testing.T) {
	var v struct {
		SSZ        string
		HeaderRoot string `json:"header_root"`
		BlockID    string `json:"block_id"`
		SignDigest string `json:"sign_digest"`
	}
	data, err := os.ReadFile("../spec/testvectors/result-header.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	hash := func(i byte) common.Hash { return common.BytesToHash(bytes.Repeat([]byte{i}, 32)) }
	h := protocol.ResultHeader{NetworkID: hash(1), Kind: 2, Height: 3, Time: 6,
		ParentID: hash(7), ConsensusRoot: hash(9), ExecutionHash: hash(11), BodyRoot: hash(12)}
	wire, err := protocol.MarshalSSZ(&h)
	if err != nil || len(wire) != 177 || hex.EncodeToString(wire) != v.SSZ {
		t.Fatal("result header encoding", err)
	}
	root, err := protocol.HashTreeRoot(&h)
	if err != nil || hex.EncodeToString(root[:]) != v.HeaderRoot {
		t.Fatal("result header root", err)
	}
	var domain protocol.BlockIDDomain
	copy(domain[:], "METIS_BLOCK_ID")
	id := protocol.DeriveBlockID(protocol.HeaderRoot(root), domain)
	digest, err := protocol.SigningDigest(protocol.ResultSigning, &h)
	if err != nil || hex.EncodeToString(id[:]) != v.BlockID || hex.EncodeToString(digest[:]) != v.SignDigest {
		t.Fatal("result digests", err)
	}
}

func TestResultBodyOmitsDAPrice(t *testing.T) {
	signed := protocol.ResultBody{}
	unsigned, err := signed.Unsigned()
	if err != nil {
		t.Fatal(err)
	}
	signedWire, err := protocol.MarshalSSZ(&signed)
	if err != nil {
		t.Fatal(err)
	}
	unsignedWire, err := protocol.MarshalSSZ(&unsigned)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		wire   []byte
		offset uint32
		decode func([]byte) error
	}{
		{"signed", signedWire, 129, func(wire []byte) error { return protocol.UnmarshalSSZ(&signed, wire) }},
		{"unsigned", unsignedWire, 137, func(wire []byte) error { return protocol.UnmarshalSSZ(&unsigned, wire) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The four roots occupy 128 bytes. Insert the former uint64 before
			// Predicate and adjust the recovery or evidence offset accordingly.
			legacy := append(binary.LittleEndian.AppendUint64(tc.wire[:128:128], 224), tc.wire[128:]...)
			oldOffset := tc.offset + 8
			binary.LittleEndian.PutUint32(legacy[oldOffset:], oldOffset+4)
			if err := tc.decode(legacy); err == nil {
				t.Fatal("accepted the legacy priced body")
			}
		})
	}
}
