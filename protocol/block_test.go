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
	body := protocol.ResultBody{}
	wire, err := protocol.MarshalSSZ(&body)
	if err != nil {
		t.Fatal(err)
	}
	// Insert the former uint64 before Predicate and adjust the evidence offset.
	legacy := append(binary.LittleEndian.AppendUint64(wire[:128:128], 224), wire[128:]...)
	const oldOffset = 137 + 8
	binary.LittleEndian.PutUint32(legacy[oldOffset:], oldOffset+4)
	if err := protocol.UnmarshalSSZ(&body, legacy); err == nil {
		t.Fatal("accepted the legacy priced body")
	}
}

func TestCandidateLayout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		txs    [][]byte
		txHex  string
		reveal bool
	}{
		{"empty", nil, "", false}, {"one", [][]byte{{1}}, "0400000001", false}, {"two", [][]byte{{1}, {2, 3}}, "0800000009000000010203", false}, {"reveal", nil, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := protocol.Input{BidGwei: 1, Transactions: tc.txs}
			want := common.FromHex("01000000000000001000000010000000" + tc.txHex)
			binary.LittleEndian.PutUint32(want[12:], uint32(len(want)))
			if tc.reveal {
				in.KeyReveals = []protocol.KeyRevealCommitment{{Sequence: 7, Algorithm: 1}}
				want = append(want, 7, 0, 0, 0, 0, 0, 0, 0, 1, 0)
				want = append(want, make([]byte, 64)...)
			}
			raw, err := protocol.MarshalSSZ(&in)
			if err != nil || !bytes.Equal(raw, want) {
				t.Fatalf("candidate %x: %v", raw, err)
			}
			var decoded protocol.Input
			if err := protocol.UnmarshalSSZ(&decoded, want); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, raw := range []string{"010000000000000010000000100000", "0100000000000000110000001100000000", "0100000000000000100000000f000000"} {
		if err := protocol.UnmarshalSSZ(new(protocol.Input), common.FromHex(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestCandidateTransactionLimit(t *testing.T) {
	for _, n := range []uint32{65536, 65537} {
		raw := common.FromHex("010000000000000010000000")
		raw = binary.LittleEndian.AppendUint32(raw, 16+5*n)
		for i := range n {
			raw = binary.LittleEndian.AppendUint32(raw, 4*n+i)
		}
		raw = append(raw, make([]byte, n)...)
		if err := protocol.UnmarshalSSZ(new(protocol.Input), raw); (err == nil) != (n == 65536) {
			t.Fatalf("%d transactions: %v", n, err)
		}
	}
}

func TestCandidateSingleTransactionBytes(t *testing.T) {
	for _, n := range []uint32{1<<20 - 1, 1 << 20, 1<<20 + 1} {
		raw := common.FromHex("010000000000000010000000")
		raw = binary.LittleEndian.AppendUint32(raw, 20+n)
		raw = binary.LittleEndian.AppendUint32(raw, 4)
		raw = append(raw, make([]byte, n)...)
		if err := protocol.UnmarshalSSZ(new(protocol.Input), raw); (err == nil) != (n <= 1<<20) {
			t.Fatalf("%d bytes in one transaction: %v", n, err)
		}
	}
}
