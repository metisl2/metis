package da

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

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

// Rebuild a development settlement example from the signed H1–H2 history.
// The published Fulu range remains byte-for-byte historical evidence.
func TestCurrentReplayRange(t *testing.T) {
	const dir = "../spec/testvectors/da/"
	old, err := jsonfile.Read[struct {
		BlockDomain          common.Hash
		Stream, PublicValues hexutil.Bytes
	}](dir + "accepted-range.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeProvenReplay(old.Stream); err == nil {
		t.Fatal("accepted prior candidate layout")
	}
	records, heads := mixedRecords(t)
	wires := [][]byte{records[1], records[2]}
	base, err := replayManifest(wires, protocol.BlockIDDomain(old.BlockDomain), nil)
	if err != nil {
		t.Fatal(err)
	}
	var encoder segmentEncoder
	for _, wire := range wires {
		record, err := protocol.DecodeRecord(wire)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := record.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := protocol.MarshalSSZ(&replay)
		if err != nil {
			t.Fatal(err)
		}
		if err = encoder.append(raw, true); err != nil {
			t.Fatal(err)
		}
	}
	segments, err := encoder.seal(nil)
	if err != nil {
		t.Fatal(err)
	}
	m, blobs, hashes, err := packManifest(base, segments, nil)
	if err != nil || len(blobs) != 1 {
		t.Fatal("expected one blob", err)
	}
	stream, err := Unpack(blobs, int(m.EncodedLength))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := m.ABIEncode()
	if err != nil {
		t.Fatal(err)
	}
	id, err := m.ID()
	if err != nil {
		t.Fatal(err)
	}
	// Keep the fixture verifier context. Derive both state anchors from signed Opens.
	word := func(i int) common.Hash { return common.Hash(old.PublicValues[32*i : 32*(i+1)]) }
	instance, profile, checkpoint := word(1), word(2), word(5)
	pos := Position{Network: protocol.NetworkInstanceID(m.NetworkInstanceID), Settlement: instance, Batch: id}
	c, proof, claim, err := pos.Opening(&blobs[0])
	if err != nil {
		t.Fatal(err)
	}
	z, y := common.Hash(pos.Challenge(&blobs[0], hashes[0])), common.Hash(claim)
	packed := PackOpening(z, y, c, proof)
	digest := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_OPENINGS_V1")), common.LeftPadBytes([]byte{64}, 32), common.LeftPadBytes([]byte{1}, 32), make([]byte, 32), hashes[0][:], z[:], y[:])
	anchor := func(h protocol.Head) []byte {
		return bytes.Join([][]byte{new(big.Int).SetUint64(h.H).FillBytes(make([]byte, 32)), h.BlockID[:], h.ConsensusRoot[:], new(big.Int).SetUint64(h.E).FillBytes(make([]byte, 32)), h.ExecutionHash[:], h.ExecutionRoot[:], make([]byte, 4*32)}, nil)
	}
	post := anchor(heads[2])
	// The public values and the Accepted record carry the commitment to the
	// one settled Batch, not its ID, and no opening digest.
	batch, ok := BatchCommitment([]common.Hash{id})
	if !ok {
		t.Fatal("no batch commitment")
	}
	public := bytes.Join([][]byte{m.NetworkInstanceID[:], instance[:], profile[:], batch[:], m.ReplayCommitment[:], checkpoint[:], anchor(heads[0]), post}, nil)
	accepted := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), m.NetworkInstanceID[:], instance[:], batch[:], profile[:], post)
	const source = "current-range.json"
	type opening struct {
		Z, Y       common.Hash
		Commitment kzg4844.Commitment
		Proof      kzg4844.Proof
	}
	rangeVector := struct {
		BlockDomain common.Hash   `json:"blockDomain"`
		Manifest    hexutil.Bytes `json:"manifest"`
		Stream      hexutil.Bytes `json:"stream"`
		BatchID     common.Hash   `json:"batchID"`
		Hashes      []common.Hash `json:"blobVersionedHashes"`
		Opening     opening       `json:"opening"`
		Packed      hexutil.Bytes `json:"packedOpenings"`
		Evaluation  hexutil.Bytes `json:"pointEvaluationInput"`
		Digest      common.Hash   `json:"openingDigest"`
		Public      hexutil.Bytes `json:"publicValues"`
		Accepted    common.Hash   `json:"acceptedID"`
	}{old.BlockDomain, manifest, stream, id, hashes, opening{z, y, c, proof}, packed[:], bytes.Join([][]byte{hashes[0][:], packed[:]}, nil), digest, public, accepted}
	streamVector := struct {
		Source   string      `json:"source"`
		Encoded  int         `json:"encodedBytes"`
		Expanded int         `json:"expandedBytes"`
		Count    int         `json:"recordCount"`
		Digest   common.Hash `json:"streamKeccak256"`
	}{source, len(stream), encoder.raw.Len() + emptyCarrierOverhead, len(wires), crypto.Keccak256Hash(stream)}
	compareRangeVector(t, source, rangeVector)
	compareRangeVector(t, "proven-stream.json", streamVector)
}

func compareRangeVector[T any](t *testing.T, name string, vector T) {
	t.Helper()
	const dir = "../spec/testvectors/da/"
	raw, err := json.MarshalIndent(vector, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	if output := os.Getenv("METIS_RANGE_OUTPUT"); output != "" {
		if err = os.WriteFile(filepath.Join(output, name), raw, 0644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(dir + name)
	if err != nil || !bytes.Equal(want, raw) {
		t.Fatalf("range differs: %s %v", name, err)
	}
}
