package da

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"maps"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/protocol"
)

func TestPublicKeyDictionary(t *testing.T) {
	f, err := os.Open("../spec/testvectors/requests/TestMaximumEvidenceRecord.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	zipped, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zipped.Close() }()
	var history struct {
		Steps []struct{ Record hexutil.Bytes }
	}
	if err := json.NewDecoder(zipped).Decode(&history); err != nil {
		t.Fatal(err)
	}
	var records [][]byte
	expected := map[protocol.Hash][]byte{}
	for _, step := range history.Steps {
		r, err := protocol.DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
		}
		if protocol.CommitResult(r.Header.Kind) == protocol.Normal {
			for _, w := range r.KeyRevealWitnesses {
				expected[w.Reveal.KeyID] = w.PublicKey
			}
		}
		records = append(records, step.Record)
	}
	m, blobs, err := BuildBatch(records, v1Schedule)
	if err != nil {
		t.Fatal(err)
	}
	_, keys, err := RecoverBatchWithKeys(m, blobs, nil, v1Schedule)
	if err != nil || len(expected) != 14 || len(keys) != len(expected) {
		t.Fatal("NORMAL dictionary coverage", len(expected), len(keys), err)
	}
	for id, raw := range expected {
		if !bytes.Equal(keys[id].PublicKey, raw) {
			t.Fatal("incorrect public key", id)
		}
	}
	stream, err := Unpack(blobs, int(m.EncodedLength))
	if err != nil {
		t.Fatal(err)
	}
	end := 4 + int(binary.LittleEndian.Uint32(stream))
	dict := stream[end:]
	entry := dictionaryEntryHeaderBytes + 1952
	if len(dict) != 4+14*entry {
		t.Fatal("dictionary byte cost", len(dict))
	}
	// Isolate the outer carrier budget with the same authenticated openings.
	segmentSpace := MaxBatchBytes - segmentStreamExtentBytes - len(dict)
	paddedSegments := make([]byte, segmentSpace+1)
	for _, tc := range []struct{ size, count int }{
		{16 << 20, 130}, {31 << 20, 250}, {33_162_240, 255}, {33_162_241, 256}, {33_292_288, 256},
	} {
		full, err := frameProvenSegments(paddedSegments[:tc.size-segmentStreamExtentBytes-len(dict)], keys)
		if err != nil || len(full) != tc.size {
			t.Fatal("encoded capacity", len(full), err)
		}
		fullBlobs, err := Pack(full)
		if err != nil || len(fullBlobs) != tc.count {
			t.Fatal("Blob boundary", len(fullBlobs), err)
		}
		back, err := Unpack(fullBlobs, len(full))
		if err != nil || !bytes.Equal(back[len(full)-len(dict):], dict) {
			t.Fatal("dictionary at final Blob boundary", err)
		}
	}
	if _, err := frameProvenSegments(paddedSegments, keys); err == nil {
		t.Fatal("one byte over encoded capacity")
	}
	// Admit the first reveal-bearing record against exact NONE and expanded
	// budgets. An existing dictionary charges zero bytes for the same openings.
	for _, wire := range records {
		signed, err := protocol.DecodeRecord(wire)
		if err != nil {
			t.Fatal(err)
		}
		if protocol.CommitResult(signed.Header.Kind) != protocol.Normal || len(signed.KeyRevealWitnesses) == 0 {
			continue
		}
		input, err := signed.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := protocol.MarshalSSZ(&input)
		if err != nil {
			t.Fatal(err)
		}
		keys, delta, err := PublicKeyDictionary(nil).additions(signed, &input, v1Schedule.Rules(1).Enrollment)
		if err != nil || len(keys) == 0 || delta != len(keys)*entry {
			t.Fatal("new Batch key cost", delta, err)
		}
		_, again, err := keys.additions(signed, &input, v1Schedule.Rules(1).Enrollment)
		if err != nil || again != 0 {
			t.Fatal("duplicate key cost", again, err)
		}
		for _, encodedBudget := range []bool{true, false} {
			for extra := range 2 {
				b := batchStream{previous: signed.Header.ParentID, previousTime: signed.Open.Parent.Time}
				available := MaxBatchBytes - emptyCarrierOverhead - delta - segmentRecordExtentBytes - len(encoded)
				if encodedBudget {
					b.stream = make([]byte, available-segmentHeaderSize+extra)
				} else {
					b.total = available + extra
				}
				admitted, err := b.admit(signed.Header.Height, wire, v1Schedule, false)
				if err != nil || (admitted != nil) != (extra == 0) {
					t.Fatalf("encoded=%t extra=%d admission: %v", encodedBudget, extra, err)
				}
				if extra > 0 && len(b.keys) != 0 {
					t.Fatal("rejected record leaked dictionary entries")
				}
			}
		}
		break
	}
	// An otherwise valid, independently bound public key still needs a NORMAL
	// obligation in this Batch. Use a native signer opening absent from the reveals.
	first, err := protocol.DecodeRecord(records[0])
	if err != nil {
		t.Fatal(err)
	}
	extraKeys := maps.Clone(keys)
	for _, key := range first.SignerKeys {
		extraKeys[key.ID(protocol.NetworkInstanceID(first.Open.NetworkInstanceID))] = key
		if len(extraKeys) > len(keys) {
			break
		}
	}
	if len(extraKeys) != len(keys)+1 {
		t.Fatal("fixture missing an unrelated signer opening")
	}
	extraStream := extraKeys.appendTo(bytes.Clone(stream[:end]))
	if _, _, err := decodeProvenReplay(extraStream, v1Schedule); err == nil || err.Error() != "unreferenced dictionary entry" {
		t.Fatal("unreferenced valid public key", err)
	}
	for name, mutate := range map[string]func([]byte) []byte{
		"missing":   func(b []byte) []byte { binary.LittleEndian.PutUint32(b, 13); return b[:len(b)-entry] },
		"duplicate": func(b []byte) []byte { copy(b[4+entry:], b[4:4+entry]); return b },
		"unsorted": func(b []byte) []byte {
			first := bytes.Clone(b[4 : 4+entry])
			copy(b[4:], b[4+entry:4+2*entry])
			copy(b[4+entry:], first)
			return b
		},
		"algorithm": func(b []byte) []byte { binary.LittleEndian.PutUint16(b[4:], 2); return b },
		"preimage":  func(b []byte) []byte { b[4+dictionaryEntryHeaderBytes] ^= 1; return b },
		"length":    func(b []byte) []byte { binary.LittleEndian.PutUint32(b[4+34:], 1); return b },
		"count":     func(b []byte) []byte { binary.LittleEndian.PutUint32(b, ^uint32(0)); return b },
		"trailing":  func(b []byte) []byte { return append(b, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := append(bytes.Clone(stream[:end]), mutate(bytes.Clone(dict))...)
			if _, _, err := decodeProvenReplay(bad, v1Schedule); err == nil {
				t.Fatal("invalid dictionary accepted")
			}
		})
	}
}
