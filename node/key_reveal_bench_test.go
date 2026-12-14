package node

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testgenesis"
)

func BenchmarkKeyRevealWitness(b *testing.B) {
	for _, tc := range []struct {
		name, history string
		height        int
	}{
		{"empty-registration", "TestEmptyRegistration", 1},
		{"full-registration", "TestMaximumRecoveryNormal", 1},
		{"retired-member", "TestWeightedWinnerGovernance", 6},
		{"identity-limit", "TestIdentityUpdateLimit", 5},
		{"pending-reveal-omitted", "TestInvalidKeyReveal", 2},
		{"one-reveal", "TestInvalidKeyReveal", 4},
		{"sixteen-hub", "TestFullBlockSystemWork", 1},
		{"sixteen-reveals", "TestFullBlockSystemWork", 2},
		{"sixteen-reveals-and-sixteen-hub", "TestFullBlockSystemWork", 6},
		{"owner-handoff-cancellation", "TestKeyRevealAutomaticCancellation", 3},
		{"exit-cancellation", "TestKeyRevealAutomaticCancellation", 5},
		{"escrow-as-coinbase", "TestKeyRevealEscrowCoinbase", 2},
		{"sixteen-fee-refunds", "TestAllKeyRevealFeeRefunds", 1},
	} {
		b.Run(tc.name, func(b *testing.B) {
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
			var history struct {
				Manifest json.RawMessage
				Steps    []requestStep
			}
			if err = json.NewDecoder(zipped).Decode(&history); err != nil || len(history.Steps) < tc.height {
				b.Fatalf("missing signed history at H%d: %v", tc.height, err)
			}
			var image *genesis.Image
			if len(history.Manifest) == 0 {
				image = testgenesis.Approved(b)
			} else {
				file := filepath.Join(b.TempDir(), "manifest.json")
				if err := os.WriteFile(file, history.Manifest, 0600); err != nil {
					b.Fatal(err)
				}
				image = testgenesis.FreshPackage(b, file)
			}
			node := installed(b, b.TempDir(), image)
			b.Cleanup(func() { _ = node.Close() })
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
			var w consensus.Witness
			if err := rlp.DecodeBytes(step.Witness, &w); err != nil {
				b.Fatal(err)
			}
			proof, err := rlp.EncodeToBytes(w.Proof)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportMetric(float64(len(w.Proof.Leaves)), "leaves")
			b.ReportMetric(float64(len(proof)), "frontier-bytes")
			b.ReportMetric(float64(len(step.Witness)), "witness-bytes")
		})
	}
}
