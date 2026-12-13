package da

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/klauspost/compress/zstd"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

// Isolate the codec budget from STF authentication. The input payloads
// are compressible so the carrier remains well below its encoded ceiling.
func TestProvenReplayExpandedBudget(t *testing.T) {
	const heights = 16
	sig := make([]byte, 3309)
	template := protocol.Record{Winner: protocol.SignedBid{Signature: sig}, Signature: sig}
	selection, err := template.Selection.SelectionID()
	if err != nil {
		t.Fatal(err)
	}
	template.Body.SelectionRoot = selection
	inputs, err := template.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	base, err := protocol.SizeSSZ(&inputs)
	if err != nil {
		t.Fatal(err)
	}
	padding := MaxBatchBytes - emptyCarrierOverhead - heights*(segmentRecordExtentBytes+base)
	for _, extra := range []int{0, 1} {
		t.Run(fmt.Sprint(MaxBatchBytes+extra), func(t *testing.T) {
			var batch batchStream
			for i := range heights {
				record := template
				record.Header.Height, record.Open.Height = uint64(i+1), uint64(i+1)
				record.Header.ParentID, record.Open.Parent.BlockID = batch.previous, batch.previous
				record.Body.OpenRoot, err = protocol.HashTreeRoot(&record.Open)
				if err != nil {
					t.Fatal(err)
				}
				record.Header.BodyRoot, err = protocol.HashTreeRoot(&record.Body)
				if err != nil {
					t.Fatal(err)
				}
				size := padding / heights
				if i == heights-1 {
					size += padding%heights + extra
				}
				record.OriginalInput = make([]byte, size)
				raw, err := protocol.MarshalSSZ(&record)
				if err != nil {
					t.Fatal(err)
				}
				value, err := batch.admit(record.Header.Height, raw, protocol.BlockIDDomain{}, nil)
				admitted := value != nil
				if err != nil || admitted != (i < heights-1 || extra == 0) {
					t.Fatalf("collector admission at height %d: %t, %v", i+1, admitted, err)
				}
				// Encode the rejected record independently to exercise the receiver.
				if !admitted {
					inputs, err := record.ReplayInputs()
					if err != nil {
						t.Fatal(err)
					}
					value, err = protocol.MarshalSSZ(&inputs)
					if err != nil {
						t.Fatal(err)
					}
					if batch.segment.count > 0 {
						if err := batch.seal(); err != nil {
							t.Fatal(err)
						}
					}
				}
				if _, err := batch.append(value, true); err != nil {
					t.Fatal(err)
				}
				batch.records = append(batch.records, raw)
			}
			if batch.segment.count > 0 {
				if err := batch.seal(); err != nil {
					t.Fatal(err)
				}
			}
			frame, err := frameProvenSegments(batch.stream, batch.keys)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecodeProvenReplay(frame)
			if extra == 0 {
				if err != nil || len(got) != heights || got[heights-1].Header.Height != heights {
					t.Fatalf("exact expanded budget: %v", err)
				}
			} else if err == nil || err.Error() != "batch expanded byte budget exceeded" {
				t.Fatalf("one byte over expanded budget: %v", err)
			}
		})
	}
}

// Rebuild the guest input and public values independently from the signed NORMAL vector.
func TestSegmentOpening(t *testing.T) {
	record, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	signed, err := protocol.DecodeRecord(record)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := signed.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := protocol.MarshalSSZ(&replay)
	if err != nil {
		t.Fatal(err)
	}
	raw := append(binary.LittleEndian.AppendUint32(nil, uint32(len(canonical))), canonical...)
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	frame := encoder.EncodeAll(raw, nil)
	if err := encoder.Close(); err != nil {
		t.Fatal(err)
	}
	segment := binary.LittleEndian.AppendUint16(nil, 1)
	segment = binary.LittleEndian.AppendUint32(segment, 1)
	segment = binary.LittleEndian.AppendUint64(segment, uint64(len(raw)))
	segment = binary.LittleEndian.AppendUint64(segment, uint64(len(frame)))
	segment = append(segment, frame...)
	profile, err := jsonfile.Read[struct{ BlockIDDomain common.Hash }]("../genesis/profile.json")
	if err != nil {
		t.Fatal(err)
	}
	plain, _, err := BuildBatch([][]byte{record}, protocol.BlockIDDomain(profile.BlockIDDomain))
	if err != nil {
		t.Fatal(err)
	}
	segment, err = frameProvenSegments(segment, nil)
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := Pack(segment)
	if err != nil {
		t.Fatal(err)
	}
	p := Position{Network: protocol.NetworkInstanceID(common.HexToHash("0x01")), Settlement: common.HexToHash("0x02"), Batch: common.HexToHash("0x03")}
	commitment, proof, y, err := p.Opening(&blobs[0])
	if err != nil {
		t.Fatal(err)
	}
	h := kzg4844.CalcBlobHashV1(sha256.New(), &commitment)
	z := p.Challenge(&blobs[0], h)
	if err := kzg4844.VerifyProof(commitment, z, y, proof); err != nil {
		t.Fatal(err)
	}
	public := bytes.Join([][]byte{p.Network[:], p.Settlement[:], p.Batch[:], binary.BigEndian.AppendUint32(nil, p.Index), h[:], binary.BigEndian.AppendUint32(nil, uint32(len(segment))), z[:], y[:], crypto.Keccak256(raw)}, nil)
	compressed := plain
	compressed.EncodedLength = uint64(len(segment))
	compressed.BlobHashesRoot = BlobHashRoot([]common.Hash{h})
	id, err := compressed.ID()
	if err != nil {
		t.Fatal(err)
	}
	plainID, err := plain.ID()
	if err != nil || plainID == id {
		t.Fatal("codec must change carrier identity", err)
	}
	position := Position{Network: protocol.NetworkInstanceID(compressed.NetworkInstanceID), Settlement: p.Settlement, Batch: id}
	point := position.Challenge(&blobs[0], h)
	opening, claim, err := kzg4844.ComputeProof(&blobs[0], point)
	if err != nil {
		t.Fatal(err)
	}
	if err = kzg4844.VerifyProof(commitment, point, claim, opening); err != nil {
		t.Fatal(err)
	}
	fixture, err := json.MarshalIndent(struct {
		Manifest                                     BatchManifest
		BlobVersionedHashes                          []common.Hash
		Batch, Settlement, BlockDomain, Point, Claim common.Hash
	}{compressed, []common.Hash{h}, id, p.Settlement, profile.BlockIDDomain, common.Hash(point), common.Hash(claim)}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	dir := os.Getenv("METIS_BLOB_INPUT")
	files := map[string][]byte{"public.bin": public, "blob.bin": blobs[0][:], "manifest.json": append(fixture, '\n')}
	for name, value := range files {
		if dir != "" {
			if err := os.WriteFile(filepath.Join(dir, name), value, 0600); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile("../spec/testvectors/da/segment/" + name)
		if err != nil || !bytes.Equal(want, value) {
			t.Fatalf("changed segment %s: %v", name, err)
		}
	}
}

// Exercise both carrier choices on the largest signed Record, including the
// recovery notice. The recovered bytes must identify the very same liability.
func TestMaximumRecoveryCarriers(t *testing.T) {
	file, err := os.Open("../spec/testvectors/requests/TestMaximumRecoveryRecords.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	zipped, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zipped.Close() }()
	var vector struct {
		Steps []struct{ Record hexutil.Bytes }
	}
	if err = json.NewDecoder(zipped).Decode(&vector); err != nil {
		t.Fatal(err)
	}
	raw := vector.Steps[len(vector.Steps)-1].Record
	if len(raw) != 1060149 {
		t.Fatalf("maximum record: %d", len(raw))
	}
	profile, err := jsonfile.Read[struct{ BlockIDDomain common.Hash }]("../genesis/profile.json")
	if err != nil {
		t.Fatal(err)
	}
	domain := protocol.BlockIDDomain(profile.BlockIDDomain)
	for _, step := range vector.Steps {
		record, err := protocol.DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := record.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		statements, err := replay.AuthStatements(domain)
		if err != nil {
			t.Fatal(err)
		}
		purposes := []protocol.SigningPurpose{protocol.BidSigning, protocol.ResultSigning}
		signatures := []protocol.NativeSignature{record.Winner.Signature, record.Signature}
		originals := record.RawSignatures()
		if len(statements) != len(purposes) || len(originals) != len(signatures) {
			t.Fatalf("H%d: expected %d authentication items", record.Header.Height, len(purposes))
		}
		for i, purpose := range purposes {
			if statements[i].Purpose != purpose || !bytes.Equal(originals[i], signatures[i]) {
				t.Fatalf("H%d: wrong %s authentication at index %d", record.Header.Height, purpose, i)
			}
		}
	}
	base, err := replayManifest([][]byte{raw}, domain, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		compress bool
		codec    uint16
		blobs    int
	}{{false, codecNone, 9}, {true, codecZstd, 1}} {
		signed, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := signed.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := protocol.MarshalSSZ(&replay)
		if err != nil {
			t.Fatal(err)
		}
		var encoder segmentEncoder
		if err = encoder.append(encoded, c.compress); err != nil {
			t.Fatal(err)
		}
		sealed, err := encoder.seal(nil)
		if err != nil || binary.LittleEndian.Uint16(sealed) != c.codec {
			t.Fatal("codec selection", err)
		}
		m, blobs, hashes, err := packManifest(base, sealed, nil)
		if err != nil || len(blobs) != c.blobs {
			t.Fatal("blob count", len(blobs), err)
		}
		id, err := m.ID()
		if err != nil {
			t.Fatal(err)
		}
		for i := range blobs {
			p := Position{Network: protocol.NetworkInstanceID(m.NetworkInstanceID), Settlement: common.HexToHash("0x02"), Batch: id, Index: uint32(i)}
			commitment, proof, y, err := p.Opening(&blobs[i])
			if err != nil {
				t.Fatal(err)
			}
			if err = kzg4844.VerifyProof(commitment, p.Challenge(&blobs[i], hashes[i]), y, proof); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := RecoverBatch(m, blobs, domain)
		if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0], replay) {
			t.Fatal("recovered maximum record", err)
		}
		t.Logf("codec=%d record=%d segment=%d published=%d openings=%d", c.codec, len(raw), len(sealed), m.EncodedLength, len(blobs))
	}
}

func TestUncompressedRecordBudget(t *testing.T) {
	const dictionaryBytes = dictionaryCountBytes + protocol.MaxKeyRevealsPerCandidate*(dictionaryEntryHeaderBytes+protocol.MaxKeyPublicBytes)
	var enc segmentEncoder
	if err := enc.append(make([]byte, protocol.MaxRecordBytes), false); err != nil {
		t.Fatal(err)
	}
	stream, err := enc.seal(nil)
	if err != nil || binary.LittleEndian.Uint16(stream) != codecNone || len(stream) != 22+4+12<<20 {
		t.Fatal(len(stream), err)
	}
	total := segmentStreamExtentBytes + len(stream) + dictionaryBytes
	if len(stream)-segmentHeaderSize > MaxSegmentBytes || total > MaxBatchBytes {
		t.Fatal(total)
	}
	if err := visitSegments(stream, MaxBatchBytes-segmentStreamExtentBytes-dictionaryBytes, func(record []byte) error {
		if len(record) != protocol.MaxRecordBytes {
			t.Fatal(len(record))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("uncompressed batch with maximum dictionary %d", total)
}
