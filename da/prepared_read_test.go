package da

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"

	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

type replayPinReads struct {
	ethdb.KeyValueStore
	count  atomic.Int64
	block  []byte
	resume chan struct{}
}

func (db *replayPinReads) Get(key []byte) ([]byte, error) {
	if len(key) == 1+common.HashLength+8+1 && key[0] == 'w' && key[len(key)-1] == byte(ReplayInput) {
		db.count.Add(1)
		if bytes.Equal(key, db.block) {
			<-db.resume
		}
	}
	return db.KeyValueStore.Get(key)
}

// Hold a cold scan of one Batch open. Another Batch must remain readable.
// Readers of the same Batch share one fold and still read their own pins.
func TestIndependentPreparedReads(t *testing.T) {
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	freeze := func(from, to uint64) Prepared {
		p, err := a.Collect(t.Context(), heads[from-1], SettlementTarget{}, v1Schedule, CollectionPolicy{Opening: testda.PublishedOpening, Through: to, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first, second := freeze(1, 3), freeze(4, 5)

	// A cold Pebble read can create a file-cache channel that Close later
	// receives from outside the synctest bubble. Keep all Pebble I/O outside.
	frozen := memorydb.New()
	defer func() { _ = frozen.Close() }()
	iter := a.db.NewIterator(nil, nil)
	defer iter.Release()
	for iter.Next() {
		if err := frozen.Put(iter.Key(), iter.Value()); err != nil {
			t.Fatal(err)
		}
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		db := &replayPinReads{KeyValueStore: frozen, block: proverInputRef(first.ID, 2, ReplayInput), resume: make(chan struct{})}
		reader := &Archive{db: db, replayHashes: a.replayHashes}
		read := func(p Prepared, height uint64, kind ProverInputKind) <-chan struct{} {
			done := make(chan struct{})
			go func() {
				defer close(done)
				if _, err := reader.PreparedInput(p.ID, height, kind); err != nil {
					t.Error(err)
				}
			}()
			return done
		}
		one := read(first, 1, ReplayInput)
		synctest.Wait() // The first scan has reached H2.
		joined := read(first, 3, SignerKeysInput)
		other := read(second, 4, SignatureInput)
		synctest.Wait()
		select {
		case <-other:
		default:
			t.Error("a blocked replay scan stalled another Batch")
		}
		select {
		case <-one:
			t.Error("expected a cold replay scan")
		case <-joined:
			t.Error("returned H3 before authenticating the whole Batch")
		default:
		}
		// Two pins in the blocked scan, one caller at H3, both pins in the other Batch.
		if n := db.count.Load(); n != 5 {
			t.Errorf("got %d reads while blocked, want 2 + 1 + 2", n)
		}
		close(db.resume)
		<-one
		<-joined
		<-other
		if n := db.count.Load(); n != 6 {
			t.Fatalf("got %d replay pin reads, want 3 + 1 + 2", n)
		}
	})
}

func normalHistory(t testing.TB) map[string][]byte {
	t.Helper()
	f, err := os.Open("../spec/testvectors/normal-history.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	g, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	tr := tar.NewReader(g)
	entries := map[string][]byte{}
	for {
		h, e := tr.Next()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		b, e := io.ReadAll(tr)
		if e != nil {
			t.Fatal(e)
		}
		entries[h.Name] = b
	}
	return entries
}

// Start cold each iteration and fetch all three witness parts for the first
// height of nine ten-height Batches. Exclude collection and reopening costs.
func BenchmarkPreparedInputReads(b *testing.B) {
	entries := normalHistory(b)
	dir := b.TempDir()
	a, err := OpenArchive(dir, false)
	if err != nil {
		b.Fatal(err)
	}
	load := func(_ context.Context, h uint64) ([]byte, error) { return entries[fmt.Sprintf("%d.ssz", h)], nil }
	var batches []Prepared
	for h := uint64(1); h <= 90; h += 10 {
		raw, _ := load(b.Context(), h)
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			b.Fatal(err)
		}
		p, err := a.Collect(b.Context(), r.BuildContext().Parent, SettlementTarget{}, v1Schedule, CollectionPolicy{Opening: testda.PublishedOpening, Through: h + 9, MaxWait: time.Minute}, load)
		if err != nil || p.Manifest.EndHeight != h+9 {
			b.Fatal("prepare batch", h, err)
		}
		batches = append(batches, p)
	}
	if err = a.Close(); err != nil {
		b.Fatal(err)
	}
	parts := []ProverInputKind{ReplayInput, SignatureInput, SignerKeysInput}
	for _, order := range []string{"grouped", "interleaved", "concurrent"} {
		b.Run(order, func(b *testing.B) {
			var reads int64
			for b.Loop() {
				b.StopTimer()
				a, err := OpenArchive(dir, true)
				if err != nil {
					b.Fatal(err)
				}
				db := &replayPinReads{KeyValueStore: a.db}
				a.db = db
				get := func(p Prepared, part ProverInputKind) {
					if _, err := a.PreparedInput(p.ID, p.Manifest.StartHeight, part); err != nil {
						b.Error(err)
					}
				}
				b.StartTimer()
				switch order {
				case "grouped":
					for _, p := range batches {
						for _, kind := range parts {
							get(p, kind)
						}
					}
				case "interleaved":
					for _, kind := range parts {
						for _, p := range batches {
							get(p, kind)
						}
					}
				case "concurrent":
					var wg sync.WaitGroup
					for _, p := range batches {
						for _, kind := range parts {
							wg.Go(func() { get(p, kind) })
						}
						wg.Wait()
					}
				}
				b.StopTimer()
				reads += db.count.Load()
				if err = a.Close(); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
			b.ReportMetric(float64(reads)/float64(b.N), "replay-pins/op")
		})
	}
}
