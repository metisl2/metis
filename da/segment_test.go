package da

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/klauspost/compress/zstd"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

// Isolate the codec budget from STF authentication. The input payloads
// are compressible so the carrier remains well below its encoded ceiling.
func TestProvenReplayExpandedBudget(t *testing.T) {
	signed, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	normal, err := protocol.DecodeRecord(signed)
	if err != nil || len(normal.SignerKeys) != 2 {
		t.Fatal("expected Auction signer keys", err)
	}
	sig := make([]byte, 3309)
	template := protocol.Record{SignerKeys: normal.SignerKeys, Winner: protocol.SignedBid{Signature: sig}, Signature: sig}
	network := protocol.NetworkInstanceID(template.Open.NetworkInstanceID)
	template.Winner.Bid.SequencerKeyID = template.SignerKeys[0].ID(network)
	template.Open.ValidatorKeyID = template.SignerKeys[1].ID(network)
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
	source := loadSourceRecords(t)
	update := source.Records[0].Plan
	for _, tc := range []struct {
		heights, extra int
		plan           common.Hash
	}{
		{16, 0, common.Hash{}}, {16, 1, common.Hash{}}, {1025, 0, common.Hash{}},
		{16, 0, update}, {16, 1, update},
	} {
		heights, extra := tc.heights, tc.extra
		name := fmt.Sprintf("%d-heights-%d-bytes", heights, MaxBatchBytes+extra)
		padding := MaxBatchBytes - emptyCarrierOverhead - heights*(segmentRecordExtentBytes+base)
		var anchor []byte
		if tc.plan == update {
			// Every CL-only retry pays for the same preimage. Derive the
			// payload room independently of the producer's size calculation.
			name += "-UPDATE"
			padding -= heights * genesis.AnchorSSZBytes
			anchor, err = source.anchor(update)
			if err != nil {
				t.Fatal(err)
			}
		}
		t.Run(name, func(t *testing.T) {
			var batch batchStream
			var wires [][]byte
			for i := range heights {
				record := template
				record.Open.ProtocolVersion = 1
				record.Open.PublicationPlan = tc.plan
				record.Open.Parent = batch.previous.parent
				start := record.Open.Parent.Time + 1
				record.Open.OpenTime, record.Open.ExecutionTime, record.Header.ExecutionTime = start, start, start
				record.Open.Pacing, record.Open.Attempt = 1, 1
				record.Open.BidDeadline, record.Open.SelectionDeadline, record.Open.RevealWindow = start+2, start+3, 2
				record.Selection.SignedTime, record.Selection.RevealDeadline = start+2, start+4
				record.Decision.DecisionWindowStart, record.Header.Time = start+2, start+2
				record.Header.Height, record.Open.Height = uint64(i+1), uint64(i+1)
				record.Header.ParentID = record.Open.Parent.BlockID

				size := padding / heights
				if i == heights-1 {
					size += padding%heights + extra
				}
				record.OriginalInput = make([]byte, size)
				record.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, record.OriginalInput)
				testda.RecommitRecord(t, &record)
				raw, err := protocol.MarshalSSZ(&record)
				if err != nil {
					t.Fatal(err)
				}
				value, err := batch.admit(record.Header.Height, raw, v1Schedule, false, nil, source.anchor)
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
					if batch.segment.count > 0 {
						if err := batch.seal(); err != nil {
							t.Fatal(err)
						}
					}
					if err := batch.segment.append(appendCompact(nil, &inputs, 0), anchor, true); err != nil {
						t.Fatal(err)
					}
				} else if _, err := batch.commit(value, true); err != nil {
					t.Fatal(err)
				}
				wires = append(wires, raw)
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
			if heights == 16 && anchor == nil {
				name := []string{"expanded-limit.bin", "expanded-overflow.bin"}[extra]
				checkSegmentVector(t, name, frame)
			}
			m, err := replayManifest(wires, v1Schedule)
			if err != nil {
				t.Fatal(err)
			}
			m.EncodedLength = uint64(len(frame))
			matched, err := m.MatchPublication(t.Context(), v1Schedule, common.Hash{}, func(h uint64) (protocol.ReplayRecord, error) {
				record, err := protocol.DecodeRecord(wires[h-1])
				if err != nil {
					return protocol.ReplayRecord{}, err
				}
				return record.ReplayInputs()
			})
			if err != nil || matched != (extra == 0) {
				t.Fatal("DA expanded budget", matched, err)
			}
			got, err := DecodeProvenReplay(frame, v1Schedule, common.Hash{})
			if extra == 0 {
				if err != nil || len(got) != heights || got[heights-1].Header.Height != uint64(heights) {
					t.Fatalf("exact expanded budget: %v", err)
				}
				if heights == 16 && anchor == nil {
					checkExpandedLimit(t, wires)
				}
			} else if got != nil || err == nil || err.Error() != "batch expanded byte budget exceeded" {
				t.Fatalf("one byte over expanded budget returned %d records: %v", len(got), err)
			} else {
				checkOverflowSplit(t, wires, anchor)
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
				if records, err := RecoverIndexedBatch(m, blobs, hashes, v1Schedule, common.Hash{}); err != nil || len(records) != heights {
					t.Fatal("incomplete long Batch recovery", len(records), err)
				}
			}
		})
	}
}

// Bind the codec-only payloads to a real opening and signer key preimages
// before exercising the durable Prepared handoff.
func bindExpandedRecords(t *testing.T, records [][]byte, anchor []byte) (protocol.Head, CollectionPolicy) {
	t.Helper()
	signed, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	normal, err := protocol.DecodeRecord(signed)
	if err != nil || len(normal.SignerKeys) != 2 {
		t.Fatal("expected Auction signer keys", err)
	}
	root, opening, err := testda.SyntheticOpening(common.Hash{}, genesisPublished)
	if err != nil {
		t.Fatal(err)
	}
	parent := protocol.Head{ConsensusRoot: root}
	next := parent
	for i, raw := range records {
		record, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		network := protocol.NetworkInstanceID(record.Open.NetworkInstanceID)
		record.SignerKeys = normal.SignerKeys
		record.Winner.Bid.SequencerKeyID = record.SignerKeys[0].ID(network)
		record.Open.ValidatorKeyID = record.SignerKeys[1].ID(network)
		record.Open.Parent = next
		if anchor == nil {
			record.Open.PublicationPlan = genesisPublished
		}
		record.Header.ParentID, record.Header.ConsensusRoot = next.BlockID, root
		next.BlockID = testda.RecommitRecord(t, record)
		next.Time, next.H = record.Header.Time, record.Header.Height
		records[i], err = protocol.MarshalSSZ(record)
		if err != nil {
			t.Fatal(err)
		}
	}
	return parent, CollectionPolicy{Through: math.MaxUint64, Compress: true,
		Opening: func(context.Context, protocol.Head) (genesis.PublishedOpening, error) { return opening, nil },
		Anchor:  func(context.Context, uint64, common.Hash) ([]byte, error) { return anchor, nil },
	}
}

func emptyValidatorSuccessor(t *testing.T, last *protocol.Record, id common.Hash) ([]byte, common.Hash) {
	t.Helper()
	c := last.BuildContext()
	c.Parent = protocol.Head{H: last.Header.Height, Time: last.Header.Time, BlockID: id, ConsensusRoot: last.Header.ConsensusRoot}
	c.Height, c.OpenTime, c.ExecutionTime = c.Parent.H+1, c.Parent.Time+1, c.Parent.Time+1
	header := protocol.ResultHeader{Height: c.Height, ParentID: id, Kind: uint8(protocol.Normal), Time: c.ExecutionTime, ExecutionTime: c.ExecutionTime}
	input, err := protocol.MarshalSSZ(&protocol.CandidateInput{})
	if err != nil {
		t.Fatal(err)
	}
	r, auth, err := protocol.ReconstructReplay(header, protocol.ValidatorBuild{Context: c}.Body(last.DAGasPrice), input)
	if err != nil {
		t.Fatal(err)
	}
	record, err := r.WithWitnesses(last.RawSignatures()[1:], last.SignerKeys[1:], nil)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := protocol.MarshalSSZ(record)
	if err != nil {
		t.Fatal(err)
	}
	return wire, auth.BlockID()
}

func checkExpandedLimit(t *testing.T, records [][]byte) {
	t.Helper()
	parent, policy := bindExpandedRecords(t, records, nil)
	// V1 Validator NORMAL with no transactions or reveals uses a 530-byte
	// SSZ prefix, two four-byte list offsets and a four-byte Record extent.
	for _, tc := range []struct {
		name    string
		spare   int
		wantEnd uint64
		restart bool
	}{
		{"full", 0, 16, false},
		{"one byte short", 541, 16, false},
		{"one more Validator", 542, 17, false},
		{"restart at limit", 0, 16, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			last, err := protocol.DecodeRecord(records[15])
			if err != nil {
				t.Fatal(err)
			}
			last.OriginalInput = last.OriginalInput[:len(last.OriginalInput)-tc.spare]
			last.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, last.OriginalInput)
			end := testda.RecommitRecord(t, last)
			wires := slices.Clone(records)
			wires[15], err = protocol.MarshalSSZ(last)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantEnd == 17 {
				wire, id := emptyValidatorSuccessor(t, last, end)
				wires, end = append(wires, wire), id
			}
			dir := t.TempDir()
			a, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			load := func(_ context.Context, h uint64) ([]byte, error) {
				if h > tc.wantEnd {
					t.Fatalf("requested H%d with no room for another Record", h)
				}
				return wires[h-1], nil
			}
			if tc.restart {
				// Interrupt after the H16 write, before starting the freeze.
				stop := errors.New("interrupted H16 sync")
				a.db = failPreparedSync{a.db, recordKey(16), stop}
				_, err = a.Collect(t.Context(), parent, SettlementTarget{}, v1Schedule, policy, load)
				if !errors.Is(err, stop) {
					t.Fatal("expected interruption at H16", err)
				}
				if err := a.Close(); err != nil {
					t.Fatal(err)
				}
				a, err = OpenArchive(dir, false)
				if err != nil {
					t.Fatal(err)
				}
				load = func(_ context.Context, h uint64) ([]byte, error) {
					t.Fatalf("recovery requested H%d from the source", h)
					return nil, nil
				}
			}
			defer func() { _ = a.Close() }()
			p, err := a.Collect(t.Context(), parent, SettlementTarget{}, v1Schedule, policy, load)
			if err != nil || p.Manifest.StartHeight != 1 || p.Manifest.EndHeight != tc.wantEnd || p.Manifest.LastBlockID != end || len(p.BlobVersionedHashes) != 1 {
				t.Fatalf("unexpected Prepared prefix H%d–H%d: %v", p.Manifest.StartHeight, p.Manifest.EndHeight, err)
			}
		})
	}
}

// The first Record that exceeds the expanded budget must start the next Batch.
func checkOverflowSplit(t *testing.T, records [][]byte, anchor []byte) {
	t.Helper()
	parent, policy := bindExpandedRecords(t, records, anchor)
	policy.Through, policy.MaxWait = 16, time.Minute
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	load := func(_ context.Context, h uint64) ([]byte, error) { return records[h-1], nil }
	for _, span := range [][2]uint64{{1, 15}, {16, 16}} {
		p, err := a.Collect(t.Context(), parent, SettlementTarget{}, v1Schedule, policy, load)
		if err != nil || p.Manifest.StartHeight != span[0] || p.Manifest.EndHeight != span[1] || p.Manifest.ParentBlockID != parent.BlockID {
			t.Fatalf("expected H%d–H%d, got H%d–H%d: %v", span[0], span[1], p.Manifest.StartHeight, p.Manifest.EndHeight, err)
		}
		parent = protocol.Head{H: span[1], Time: span[1] * 3, BlockID: p.Manifest.LastBlockID, ConsensusRoot: parent.ConsensusRoot}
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
	compact := appendCompact(nil, &replay, 0)
	body := append(binary.LittleEndian.AppendUint32(nil, uint32(len(compact))), compact...)
	frame := encoder.EncodeAll(body, nil)
	if err := encoder.Close(); err != nil {
		t.Fatal(err)
	}
	segment := binary.LittleEndian.AppendUint16(nil, 1)
	segment = binary.LittleEndian.AppendUint32(segment, 1)
	segment = binary.LittleEndian.AppendUint64(segment, uint64(len(body)))
	segment = binary.LittleEndian.AppendUint64(segment, uint64(len(frame)))
	segment = append(segment, frame...)
	plain, _, err := BuildBatch([][]byte{record}, v1Schedule, genesisPublished, nil)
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
	if _, err := RecoverIndexedBatch(compressed, blobs, hashes, v1Schedule, genesisPublished); err != nil {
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
	records := testarchive.Records(t, "../spec/testvectors/requests/TestMaximumRecoveryRecords.json")
	raw := records[len(records)-1]
	if len(raw) != 1059954 {
		t.Fatalf("maximum record: %d", len(raw))
	}
	for _, wire := range records {
		record, err := protocol.DecodeRecord(wire)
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
		encoded := appendCompact(nil, &replay, 0)
		var encoder segmentEncoder
		if err = encoder.append(encoded, nil, c.compress); err != nil {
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
		rows, err := RecoverIndexedBatch(m, blobs, hashes, v1Schedule, genesisPublished)
		if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0], replay) {
			t.Fatal("recovered maximum record", err)
		}
		t.Logf("codec=%d record=%d segment=%d published=%d blobs=%d", c.codec, len(raw), len(sealed), m.EncodedLength, len(blobs))
	}
}

func TestUncompressedRecordBudget(t *testing.T) {
	const dictionaryBytes = dictionaryCountBytes + protocol.MaxKeyRevealsPerCandidate*(dictionaryEntryHeaderBytes+protocol.MaxKeyPublicBytes)
	var enc segmentEncoder
	if err := enc.append(make([]byte, protocol.MaxRecordBytes), nil, false); err != nil {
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
	if err := visitSegments(stream, MaxBatchBytes-segmentStreamExtentBytes-dictionaryBytes, func(body []byte, count uint32) error {
		record, rest, err := takeCompact(body)
		if count != 1 || len(rest) != 0 || len(record) != protocol.MaxRecordBytes {
			t.Fatal(count, len(rest), len(record))
		}
		return err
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
	if ok, err := m.MatchPublication(t.Context(), schedule, genesisPublished, load); ok || err != nil {
		t.Fatal(ok, err)
	}
	m.EndExecutionTime = 999
	// The smallest V1 replay input is a 530-byte Validator record.
	m.EndHeight = 62_346 // floor((33,292,288 - 8) / (530 + 4)) + 1
	if ok, err := m.MatchPublication(t.Context(), schedule, genesisPublished, load); ok || err != nil {
		t.Fatal(ok, err)
	}
	m.EndHeight--
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ok, err := m.MatchPublication(ctx, schedule, genesisPublished, load); ok || !errors.Is(err, context.Canceled) {
		t.Fatal(ok, err)
	}
}
