//go:build metis_dev_recovery && (darwin || linux)

package node

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// BenchmarkStartupTransitionScale isolates sequential WriteTransition calls
// over one proof interval. Each sample opens fresh Pebble and authentication
// caches. Repeat primes both with a full untimed export. Inputs are preloaded.
// Use the same METIS_RETENTION_FIXTURE as BenchmarkStartupRotation and -benchtime=1x.
func BenchmarkStartupTransitionScale(b *testing.B) {
	root := os.Getenv("METIS_RETENTION_FIXTURE")
	if root == "" {
		b.Skip("requires settlement fixture")
	}
	img := testgenesis.ApprovedFrom(b, filepath.Join(root, "source"))
	for _, heights := range []uint64{100, 1000, 10000} {
		b.Run(fmt.Sprintf("heights=%d", heights), func(b *testing.B) {
			dir := b.TempDir()
			head, inputs := buildTransitionScale(b, img, dir, filepath.Join(root, "history"), heights)
			for _, pass := range []string{"first", "repeat"} {
				b.Run(pass, func(b *testing.B) {
					if b.N != 1 {
						b.Skip("requires -benchtime=1x")
					}
					view := transitionScaleView(b, dir, img, head)
					run := func(b *testing.B) { writeTransitionStream(b, view, inputs) }
					if pass == "repeat" {
						run(b)
					}
					measureStartup(b, view.cl, heights, run)
				})
			}
		})
	}
}

// H1 and H2 are real signed NORMAL and NO_REVEAL records. Extend H2's
// CL-only shape, rebuilding each parent, body, header and BlockID. Later
// rows reuse H2's state root and Witness bytes for storage and output cost.
// This fixture does not execute the synthetic penalties or prove signatures.
// The normal proof installation path checks the complete ordered journal
// against the installed rows before the test verifier accepts its artifact.
func buildTransitionScale(b *testing.B, img *genesis.Image, dir, history string, heights uint64) (protocol.Head, []protocol.ReplayRecord) {
	b.Helper()
	check := func(err error) {
		b.Helper()
		if err != nil {
			b.Fatal(err)
		}
	}
	n := installed(b, dir, img)
	defer func() { check(n.Close()) }()
	check(n.ReplayDirectory(b.Context(), history, 2, nil))
	inputs := make([]protocol.ReplayRecord, heights)
	copy(inputs, transitionInputs(b, history, 2))
	auction, ok := inputs[1].Auction()
	header := inputs[1].Header
	if !ok || protocol.CommitResult(inputs[0].Header.Kind) != protocol.Normal ||
		protocol.CommitResult(header.Kind) != protocol.NoReveal || header.ExecutionHash != inputs[0].Header.ExecutionHash ||
		auction.Open.PublicationPlan != inputs[0].BuildContext().PublicationPlan {
		b.Fatal("expected one NORMAL producer followed by an inheriting NO_REVEAL")
	}
	step := header.Time - auction.Open.Parent.Time
	witness, err := storage.ReadWitness(b.Context(), n.cl, 2)
	check(err)
	rows := n.cl.NewBatch()
	defer rows.Close()
	for i := range inputs {
		h := uint64(i + 1)
		if h <= 2 {
			check(rows.Delete(storage.SignatureSidecarKey(h)))
		} else {
			auction.Open.Height, auction.Open.Parent = h, n.head
			auction.Open.OpenTime += step
			auction.Open.ExecutionTime += step
			auction.Open.BidDeadline += step
			auction.Open.SelectionDeadline += step
			auction.Selection.SignedTime += step
			auction.Decision.DecisionWindowStart += step
			header.Height, header.ParentID = h, n.head.BlockID
			header.Time += step
			header.ExecutionTime += step
			body, err := auction.Body()
			check(err)
			r, auth, err := protocol.ReconstructReplay(header, body, nil)
			check(err)
			inputs[i] = r
			n.head.H, n.head.Time, n.head.BlockID = h, header.Time, auth.BlockID()
			check(rows.Put(storage.CommitKey(h), n.head.BlockID[:]))
			check(storage.PutWitness(rows, h, witness))
		}
		check(storage.StoreReplay(rows, &inputs[i], nil))
		if rows.ValueSize() >= 8<<20 || h == heights {
			check(rows.Write())
			rows.Reset()
		}
	}
	verifier, proof, _ := installedTestRange(b, n, 1, heights)
	check(n.InstallSignatureRange(b.Context(), verifier, &proof, nil))
	// Leave only the proof references, never bare local digests.
	for h := uint64(1); h <= heights; h++ {
		check(rows.Delete(storage.AuthenticatedReplayKey(h)))
	}
	check(rows.Write())
	check(n.cl.Compact(nil, nil))
	return n.head, inputs
}

// As in WithOfflineRecords, every non-genesis row needs authentication.
// No state checkpoint shortcuts the repeated H1 publication lookup.
func transitionScaleView(b *testing.B, dir string, img *genesis.Image, head protocol.Head) *History {
	b.Helper()
	cl, err := openInstalledCL(dir, true)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := cl.Close(); err != nil {
			b.Error(err)
		}
	})
	el, err := pebble.New(filepath.Join(dir, "genesis", "el"), 16, 16, "", true)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := el.Close(); err != nil {
			b.Error(err)
		}
	})
	return &History{head: head, installedBackend: &installedBackend{
		coordinator: new(Coordinator), image: img, config: img.RuntimeChainConfig(),
		cl: cl, el: rawdb.NewDatabase(el), offline: true,
		authentication: newHistoryCache(func() uint64 { return 0 }),
	}}
}
