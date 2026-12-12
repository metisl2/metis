package node

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/metisl2/metis/internal/testgenesis"
)

func BenchmarkKeyRevealWitness(b *testing.B) {
	for _, tc := range []struct {
		name, history string
		height        int
	}{
		{"pending-reveal-omitted", "TestInvalidKeyReveal", 2},
		{"one-reveal", "TestInvalidKeyReveal", 4},
		{"sixteen-hub", "TestPermanentSequencers", 1},
		{"sixteen-reveals", "TestPermanentSequencers", 2},
		{"sixteen-reveals-and-sixteen-hub", "TestFullBlockSystemWork", 4},
		{"owner-handoff-cancellation", "TestKeyRevealAutomaticCancellation", 2},
		{"exit-cancellation", "TestKeyRevealAutomaticCancellation", 4},
		{"escrow-as-coinbase", "TestKeyRevealEscrowCoinbase", 2},
		{"sixteen-fee-refunds", "TestAllKeyRevealFeeRefunds", 1},
	} {
		b.Run(tc.name, func(b *testing.B) {
			image := testgenesis.Approved(b)
			node := installed(b, b.TempDir(), image)
			b.Cleanup(func() { _ = node.Close() })
			file, err := os.Open(filepath.Join("../spec/testvectors/requests", tc.history+".json.gz"))
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = file.Close() }()
			zipped, err := gzip.NewReader(file)
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = zipped.Close() }()
			var history struct{ Steps []requestStep }
			if err = json.NewDecoder(zipped).Decode(&history); err != nil || len(history.Steps) < tc.height {
				b.Fatalf("missing signed history at H%d: %v", tc.height, err)
			}
			for _, step := range history.Steps[:tc.height-1] {
				if err = node.Import(b.Context(), step.Record); err != nil {
					b.Fatal(err)
				}
			}
			step := history.Steps[tc.height-1]
			b.ReportAllocs()
			for b.Loop() {
				if _, err := node.VerifyWitness(b.Context(), step.Record, step.Witness); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(step.Witness)), "witness-bytes")
		})
	}
}
