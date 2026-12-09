package da

import (
	"bytes"
	"encoding/binary"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

func TestProvenReplayStream(t *testing.T) {
	const vectors = "../spec/testvectors/da"
	vector, err := jsonfile.Read[struct {
		Source          string
		StreamKeccak256 common.Hash
		EncodedBytes    int
		RecordCount     int
	}](filepath.Join(vectors, "proven-stream.json"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := jsonfile.Read[struct {
		Manifest    hexutil.Bytes
		Stream      hexutil.Bytes
		BlockDomain common.Hash
	}](filepath.Join(vectors, vector.Source))
	if err != nil {
		t.Fatal(err)
	}
	stream := source.Stream[:vector.EncodedBytes]
	if crypto.Keccak256Hash(stream) != vector.StreamKeccak256 {
		t.Fatal("shared unsigned stream changed")
	}
	m, err := DecodeManifest(source.Manifest)
	if err != nil {
		t.Fatal(err)
	}

	replay, err := DecodeProvenReplay(stream)
	if err != nil || len(replay) != vector.RecordCount {
		t.Fatalf("unsigned stream decode: %v", err)
	}
	domain := protocol.BlockIDDomain(source.BlockDomain)
	if err := m.VerifyReplayCommitments(replay, domain, nil); err != nil {
		t.Fatal(err)
	}
	wrong := m
	wrong.AuthListCommitment[0] ^= 1
	if err := wrong.VerifyReplayCommitments(replay, domain, nil); err == nil {
		t.Fatal("accepted an unrelated obligation list")
	}
	extended := append(bytes.Clone(stream), 1)
	extended = append(extended, m.AuthListCommitment[:]...)
	extended = append(extended, 2)
	framedProof := bytes.Clone(extended)
	binary.LittleEndian.PutUint32(framedProof, uint32(len(framedProof)-segmentStreamExtentBytes))
	overBudget := bytes.Clone(stream)
	binary.LittleEndian.PutUint64(overBudget[10:], MaxSegmentBytes+1)
	for _, malformed := range [][]byte{
		nil, make([]byte, 4), stream[:len(stream)-1], extended, framedProof,
		append(bytes.Clone(stream), 0), overBudget,
	} {
		if _, err := DecodeProvenReplay(malformed); err == nil {
			t.Fatal("accepted malformed unsigned stream of length", len(malformed))
		}
	}
}
