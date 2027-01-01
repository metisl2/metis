//go:build darwin || linux

package node

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"golang.org/x/sys/unix"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// METIS_STARTUP_HEIGHTS=10000,100000,1000000 uses one compacted fixture.
// Run with -benchtime=1x -benchmem. The first pass uses a fresh Pebble
// cache. Expect several GiB of temporary storage at one million heights.
// Each group of 100 released heights shares one certificate.
// No attempt is made to evict files from the system page cache.
func BenchmarkStartupPrefix(b *testing.B) {
	sizes := os.Getenv("METIS_STARTUP_HEIGHTS")
	if sizes == "" {
		sizes = "1000"
	}
	var widths []uint64
	var largest uint64
	for size := range strings.SplitSeq(sizes, ",") {
		h, err := strconv.ParseUint(size, 10, 32)
		if err != nil || h == 0 || h%(2*startupBatchHeights) != 0 {
			b.Fatalf("METIS_STARTUP_HEIGHTS must list positive multiples of %d, got %q", 2*startupBatchHeights, size)
		}
		widths = append(widths, h)
		largest = max(largest, h)
	}
	img := testgenesis.Approved(b)
	dir := os.Getenv("METIS_STARTUP_PREFIX")
	if dir == "" {
		dir = b.TempDir()
		buildStartupPrefix(b, dir, img, largest)
	}
	for _, heights := range widths {
		benchmarkStartupWindow(b, dir, img, largest, heights)
	}
}

func benchmarkStartupWindow(b *testing.B, dir string, img *genesis.Image, largest, heights uint64) {
	// One compacted store has N released rows followed by N signed rows.
	// Move both ends of the scan to vary the mix without changing its width.
	for _, pct := range []uint64{0, 50, 100} {
		unsigned := heights * pct / 100
		after := largest - unsigned
		b.Run(fmt.Sprintf("heights=%d/released=%d", heights, pct), func(b *testing.B) {
			for _, stage := range []string{"walk", "authenticate"} {
				b.Run(stage, func(b *testing.B) {
					var db *pebble.Database
					closeStore := func(b *testing.B) {
						if db != nil {
							if err := db.Close(); err != nil {
								b.Fatal(err)
							}
							db = nil
						}
					}
					defer closeStore(b)
					run := func(b *testing.B) {
						// Both range caches are empty at startup. The test
						// certificate substitutes only for L1 finality verification.
						var opened uint64
						w := workingState{cl: db, image: img, replayCursor: new(replayCursor), restoring: new(recoveredPrefix),
							verifyInstalledFinality: func(*finalizedRangeEvidence) (bool, error) {
								opened++
								return true, nil
							}}
						checkStartupPrefix(b, db, &w, after, heights, unsigned, stage == "authenticate")
						if stage == "authenticate" && opened != unsigned/startupBatchHeights {
							b.Fatalf("opened %d certificates, want %d", opened, unsigned/startupBatchHeights)
						}
					}
					for _, pass := range []string{"first", "repeat"} {
						b.Run(pass, func(b *testing.B) {
							if pass == "first" {
								if b.N != 1 {
									b.Skip("a fresh cache measurement requires -benchtime=1x")
								}
								closeStore(b)
							}
							if db == nil {
								var err error
								db, err = pebble.New(dir, 16, 16, "", true)
								if err != nil {
									b.Fatal(err)
								}
								// Warm the cache even if the first pass was filtered out.
								if pass == "repeat" {
									run(b)
								}
							}
							measureStartup(b, db, heights, run)
						})
					}
				})
			}
		})
	}
}

func checkStartupPrefix(b *testing.B, db *pebble.Database, w *workingState, after, heights, unsigned uint64, authenticate bool) {
	b.Helper()
	var visited uint64
	err := storage.WalkUnsignedHeights(b.Context(), db, after, after+heights, func(h uint64) error {
		visited++
		if !authenticate {
			return nil
		}
		raw, err := w.storedReplay(h)
		if err != nil {
			return err
		}
		if raw == nil {
			return fmt.Errorf("missing replay authentication at H%d", h)
		}
		return nil
	})
	if err != nil || visited != unsigned {
		b.Fatalf("unsigned heights %d, want %d: %v", visited, unsigned, err)
	}
}

const startupBatchHeights = 100

// Derive canonical replay encodings, parent links and range commitments from
// the NORMAL fixture. No ledger is executed. Sidecars have the template's
// wire sizes with deterministic, incompressible placeholder signatures.
// These private rows are solely for the pre-anchor startup scan.
func buildStartupPrefix(b *testing.B, dir string, img *genesis.Image, heights uint64) {
	b.Helper()
	// Bulk loading mixed key prefixes into a tiny memtable repeatedly
	// compacts the fixture. The reader always uses the node settings.
	db, err := pebble.New(dir, 512, 256, "", false)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			b.Error(err)
		}
	}()
	raw, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		b.Fatal(err)
	}
	signed, err := protocol.DecodeRecord(raw)
	if err != nil {
		b.Fatal(err)
	}
	original, err := signed.ReplayInputs()
	if err != nil {
		b.Fatal(err)
	}
	auction, ok := original.Auction()
	if !ok {
		b.Fatal("expected NORMAL auction fixture")
	}
	auction.Open.NetworkInstanceID = img.NetworkInstanceID()
	header := original.Header
	header.NetworkInstanceID = img.NetworkInstanceID()
	parent := auction.Open.Parent
	step := header.Time - parent.Time
	rng := rand.NewChaCha8([32]byte{})
	rows := db.NewBatch()
	defer rows.Close()
	for first := uint64(1); first <= 2*heights; first += startupBatchHeights {
		end := first + startupBatchHeights - 1
		var id common.Hash
		binary.BigEndian.PutUint64(id[:], end)
		var group [startupBatchHeights]protocol.ReplayRecord
		for h := first; h <= end; h++ {
			auction.Open.Height, auction.Open.Parent = h, parent
			header.Height, header.ParentID = h, parent.BlockID
			body, err := auction.Body()
			if err != nil {
				b.Fatal(err)
			}
			r, auth, err := protocol.ReconstructReplay(header, body, original.OriginalInput)
			if err != nil {
				b.Fatal(err)
			}
			if end <= heights {
				group[h-first] = r
				err = storage.StoreRangeReplay(rows, &r, storage.FinalizedReplayKey(h), id)
			} else {
				for _, sig := range signed.RawSignatures() {
					if _, err := rng.Read(sig); err != nil {
						b.Fatal(err)
					}
				}
				err = storage.StoreReplay(rows, &r, signed)
			}
			if err != nil {
				b.Fatal(err)
			}
			parent.H, parent.BlockID, parent.Time = h, auth.BlockID(), header.Time
			parent.E++
			auction.Open.OpenTime += step
			auction.Open.ExecutionTime += step
			auction.Open.BidDeadline += step
			auction.Open.SelectionDeadline += step
			auction.Selection.SignedTime += step
			header.Time += step
			header.ExecutionTime += step
		}
		if end <= heights {
			m, err := da.SummarizeReplayRange(first, end, func(h uint64) (protocol.ReplayRecord, error) { return group[h-first], nil }, img.Schedule)
			if err != nil {
				b.Fatal(err)
			}
			manifests := da.SettledManifests{m}
			commitment, err := manifests.ID()
			if err != nil {
				b.Fatal(err)
			}
			f := finalizedRangeEvidence{Route: common.Hash{1}, Manifests: manifests, Record: protocol.FinalizedRange{
				ID: id, RegisteredID: common.Hash{2}, Head: parent.BlockAnchor(), Outbox: new(protocol.OutboxCheckpoint), BatchCommitment: commitment,
			}}
			data, err := json.Marshal(f)
			if err != nil {
				b.Fatal(err)
			}
			if err := rows.Put(finalityEvidenceKey(id), data); err != nil {
				b.Fatal(err)
			}
		}
		if rows.ValueSize() >= 16<<20 || end == 2*heights {
			if err := rows.Write(); err != nil {
				b.Fatal(err)
			}
			rows.Reset()
		}
	}
	if err := db.Compact(nil, nil); err != nil {
		b.Fatal(err)
	}
	b.Logf("compacted fixture %d bytes for %d released and %d signed heights", db.Metrics().DiskSpaceUsage(), heights, heights)
}

// Track CPU consumed by the whole process, including background GC and
// storage workers. Block misses measure cache demand, not physical reads.
func measureStartup(b *testing.B, db *pebble.Database, heights uint64, run func(*testing.B)) {
	b.Helper()
	usage := func() unix.Rusage {
		var u unix.Rusage
		if err := unix.Getrusage(unix.RUSAGE_SELF, &u); err != nil {
			b.Fatal(err)
		}
		return u
	}
	var misses int64
	if db != nil {
		misses = db.Metrics().BlockCache.Misses
	}
	b.ReportAllocs()
	if testing.Verbose() {
		fmt.Println("startup sample begin", b.Name())
	}
	start := usage()
	b.ResetTimer()
	for range b.N {
		run(b)
	}
	b.StopTimer()
	end := usage()
	if testing.Verbose() {
		fmt.Println("startup sample end", b.Name())
	}
	ops := float64(b.N)
	cpu := end.Utime.Nano() - start.Utime.Nano() + end.Stime.Nano() - start.Stime.Nano()
	b.ReportMetric(float64(cpu)/float64(time.Millisecond)/ops, "cpu-ms/op")
	if heights > 0 {
		b.ReportMetric(float64(b.Elapsed())/ops/float64(heights), "ns/height")
	}
	if db != nil {
		b.ReportMetric(float64(db.Metrics().BlockCache.Misses-misses)/ops, "cl-misses/op")
	}
	rss := float64(end.Maxrss)
	if runtime.GOOS == "linux" {
		rss *= 1024
	}
	b.ReportMetric(rss/(1<<20), "process-peak-MiB")
}
