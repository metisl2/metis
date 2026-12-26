package da

import (
	"maps"
	"testing"

	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/protocol"
)

// Compare carrier layout and native decoding on the same corpus consumed by
// the Rust maximum-record test. Build each record's segment before timing reads.
func BenchmarkReplayDictionary(b *testing.B) {
	history := testarchive.Records(b, maximumEvidenceHistory)
	for _, codec := range []string{"NONE", "ZSTD"} {
		b.Run(codec, func(b *testing.B) {
			var segments []byte
			var expanded, obligations int
			keys := make(PublicKeyDictionary)
			for _, wire := range history {
				r, err := protocol.DecodeRecord(wire)
				if err != nil {
					b.Fatal(err)
				}
				replay, err := r.ReplayInputs()
				if err != nil {
					b.Fatal(err)
				}
				refs, err := replay.KeyRevealAuthStatements()
				if err != nil {
					b.Fatal(err)
				}
				added, _, err := keys.additions(r, refs, v1Schedule.Rules(1).Enrollment)
				if err != nil {
					b.Fatal(err)
				}
				maps.Copy(keys, added)
				if protocol.CommitResult(r.Header.Kind) == protocol.Normal {
					obligations += len(r.KeyRevealWitnesses)
				}
				raw := appendCompact(nil, &replay, 0)
				var seg segmentEncoder
				if err := seg.append(raw, nil, codec == "ZSTD"); err != nil {
					b.Fatal(err)
				}
				segments, err = seg.seal(segments)
				if err != nil {
					b.Fatal(err)
				}
				expanded += replay.SizeSSZ() + segmentRecordExtentBytes
			}
			framed, err := frameProvenSegments(segments, keys)
			if err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				records, got, err := decodeProvenReplay(framed, v1Schedule, genesisPublished)
				if err != nil || len(got) != 14 || len(records) != len(history) {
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
