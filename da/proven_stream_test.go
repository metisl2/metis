package da

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"os"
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
		Source                              string
		StreamKeccak256                     common.Hash
		EncodedBytes                        int
		ExpandedBytes, CompactExpandedBytes int
		RecordCount                         int
	}](filepath.Join(vectors, "proven-stream.json"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := jsonfile.Read[struct {
		Manifest hexutil.Bytes
		Stream   hexutil.Bytes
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

	replay, err := DecodeProvenReplay(stream, v1Schedule, genesisPublished)
	if err != nil || len(replay) != vector.RecordCount {
		t.Fatalf("unsigned stream decode: %v", err)
	}
	if err := m.VerifyReplayCommitments(canonicalRecords(replay), v1Schedule); err != nil {
		t.Fatal(err)
	}
	expanded := 8
	for i := range replay {
		expanded += 4 + replay[i].SizeSSZ()
	}
	if vector.ExpandedBytes != expanded || vector.CompactExpandedBytes != 8+int(binary.LittleEndian.Uint64(stream[10:])) {
		t.Fatal("expanded budgets")
	}
	// Compact inputs derive their versions from the schedule. Identical
	// algorithms do not allow a Batch to span the activation.
	changed, err := protocol.NewSchedule(1, 0, []protocol.ProtocolUpgrade{{Timestamp: m.EndExecutionTime, Version: 2}},
		protocol.RuleTransition{From: 1, To: 2, Rules: protocol.V1Rules()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeProvenReplay(stream, changed, genesisPublished); !errors.Is(err, errMixedReplayVersions) {
		t.Fatalf("expected a mixed-version Batch at the V2 boundary, got %v", err)
	}
	wrong := m
	wrong.AuthListCommitment[0] ^= 1
	if err := wrong.VerifyReplayCommitments(canonicalRecords(replay), v1Schedule); err == nil {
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
		if _, err := DecodeProvenReplay(malformed, v1Schedule, genesisPublished); err == nil {
			t.Fatal("accepted malformed unsigned stream of length", len(malformed))
		}
	}
}

// Rebuild a development settlement example from the signed H1–H2 history.
func TestCurrentReplayRange(t *testing.T) {
	prior, err := os.ReadFile("testdata/prior-candidate-stream.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeProvenReplay(prior, v1Schedule, genesisPublished); err == nil {
		t.Fatal("accepted prior candidate layout")
	}
	records, heads := mixedRecords(t)
	wires := [][]byte{records[1], records[2]}
	base, err := replayManifest(wires, v1Schedule)
	if err != nil {
		t.Fatal(err)
	}
	var encoder segmentEncoder
	var previous protocol.CommitResult
	expanded := emptyCarrierOverhead
	for _, wire := range wires {
		record, err := protocol.DecodeRecord(wire)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := record.PublicReplay()
		if err != nil {
			t.Fatal(err)
		}
		raw := appendCompact(nil, &replay, previous)
		previous = protocol.CommitResult(replay.Header().Kind)
		expanded += segmentRecordExtentBytes + replay.SizeSSZ()
		if err = encoder.append(raw, nil, true); err != nil {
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
	// Use the independent settlement-config.json V1 and history-checkpoint.json
	// commitments for this synthetic journal. The fourth word covers the V1 prefix,
	// abi.encode(domain, uint32(1), (uint64,uint32)[]).
	instance := common.HexToHash("0x70c4ddd634bfd7a55fb9a5189ed2ad0992ac24b03060279c1621f48440e1d508")
	proofConfigHash := common.HexToHash("0xd6c75ceda28d17313fba0081020f917a89a05faea32e7e55cc16bc87cd62c6e8")
	schedule := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_SOURCE_PROFILE_SCHEDULE_V1")),
		common.LeftPadBytes([]byte{1}, 32), common.LeftPadBytes([]byte{96}, 32), make([]byte, 32))
	checkpoint := common.HexToHash("0x62a900fdbfdd8e5976f6b4672ee91c730548d1ac28cc399cf5f17961a4443810")
	// Independently encode a one-element list and the canonical dynamic
	// bitmap array. The array offset is three words, then length and value.
	one := common.LeftPadBytes([]byte{1}, 32)
	batches := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_BATCHES_V2")), one, id[:])
	span := common.BytesToHash(manifest[96:128])
	publication := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_RANGE_PUBLICATION_V1")), span[:], common.LeftPadBytes([]byte{96}, 32), one, one)
	anchor := func(h protocol.Head) []byte {
		return bytes.Join([][]byte{new(big.Int).SetUint64(h.H).FillBytes(make([]byte, 32)), h.BlockID[:], h.ConsensusRoot[:], new(big.Int).SetUint64(h.E).FillBytes(make([]byte, 32)), h.ExecutionHash[:], h.ExecutionRoot[:], make([]byte, 4*32)}, nil)
	}
	post := anchor(heads[2])
	public := bytes.Join([][]byte{m.NetworkInstanceID[:], instance[:], proofConfigHash[:], schedule[:], batches[:], m.ReplayCommitment[:], publication[:], checkpoint[:], anchor(heads[0]), post}, nil)
	accepted := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), m.NetworkInstanceID[:], instance[:], batches[:], proofConfigHash[:], post)
	const source = "current-range.json"
	rangeVector := struct {
		Manifest        hexutil.Bytes `json:"manifest"`
		Stream          hexutil.Bytes `json:"stream"`
		BatchID         common.Hash   `json:"batchID"`
		Hashes          []common.Hash `json:"blobVersionedHashes"`
		BatchCommitment common.Hash   `json:"batchCommitment"`
		Replay          common.Hash   `json:"replayCommitment"`
		Range           common.Hash   `json:"range"`
		Publication     common.Hash   `json:"rangePublicationCommitment"`
		Public          hexutil.Bytes `json:"publicValues"`
		Accepted        common.Hash   `json:"acceptedID"`
	}{manifest, stream, id, hashes, batches, m.ReplayCommitment, span, publication, public, accepted}
	streamVector := struct {
		Source   string      `json:"source"`
		Encoded  int         `json:"encodedBytes"`
		Expanded int         `json:"expandedBytes"`
		Compact  int         `json:"compactExpandedBytes"`
		Count    int         `json:"recordCount"`
		Digest   common.Hash `json:"streamKeccak256"`
	}{source, len(stream), expanded, encoder.raw.Len() + emptyCarrierOverhead, len(wires), crypto.Keccak256Hash(stream)}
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
