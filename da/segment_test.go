package da

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/klauspost/compress/zstd"

	"github.com/metisl2/metis/protocol"
)

// Isolate the codec budget from STF authentication. The input payloads
// are compressible so the carrier remains well below its encoded ceiling.
func TestProvenReplayExpandedBudget(t *testing.T) {
	sig := make([]byte, 3309)
	template := protocol.Record{SignerKeys: make([]protocol.SigningKey, 2), Winner: protocol.SignedBid{Signature: sig}, Signature: sig}
	// Zero-filled candidates are invalid SSZ and carry no key reveal duties.
	template.Header.Kind = uint8(protocol.InvalidPayload)
	template.Decision.Predicate = protocol.InvalidCandidateSSZPredicate
	template.Open.MaxCandidateBytes = protocol.MaxCandidateBytes
	inputs, err := template.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	base, err := protocol.SizeSSZ(&inputs)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ heights, extra int }{{16, 0}, {16, 1}, {1025, 0}} {
		heights, extra := tc.heights, tc.extra
		padding := MaxBatchBytes - emptyCarrierOverhead - heights*(segmentRecordExtentBytes+base)
		t.Run(fmt.Sprintf("%d-heights-%d-bytes", heights, MaxBatchBytes+extra), func(t *testing.T) {
			var batch batchStream
			for i := range heights {
				record := template
				record.Open.ProtocolVersion = 1
				record.Open.Parent.Time = batch.previousTime
				record.Header.Time = batch.previousTime + 1
				record.Open.OpenTime, record.Open.ExecutionTime, record.Header.ExecutionTime = record.Header.Time, record.Header.Time, record.Header.Time
				record.Header.Height, record.Open.Height = uint64(i+1), uint64(i+1)
				record.Header.ParentID, record.Open.Parent.BlockID = batch.previous, batch.previous

				size := padding / heights
				if i == heights-1 {
					size += padding%heights + extra
				}
				record.OriginalInput = make([]byte, size)
				record.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, record.OriginalInput)
				id, err := record.Open.AuctionID()
				if err != nil {
					t.Fatal(err)
				}
				record.Winner.Bid.AuctionID = id
				record.Winner.Bid.Payload = protocol.PayloadCommitment(protocol.Hash(id), record.Winner.Descriptor, nil)
				record.Header.BodyRoot, err = record.BodyRoot()
				if err != nil {
					t.Fatal(err)
				}
				raw, err := protocol.MarshalSSZ(&record)
				if err != nil {
					t.Fatal(err)
				}
				value, err := batch.admit(record.Header.Height, raw, v1Schedule, false)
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
			if heights == 16 {
				name := []string{"expanded-limit.bin", "expanded-overflow.bin"}[extra]
				checkSegmentVector(t, name, frame)
			}
			m, err := replayManifest(batch.records, v1Schedule)
			if err != nil {
				t.Fatal(err)
			}
			m.EncodedLength = uint64(len(frame))
			matched, err := m.MatchPublication(t.Context(), v1Schedule, func(h uint64) (protocol.ReplayRecord, error) {
				record, err := protocol.DecodeRecord(batch.records[h-1])
				if err != nil {
					return protocol.ReplayRecord{}, err
				}
				return record.ReplayInputs()
			})
			if err != nil || matched != (extra == 0) {
				t.Fatal("DA expanded budget", matched, err)
			}
			got, err := DecodeProvenReplay(frame, v1Schedule)
			if extra == 0 {
				if err != nil || len(got) != heights || got[heights-1].Header.Height != uint64(heights) {
					t.Fatalf("exact expanded budget: %v", err)
				}
			} else if err == nil || err.Error() != "batch expanded byte budget exceeded" {
				t.Fatalf("one byte over expanded budget: %v", err)
			} else {
				checkOverflowSplit(t, batch.records)
			}
			if heights > 1024 {
				// A complete settlement can exceed the standalone signature
				// download limit even when all records fit in one Batch.
				m, blobs, hashes, err := packManifest(m, batch.stream, batch.keys)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := (SettledManifests{m}).Claims(v1Schedule); err != nil {
					t.Fatal("rejected long settlement", err)
				}
				if records, err := RecoverIndexedBatch(m, blobs, hashes, v1Schedule); err != nil || len(records) != heights {
					t.Fatal("incomplete long Batch recovery", len(records), err)
				}
			}
		})
	}
}

// The first Record that exceeds the expanded budget must start the next Batch.
func checkOverflowSplit(t *testing.T, records [][]byte) {
	t.Helper()
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	load := func(_ context.Context, h uint64) ([]byte, error) { return records[h-1], nil }
	policy := CollectionPolicy{Through: 16, MaxWait: time.Minute, Compress: true}
	var parent protocol.Head
	for _, span := range [][2]uint64{{1, 15}, {16, 16}} {
		p, err := a.Collect(t.Context(), parent, SettlementTarget{}, v1Schedule, policy, load)
		if err != nil || p.Manifest.StartHeight != span[0] || p.Manifest.EndHeight != span[1] || p.Manifest.ParentBlockID != parent.BlockID {
			t.Fatalf("expected H%d–H%d, got H%d–H%d: %v", span[0], span[1], p.Manifest.StartHeight, p.Manifest.EndHeight, err)
		}
		parent = protocol.Head{H: span[1], Time: span[1], BlockID: p.Manifest.LastBlockID}
	}
}

// Rebuild the guest input and public values independently from the signed NORMAL vector.
func TestSegmentBlob(t *testing.T) {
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
	plain, _, err := BuildBatch([][]byte{record}, v1Schedule)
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
	hashes, err := BlobHashes(blobs)
	if err != nil {
		t.Fatal(err)
	}
	h := hashes[0]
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
	settlement := common.HexToHash("0x02")
	if _, err := RecoverIndexedBatch(compressed, blobs, hashes, v1Schedule); err != nil {
		t.Fatal(err)
	}
	public := bytes.Join([][]byte{compressed.NetworkInstanceID[:], settlement[:], id[:],
		binary.BigEndian.AppendUint32(nil, 0), h[:], binary.BigEndian.AppendUint32(nil, uint32(len(segment))),
		crypto.Keccak256(raw)}, nil)
	fixture, err := json.MarshalIndent(struct {
		Manifest            BatchManifest
		BlobVersionedHashes []common.Hash
		Batch, Settlement   common.Hash
	}{compressed, hashes, id, settlement}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"public.bin": public, "blob.bin": blobs[0][:], "manifest.json": append(fixture, '\n')}
	for name, value := range files {
		checkSegmentVector(t, name, value)
	}
}

func checkSegmentVector(t *testing.T, name string, value []byte) {
	t.Helper()
	if dir := os.Getenv("METIS_BLOB_INPUT"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, name), value, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile("../spec/testvectors/da/segment/" + name)
	if err != nil || !bytes.Equal(want, value) {
		t.Fatalf("changed segment %s: %v", name, err)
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
	if len(raw) != 1059946 {
		t.Fatalf("maximum record: %d", len(raw))
	}
	for _, step := range vector.Steps {
		record, err := protocol.DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := record.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		statements, err := replay.AuthStatements()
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
	base, err := replayManifest([][]byte{raw}, v1Schedule)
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
		rows, err := RecoverIndexedBatch(m, blobs, hashes, v1Schedule)
		if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0], replay) {
			t.Fatal("recovered maximum record", err)
		}
		t.Logf("codec=%d record=%d segment=%d published=%d blobs=%d", c.codec, len(raw), len(sealed), m.EncodedLength, len(blobs))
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

func TestDAPublicationRange(t *testing.T) {
	_, schedule := upgradeFixture(t)
	m := BatchManifest{StartHeight: 1, EndHeight: 2, StartExecutionTime: 999, EndExecutionTime: 1000, DACodecVersion: 1}
	load := func(h uint64) (protocol.ReplayRecord, error) {
		t.Fatalf("unexpected history read at %d", h)
		return protocol.ReplayRecord{}, nil
	}
	if ok, err := m.MatchPublication(t.Context(), schedule, load); ok || err != nil {
		t.Fatal(ok, err)
	}
	m.EndExecutionTime = 999
	// The smallest V1 replay input is a 522-byte Validator record.
	m.EndHeight = 63_294 // floor((33,292,288 - 8) / (522 + 4)) + 1
	if ok, err := m.MatchPublication(t.Context(), schedule, load); ok || err != nil {
		t.Fatal(ok, err)
	}
	m.EndHeight--
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ok, err := m.MatchPublication(ctx, schedule, load); ok || !errors.Is(err, context.Canceled) {
		t.Fatal(ok, err)
	}
}
