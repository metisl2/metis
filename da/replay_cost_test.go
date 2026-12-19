package da

import (
	"compress/gzip"
	"encoding/json"
	"maps"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/protocol"
)

// Compare carrier layout and native decoding on the same corpus consumed by
// the Rust maximum-record test. Build each record's segment before timing reads.
func BenchmarkReplayDictionary(b *testing.B) {
	f, err := os.Open("../spec/testvectors/requests/TestMaximumEvidenceRecord.json.gz")
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = z.Close() }()
	var hist struct {
		Steps []struct{ Record hexutil.Bytes }
	}
	if err := json.NewDecoder(z).Decode(&hist); err != nil {
		b.Fatal(err)
	}
	for _, codec := range []string{"NONE", "ZSTD"} {
		b.Run(codec, func(b *testing.B) {
			var segments []byte
			var expanded, obligations int
			keys := make(PublicKeyDictionary)
			for _, s := range hist.Steps {
				r, err := protocol.DecodeRecord(s.Record)
				if err != nil {
					b.Fatal(err)
				}
				replay, err := r.ReplayInputs()
				if err != nil {
					b.Fatal(err)
				}
				added, _, err := keys.additions(r, &replay, v1Schedule.Rules(1).Enrollment)
				if err != nil {
					b.Fatal(err)
				}
				maps.Copy(keys, added)
				if protocol.CommitResult(r.Header.Kind) == protocol.Normal {
					obligations += len(r.KeyRevealWitnesses)
				}
				raw, err := protocol.MarshalSSZ(&replay)
				if err != nil {
					b.Fatal(err)
				}
				var seg segmentEncoder
				if err := seg.append(raw, codec == "ZSTD"); err != nil {
					b.Fatal(err)
				}
				segments, err = seg.seal(segments)
				if err != nil {
					b.Fatal(err)
				}
				expanded += len(raw) + segmentRecordExtentBytes
			}
			framed, err := frameProvenSegments(segments, keys)
			if err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				records, got, err := decodeProvenReplay(framed, v1Schedule)
				if err != nil || len(got) != 14 || len(records) != len(hist.Steps) {
					b.Fatal("decoded wrong corpus", err)
				}
			}
			b.ReportMetric(float64(len(framed)), "carrier-B")
			b.ReportMetric(float64(len(framed)-len(segments)-segmentStreamExtentBytes), "dictionary-B")
			b.ReportMetric(float64(expanded+len(framed)-len(segments)), "expanded-B")
			b.ReportMetric(float64((len(framed)+BlobCapacity-1)/BlobCapacity), "blobs")
			b.ReportMetric(float64((len(segments)+segmentStreamExtentBytes+BlobCapacity-1)/BlobCapacity), "blobs-without-dictionary")
			b.ReportMetric(float64(obligations), "openings")
		})
	}
}
