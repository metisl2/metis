package bridge

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestRootAuthenticationResponse(t *testing.T) {
	digest := crypto.Keccak256Hash([]byte("first proof"))
	hit := append(common.LeftPadBytes([]byte{1}, 32), digest[:]...)
	if ok, got, err := DecodeRootAuthentication(hit); err != nil || !ok || got != digest {
		t.Fatal("wrong first proof", ok, got, err)
	}
	if ok, _, err := DecodeRootAuthentication(make([]byte, 64)); err != nil || ok {
		t.Fatal("wrong cache miss", ok, err)
	}
	for _, raw := range [][]byte{hit[:63], append(hit, 0), append(common.LeftPadBytes([]byte{2}, 32), digest[:]...), append([]byte{1}, hit[1:]...)} {
		if _, _, err := DecodeRootAuthentication(raw); err == nil {
			t.Fatalf("accepted malformed cache response %x", raw)
		}
	}
}

func TestRootProofVector(t *testing.T) {
	raw, err := os.ReadFile("../../spec/testvectors/executor/root-proof.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Height                         uint64
		AcceptedID, Digest, EvidenceID common.Hash
		Encoded                        hexutil.Bytes
	}
	if err = json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors) != 2 || len(vectors[0].Encoded) != 320 {
		t.Fatal("expected direct and historical tuple fixtures")
	}
	for _, v := range vectors {
		p, err := DecodeRootProof(v.Encoded)
		if err != nil || p.AcceptedID != v.AcceptedID || p.Height != v.Height {
			t.Fatal("invalid tuple", err)
		}
		if len(p.OutboxAccount) > 0 && (!bytes.Equal(p.Tree.Count[0], []byte{0xab}) || !bytes.Equal(p.Tree.Root[0], []byte{0xab, 0xcd, 0xef})) {
			t.Fatal("incorrect tree order")
		}
		if crypto.Keccak256Hash(v.Encoded) != v.Digest || crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ROOT_EVIDENCE_V1")), v.Digest[:]) != v.EvidenceID {
			t.Fatal("proof digest or domain mismatch")
		}
		for _, envelopes := range [][]hexutil.Bytes{{{1}}, {{1}, {2}}} {
			data, err := p.ExecutionCalldata(RootIdentity{}, envelopes, nil)
			if err != nil || len(data) < 4 {
				t.Fatal("Dispatcher calldata", err)
			}
		}
		for _, bad := range [][]byte{v.Encoded[32:], append(bytes.Clone(v.Encoded), 0)} {
			if _, err := DecodeRootProof(bad); err == nil {
				t.Fatal("accepted flattened or noncanonical tuple")
			}
		}
	}
}
