package da

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

// The second unsigned candidate straddles the first blob boundary in a Proven Replay batch.
func TestTwoBlobOpening(t *testing.T) {
	const first, last = 1, 2
	records := pairFixtureRecords(t)
	profile, err := jsonfile.Read[struct{ BlockIDDomain common.Hash }]("../genesis/profile.json")
	if err != nil {
		t.Fatal(err)
	}
	domain := protocol.BlockIDDomain(profile.BlockIDDomain)
	base, err := replayManifest(records, domain, nil)
	if err != nil {
		t.Fatal(err)
	}
	var segments, all []byte
	crossHeight := 0
	for i, wire := range records {
		r, err := protocol.DecodeRecord(wire)
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := r.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		unsigned, err := protocol.MarshalSSZ(&inputs)
		if err != nil {
			t.Fatal(err)
		}
		start := 4 + len(segments) + segmentHeaderSize + 4
		if start < BlobCapacity && start+len(unsigned) > BlobCapacity {
			crossHeight = first + i
		}
		segments = appendRecordSegment(segments, unsigned)
		all = binary.LittleEndian.AppendUint32(all, uint32(len(unsigned)))
		all = append(all, unsigned...)
	}
	manifest, blobs, _, err := packManifest(base, segments, nil)
	if err != nil || len(blobs) != 2 || crossHeight != last {
		t.Fatalf("expected H%d to cross the blob boundary: %d, %d, %v", last, crossHeight, len(blobs), err)
	}
	id, err := manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	pos := Position{Network: protocol.NetworkInstanceID(manifest.NetworkInstanceID), Settlement: common.HexToHash("0x02"), Batch: id}
	context := bytes.Join([][]byte{pos.Network[:], pos.Settlement[:], pos.Batch[:]}, nil)
	var claims []byte
	precompile := vm.PrecompiledContractsCancun[common.BytesToAddress([]byte{0x0a})]
	for i := range blobs {
		pos.Index = uint32(i)
		c, opening, y, err := pos.Opening(&blobs[i])
		if err != nil {
			t.Fatal(err)
		}
		h := kzg4844.CalcBlobHashV1(sha256.New(), &c)
		z := pos.Challenge(&blobs[i], h)
		encoded := bytes.Join([][]byte{h[:], z[:], y[:], c[:], opening[:]}, nil)
		if _, err = precompile.Run(encoded); err != nil || precompile.RequiredGas(encoded) != params.BlobTxPointEvaluationPrecompileGas {
			t.Fatal("point evaluation", err)
		}
		wrong := pos.Challenge(&blobs[1-i], h)
		copy(encoded[32:64], wrong[:])
		if _, err = precompile.Run(encoded); err == nil {
			t.Fatal("opening accepted substituted blob")
		}
		context = append(context, h[:]...)
		claims = append(claims, z[:]...)
		claims = append(claims, y[:]...)
	}
	context = binary.BigEndian.AppendUint32(context, uint32(manifest.EncodedLength-BlobCapacity))
	public := bytes.Join([][]byte{context, claims, crypto.Keccak256(all)}, nil)
	spec, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	dir := os.Getenv("METIS_BLOB_PAIR_INPUT")
	for name, value := range map[string][]byte{"manifest.json": append(spec, '\n'), "blob.bin": bytes.Join([][]byte{blobs[0][:], blobs[1][:]}, nil), "public.bin": public} {
		if dir != "" {
			if err := os.WriteFile(filepath.Join(dir, name), value, 0600); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(filepath.Join("../spec/testvectors/da/pair", name))
		if err != nil || !bytes.Equal(want, value) {
			t.Fatalf("changed pair %s: %v", name, err)
		}
	}
	t.Logf("encoded %d bytes, H%d crosses the boundary, precompile gas %d", manifest.EncodedLength, crossHeight, 2*params.BlobTxPointEvaluationPrecompileGas)
}

func pairFixtureRecords(t *testing.T) [][]byte {
	t.Helper()
	file, err := os.Open("../spec/testvectors/da/pair/source.ssz.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	zipped, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zipped.Close() }()
	var records [][]byte
	for range 2 {
		var length uint32
		if err := binary.Read(zipped, binary.LittleEndian, &length); err != nil {
			t.Fatal(err)
		}
		if length == 0 || length > protocol.MaxRecordBytes {
			t.Fatalf("invalid signed fixture size %d", length)
		}
		record := make([]byte, length)
		if _, err := io.ReadFull(zipped, record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}

type journalHistory struct {
	records      []protocol.ReplayRecord
	parent, last common.Hash
}

func (h journalHistory) Head() protocol.Head { return protocol.Head{H: uint64(len(h.records))} }
func (h journalHistory) BlockIDAt(height uint64) (common.Hash, error) {
	if height == 0 {
		return h.parent, nil
	}
	return h.last, nil
}
func (h journalHistory) InstalledReplay(height uint64) (protocol.ReplayRecord, error) {
	return h.records[height-1], nil
}

func TestInstalledSignatureJournal(t *testing.T) {
	manifest, err := jsonfile.Read[BatchManifest]("../spec/testvectors/da/pair/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jsonfile.Read[struct{ BlockIDDomain common.Hash }]("../genesis/profile.json")
	if err != nil {
		t.Fatal(err)
	}
	history := journalHistory{parent: manifest.ParentBlockID, last: manifest.LastBlockID}
	for _, wire := range pairFixtureRecords(t) {
		r, err := protocol.DecodeRecord(wire)
		if err != nil {
			t.Fatal(err)
		}
		input, err := r.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		history.records = append(history.records, input)
	}
	open := history.records[0].Open
	profiles := func(uint64) (common.Hash, common.Hash) { return open.ProtocolProfile, open.ExecutionProfile }
	signatureProfile := common.Hash{1}
	derive := func() (protocol.SignaturePublicValues, error) {
		return InstalledSignatureJournal(t.Context(), 1, 2, signatureProfile, protocol.BlockIDDomain(cfg.BlockIDDomain), profiles, history)
	}
	j, err := derive()
	if err != nil || j.AuthListCommitment != manifest.AuthListCommitment || j.LastBlockID != manifest.LastBlockID || j.SignatureProfileID != signatureProfile {
		t.Fatal(j, err)
	}
	history.last[0] ^= 1
	if _, err := derive(); err == nil {
		t.Fatal("accepted a different installed endpoint")
	}
	history.last = manifest.LastBlockID
	history.records[1].Body.OpenRoot[0] ^= 1
	if _, err := derive(); err == nil {
		t.Fatal("accepted a substituted record body")
	}
}
