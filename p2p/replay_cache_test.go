package p2p

import (
	"bytes"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func replayChunkRequests(t testing.TB, h uint64, m HistoryManifest) [][]byte {
	t.Helper()
	requests := make([][]byte, len(m.Chunks))
	for i := range requests {
		raw, err := protocol.MarshalSSZ(&ChunkRequest{Height: h, Position: uint64(i), Content: m.Content})
		if err != nil {
			t.Fatal(err)
		}
		requests[i] = raw
	}
	return requests
}

func TestCachedReplayChunks(t *testing.T) {
	r, err := protocol.DecodeRecord(testarchive.Records(t, "../spec/testvectors/requests/TestInvalidKeyReveal.json")[2])
	if err != nil {
		t.Fatal(err)
	}
	f, err := r.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := f.MarshalSSZ()
	if err != nil || len(raw) <= chunkBytes {
		t.Fatal("expected a segmented native record", err)
	}
	h := r.Header.Height
	db := newAvailabilityReads(t)
	if err := storage.StoreNativeReplay(db, f, nil); err != nil {
		t.Fatal(err)
	}
	// A gap on either side does not withdraw this specific object.
	for _, gap := range []uint64{h - 1, h + 1} {
		if err := db.Put(storage.MissingCandidateKey(gap), []byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	img := testgenesis.Approved(t)
	view := chainview.NewRecords(protocol.Head{H: h + 1}, img, nil, db, common.Hash{}, nil)
	server := HistoryServer{host: &Host{instance: img.NetworkInstanceID()}, replayView: func() CanonicalReplaySource { return view }}
	obj, err := server.replayObject(h)
	if err != nil {
		t.Fatal(err)
	}
	requests := replayChunkRequests(t, h, obj.Manifest)
	clear(db.gets)
	clear(db.has)
	db.scans = 0
	var wg sync.WaitGroup
	for i, req := range requests {
		wg.Go(func() {
			got, err := server.Chunk("", req)
			want := raw[i*chunkBytes : min((i+1)*chunkBytes, len(raw))]
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("chunk %d differs from native replay: %v", i, err)
			}
		})
	}
	wg.Wait()
	if db.scans != 0 || len(db.gets) != 0 || len(db.has) != 1 || db.has[string(storage.MissingCandidateKey(h))] != len(requests) {
		t.Fatalf("cache hits: %d iterators, gets %v, has %v", db.scans, db.gets, db.has)
	}

	// Rotate the view between the manifest and a chunk request.
	public := newAvailabilityReads(t)
	if err := storage.StorePublicPenalty(public, f.Public()); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("marker lookup failed")
	for _, tc := range []struct {
		name   string
		head   uint64
		base   *protocol.Head
		store  *availabilityReads
		probes int
		err    error
	}{
		{"empty", 0, nil, db, 0, nil},
		{"behind", h - 1, nil, db, 0, nil},
		{"snapshot", h + 1, &protocol.Head{H: h}, db, 0, nil},
		{"public only", h, nil, public, 1, nil},
		{"read error", h, nil, db, 1, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server.cachedHistory = obj
			tc.store.hasErr = tc.err
			clear(tc.store.has)
			view = chainview.NewRecords(protocol.Head{H: tc.head}, img, tc.base, tc.store, common.Hash{}, nil)
			got, err := server.Chunk("", requests[0])
			if !errors.Is(err, ErrMissingHistory) || tc.err != nil && !errors.Is(err, tc.err) || got != nil || server.cachedHistory != nil {
				t.Fatal("failed to invalidate cached replay", err)
			}
			if len(tc.store.has) != tc.probes || tc.store.has[string(storage.MissingCandidateKey(h))] != tc.probes {
				t.Fatalf("expected %d marker lookups, got %v", tc.probes, tc.store.has)
			}
		})
	}
}

// Measure contention on the shared HistoryServer with a warm 8 MiB object.
// The synthetic bytes isolate chunk serving from cold decoding and network I/O.
func BenchmarkCachedReplayChunks(b *testing.B) {
	db, end := replayGapHistory(b, 100000)
	view := chainview.NewRecords(protocol.Head{H: end}, nil, nil, db.Database, common.Hash{}, nil)
	obj, err := new(Host).historyObject(make([]byte, protocol.MaxCandidateBytes), canonicalReplayType)
	if err != nil {
		b.Fatal(err)
	}
	server := HistoryServer{
		cachedHeight: end, cachedHistory: obj,
		replayView: func() CanonicalReplaySource { return view },
	}
	requests := replayChunkRequests(b, end, obj.Manifest)
	samples := make([]time.Duration, min(b.N, 65536))
	var next atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			i := int(next.Add(1) - 1)
			start := time.Now()
			chunk, err := server.Chunk("", requests[i%len(requests)])
			if i < len(samples) {
				samples[i] = time.Since(start)
			}
			if err != nil || len(chunk) != chunkBytes {
				b.Error("cached chunk", err)
				return
			}
		}
	})
	b.StopTimer()
	slices.Sort(samples)
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "chunks/s")
	for _, p := range []int{95, 99} {
		b.ReportMetric(float64(samples[(len(samples)*p-1)/100]), "p"+strconv.Itoa(p)+"-ns")
	}
}
