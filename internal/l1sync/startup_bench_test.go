//go:build metis_dev_recovery && (darwin || linux)

package l1sync

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/snapshot"
)

// BenchmarkStartupIndexes times the actual Open path with both L1 openings
// and a durable DA prefix. Open first pins history at the start of loadDA.
// Report both parts of this single open, including DA publication.
func BenchmarkStartupIndexes(b *testing.B) {
	for _, h := range []uint64{2, 5} {
		b.Run(fmt.Sprintf("anchor=%d", h), func(b *testing.B) {
			dir := b.TempDir()
			root := StartupRoot(b)
			img, err := genesis.BuildApproved(filepath.Join(root, "source"), "../../contracts/out")
			checkStartup(b, err)
			head := SeedStartup(b, dir, root, img, h)
			b.Run("open", func(b *testing.B) {
				n, err := node.OpenNodeContext(b.Context(), dir, img)
				checkStartup(b, err)
				defer func() { checkStartup(b, n.Close()) }()
				if n.StateAnchor().H != h || n.Head() != head || n.Halted() {
					b.Fatal("wrong checkpoint or installed head")
				}
				var start, split, end time.Time
				var s *Sync
				pin := func() (*node.History, func()) {
					if !split.IsZero() {
						b.Fatal("unexpected pin outside DA restoration")
					}
					split = time.Now()
					return n.History(), func() {}
				}
				MeasureStartup(b, func() {
					start = time.Now()
					s, err = Open(dir, filepath.Join(root, "route.json"), "", img, n, n.L1CollectionArchive(), pin, l1source.Reference{}, l1source.Reference{})
					end = time.Now()
				})
				checkStartup(b, err)
				defer func() { checkStartup(b, s.Close()) }()
				if split.IsZero() || len(s.finalized) != 2 || !s.DAStatus().Ready || len(s.DAStatus().Errors) != 0 ||
					s.da.index.prefix.Head != head || s.da.index.prefix.AcceptedID != s.finalized[head.H].Range.ID || s.da.index.reset {
					b.Fatal("did not reopen both L1 records and the persisted DA prefix")
				}
				b.ReportMetric(float64(split.Sub(start)), "settlement-ns/op")
				b.ReportMetric(float64(end.Sub(split)), "da-ns/op")
				b.ReportMetric(float64(s.db.Metrics().BlockCache.Misses), "index-misses/op")
			})
		})
	}
}

func checkStartup(b *testing.B, err error) {
	b.Helper()
	if err != nil {
		b.Fatal(err)
	}
}

// StartupRoot selects the same deployment and approval as the node benchmarks.
func StartupRoot(b *testing.B) string {
	b.Helper()
	root := os.Getenv("METIS_RETENTION_FIXTURE")
	if root == "" {
		b.Skip("requires two finalized settlements")
	}
	b.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(root, "recovery-approval.json"))
	return root
}

// SeedStartup creates a private H5 offline recovery and durable L1 and DA
// indexes before rotating. The observer benchmark reopens the same layout.
func SeedStartup(b *testing.B, dir, root string, img *genesis.Image, at uint64) protocol.Head {
	b.Helper()
	ctx := b.Context()
	route := filepath.Join(root, "route.json")
	evidence := filepath.Join(root, "publication-evidence-next")
	index, err := jsonfile.Read[publication.Index](filepath.Join(evidence, "publications.json"))
	checkStartup(b, err)
	history := filepath.Join(root, "history")
	head, err := jsonfile.Read[protocol.Head](filepath.Join(history, "head.json"))
	checkStartup(b, err)
	groups, err := publication.VerifyFinalized(ctx, img, route, evidence, head.H, index.AcceptedID, publication.ExactEndpoint)
	checkStartup(b, err)
	if head.H != 5 || len(groups) != 2 || !groups[0].AllowsUnsigned() || !groups[1].AllowsUnsigned() {
		b.Fatal("expected two approved settlements through H5")
	}
	proof, err := publication.Prefix(img, groups)
	checkStartup(b, err)
	checkStartup(b, img.Install(dir))
	c := new(node.Coordinator)
	n, err := c.Open(ctx, dir, img)
	checkStartup(b, err)
	defer func() { checkStartup(b, n.Close()) }()
	for h := uint64(1); h <= head.H; h++ {
		raw, err := os.ReadFile(filepath.Join(history, fmt.Sprintf("%d.ssz", h)))
		checkStartup(b, err)
		signed, err := protocol.DecodeRecord(raw)
		checkStartup(b, err)
		replay, err := signed.ReplayInputs()
		checkStartup(b, err)
		checkStartup(b, n.ApplyAcceptedReplay(ctx, &replay))
	}
	checkStartup(b, n.BindRecovery(ctx, proof, index.AcceptedID))
	s, err := Open(dir, route, filepath.Join(root, "accepted-finality"), img, n, n.L1CollectionArchive(), func() (*node.History, func()) { return n.History(), func() {} }, l1source.Reference{}, l1source.Reference{})
	checkStartup(b, err)
	defer func() { checkStartup(b, s.Close()) }()
	anchor, _, err := index.VerifyTarget(img.SourceAuthority(), s.route)
	checkStartup(b, err)
	checkStartup(b, s.pollFinality(ctx, anchor))
	checkStartup(b, s.PollDA(ctx))
	if s.da.index.prefix.Head != head || s.da.index.prefix.AcceptedID != index.AcceptedID {
		b.Fatal("DA did not persist the expected H5 prefix")
	}
	f := s.finalized[at].Range
	opening, err := s.opening(f)
	checkStartup(b, err)
	trust := snapshot.Trust{Route: s.route.AcceptedRoute, RegisteredID: f.RegisteredID, AcceptedID: f.ID, HistoryVersion: f.HistoryVersion}
	job, err := n.History().PrepareStateRotation(ctx, trust, opening.Index.Registration, opening.Index.Target)
	checkStartup(b, err)
	defer func() { checkStartup(b, job.Close()) }()
	c.Lock()
	cleanup, err := n.PublishStateRotation(ctx, job)
	c.Unlock()
	checkStartup(b, err)
	checkStartup(b, cleanup())
	return head
}

// MeasureStartup reports process CPU and the cumulative RSS high-water mark.
// Setup and teardown stay outside the one timed open per fresh database.
func MeasureStartup(b *testing.B, run func()) {
	b.Helper()
	if b.N != 1 {
		b.Skip("requires -benchtime=1x")
	}
	var before, after unix.Rusage
	b.ReportAllocs()
	// Exclude the untimed node open and shutdown from external RSS/I/O
	// samples even when -count repeats a single benchmark leaf.
	if testing.Verbose() {
		fmt.Println("startup sample begin", b.Name())
	}
	checkStartup(b, unix.Getrusage(unix.RUSAGE_SELF, &before))
	b.ResetTimer()
	run()
	b.StopTimer()
	checkStartup(b, unix.Getrusage(unix.RUSAGE_SELF, &after))
	if testing.Verbose() {
		fmt.Println("startup sample end", b.Name())
	}
	cpu := after.Utime.Nano() - before.Utime.Nano() + after.Stime.Nano() - before.Stime.Nano()
	b.ReportMetric(float64(cpu)/float64(time.Millisecond), "cpu-ms/op")
	rss := float64(after.Maxrss)
	if runtime.GOOS == "linux" {
		rss *= 1024
	}
	b.ReportMetric(rss/(1<<20), "process-peak-MiB")
}
