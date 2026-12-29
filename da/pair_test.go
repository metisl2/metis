package da

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

// The second unsigned candidate straddles the first blob boundary in a Proven Replay batch.
func TestTwoBlobRecovery(t *testing.T) {
	const first, last = 1, 2
	records := pairFixtureRecords(t)
	base, err := replayManifest(records, v1Schedule)
	if err != nil {
		t.Fatal(err)
	}
	var segments, all []byte
	var history journalHistory
	var firstEnd int
	crossHeight := 0
	for i, wire := range records {
		r, err := protocol.DecodeRecord(wire)
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := r.PublicReplay()
		if err != nil {
			t.Fatal(err)
		}
		unsigned, err := inputs.MarshalSSZ()
		if err != nil {
			t.Fatal(err)
		}
		start := 4 + len(segments) + segmentHeaderSize + 4
		segments = appendRecordSegment(segments, &inputs, nil)
		if start < BlobCapacity && 4+len(segments) > BlobCapacity {
			crossHeight = first + i
		}
		history.records = append(history.records, inputs)
		if i == 0 {
			firstEnd = len(segments)
		}
		all = binary.LittleEndian.AppendUint32(all, uint32(len(unsigned)))
		all = append(all, unsigned...)
	}
	manifest, blobs, hashes, err := packManifest(base, segments, nil)
	if err != nil || len(blobs) != 2 || crossHeight != last {
		t.Fatalf("expected H%d to cross the blob boundary: %d, %d, %v", last, crossHeight, len(blobs), err)
	}
	id, err := manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	settlement := common.HexToHash("0x02")
	context := bytes.Join([][]byte{manifest.NetworkInstanceID[:], settlement[:], id[:], hashes[0][:], hashes[1][:]}, nil)
	if _, err := RecoverIndexedBatch(manifest, blobs, hashes, v1Schedule, genesisPublished); err != nil {
		t.Fatal(err)
	}
	t.Run("located copies stay bound to the ordered index", func(t *testing.T) {
		positions := make([]MatchedBlob, len(blobs))
		for i := range blobs {
			input := bytes.Clone(blobs[i][:])
			matched, err := MatchBlob(input, hashes[i])
			if err != nil {
				t.Fatal(err)
			}
			clear(input)
			positions[i] = matched
		}
		got, _, err := RecoverLocatedBatch(manifest, hashes, v1Schedule, genesisPublished, func(i int) (MatchedBlob, error) { return positions[i], nil })
		if err != nil || len(got) != 2 || !got[1].Equal(history.records[1]) {
			t.Fatal("lost ordered record", err)
		}
		_, _, err = RecoverLocatedBatch(manifest, hashes, v1Schedule, genesisPublished, func(i int) (MatchedBlob, error) { return positions[0], nil })
		if pos, ok := errors.AsType[*BlobError](err); !ok || pos.Index != 1 || !errors.Is(err, ErrBlobMismatch) {
			t.Fatal("reused position", err)
		}
		unavailable := errors.New("missing source")
		_, _, err = RecoverLocatedBatch(manifest, hashes, v1Schedule, genesisPublished, func(i int) (MatchedBlob, error) { return MatchedBlob{}, unavailable })
		if pos, ok := errors.AsType[*BlobError](err); !ok || pos.Index != 0 || !errors.Is(err, unavailable) || errors.Is(err, ErrBlobMismatch) {
			t.Fatal("lost material error", err)
		}
	})
	// A publisher can bind a genuine H1 stream to the correct installed
	// H1-H2 commitments. Only recovery checks what those Blobs decode to.
	short, content, index, err := packManifest(base, segments[:firstEnd], nil)
	if err != nil || short.VerifyBlobHashes(index) != nil {
		t.Fatal("invalid shortened carrier", err)
	}
	if match, err := short.MatchPublication(t.Context(), v1Schedule, genesisPublished, history.InstalledPublicReplay); err != nil || !match {
		t.Fatal("expected a local history match", err)
	}
	if _, err := RecoverIndexedBatch(short, content, index, v1Schedule, genesisPublished); err == nil {
		t.Fatal("recovered H1 as H1-H2")
	}
	blobs[0], blobs[1] = blobs[1], blobs[0]
	if _, err := RecoverIndexedBatch(manifest, blobs, hashes, v1Schedule, genesisPublished); err == nil {
		t.Fatal("accepted swapped Blobs")
	}
	blobs[0], blobs[1] = blobs[1], blobs[0]
	context = binary.BigEndian.AppendUint32(context, uint32(manifest.EncodedLength-BlobCapacity))
	public := bytes.Join([][]byte{context, crypto.Keccak256(all)}, nil)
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
	t.Logf("encoded %d bytes, H%d crosses the boundary", manifest.EncodedLength, crossHeight)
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
	records      []protocol.PublicReplay
	parent, last common.Hash
}

func (h journalHistory) Head() protocol.Head { return protocol.Head{H: uint64(len(h.records))} }
func (h journalHistory) BlockIDAt(height uint64) (common.Hash, error) {
	if height == 0 {
		return h.parent, nil
	}
	if height < uint64(len(h.records)) {
		return h.records[height].Body().BuildContext().Parent.BlockID, nil
	}
	return h.last, nil
}
func (h journalHistory) InstalledPublicReplay(height uint64) (protocol.PublicReplay, error) {
	return h.records[height-1], nil
}

func TestInstalledSignatureJournal(t *testing.T) {
	manifest, err := jsonfile.Read[BatchManifest]("../spec/testvectors/da/pair/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	history := journalHistory{parent: manifest.ParentBlockID, last: manifest.LastBlockID}
	for _, wire := range pairFixtureRecords(t) {
		r, err := protocol.DecodeRecord(wire)
		if err != nil {
			t.Fatal(err)
		}
		input, err := r.PublicReplay()
		if err != nil {
			t.Fatal(err)
		}
		history.records = append(history.records, input)
	}
	const signatureProofVersion protocol.SignatureProofVersion = 1
	derive := func() (protocol.SignaturePublicValues, error) {
		return InstalledSignatureJournal(t.Context(), 1, 2, signatureProofVersion, v1Schedule, history)
	}
	j, err := derive()
	if err != nil || j.AuthListCommitment != manifest.AuthListCommitment || j.LastBlockID != manifest.LastBlockID || j.SignatureProofVersion != signatureProofVersion {
		t.Fatal(j, err)
	}
	history.last[0] ^= 1
	if _, err := derive(); err == nil {
		t.Fatal("accepted a different installed endpoint")
	}
	history.last = manifest.LastBlockID
	changed, err := protocol.DecodeRecord(pairFixtureRecords(t)[1])
	if err != nil {
		t.Fatal(err)
	}
	changed.Open.PublicationPlan[0] ^= 1
	if _, err := changed.PublicReplay(); err == nil {
		t.Fatal("accepted uncommitted publication plan")
	}
	testda.RecommitRecord(t, changed)
	history.records[1], err = changed.PublicReplay()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := derive(); err == nil || err.Error() != "journal differs from installed history" {
		t.Fatal("recommitted H2 must disagree with the installed endpoint", err)
	}
	history.records[1] = history.records[0]
	if _, err := derive(); err == nil {
		t.Fatal("accepted a substituted record body")
	}
}
