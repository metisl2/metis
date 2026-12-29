package p2p

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

type availabilityReads struct {
	*pebble.Database
	gets, has      map[string]int
	hasErr         error
	scans, visited int
}

func newAvailabilityReads(t testing.TB) *availabilityReads {
	t.Helper()
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &availabilityReads{Database: db, gets: make(map[string]int), has: make(map[string]int)}
}

func (d *availabilityReads) Get(key []byte) ([]byte, error) {
	d.gets[string(key)]++
	return d.Database.Get(key)
}

func (d *availabilityReads) Has(key []byte) (bool, error) {
	d.has[string(key)]++
	if d.hasErr != nil {
		return false, d.hasErr
	}
	return d.Database.Has(key)
}

type availabilityIterator struct {
	ethdb.Iterator
	db *availabilityReads
}

func (it *availabilityIterator) Next() bool {
	if !it.Iterator.Next() {
		return false
	}
	it.db.visited++
	return true
}

func (d *availabilityReads) NewIterator(prefix, start []byte) ethdb.Iterator {
	d.scans++
	return &availabilityIterator{d.Database.NewIterator(prefix, start), d}
}

func (d *availabilityReads) NewReverseIterator(prefix, start []byte) ethdb.Iterator {
	d.scans++
	return &availabilityIterator{d.Database.NewReverseIterator(prefix, start), d}
}

func TestFirstReplayBounds(t *testing.T) {
	db := newAvailabilityReads(t)
	const head = 260
	for _, h := range []uint64{1, 3, 4, 12, 255, 256, 259, head + 1} {
		if err := db.Put(storage.MissingCandidateKey(h), []byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	// Compare each pinned view with a full forward walk, including after
	// out-of-order repairs. Markers before the snapshot and above end do not count.
	check := func() {
		t.Helper()
		for _, base := range []uint64{0, 2, 4, 256, head} {
			var snapshot *protocol.Head
			if base != 0 {
				snapshot = &protocol.Head{H: base}
			}
			view := chainview.NewRecords(protocol.Head{H: head}, nil, snapshot, db, common.Hash{}, nil)
			for _, end := range []uint64{0, 1, 2, 3, 4, 5, 11, 12, 13, 254, 255, 256, 257, 259, head, head + 2} {
				want := base + 1
				err := storage.CheckPublicPenalties(db.Database, want, end, func(h uint64) error {
					want = h + 1
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if want > end || end > head {
					want = 0
				}
				db.scans, db.visited = 0, 0
				got, err := view.FirstReplay(end)
				if err != nil || got != want || db.scans > 1 || db.visited > 1 {
					t.Fatalf("base H%d end H%d: got %d want %d, %d iterators, %d keys: %v", base, end, got, want, db.scans, db.visited, err)
				}
			}
		}
	}
	check()
	for _, h := range []uint64{259, 3, 256, 255, 12, 4, 1} {
		if err := db.Delete(storage.MissingCandidateKey(h)); err != nil {
			t.Fatal(err)
		}
		check()
	}
	if err := db.Put(append(storage.MissingCandidateKey(258), 0), []byte{1}); err != nil {
		t.Fatal(err)
	}
	view := chainview.NewRecords(protocol.Head{H: head}, nil, nil, db, common.Hash{}, nil)
	if first, err := view.FirstReplay(head); err == nil || first != 0 {
		t.Fatal("malformed marker produced a native suffix", first, err)
	}
}

func replayGapHistory(t testing.TB, gaps int) (*availabilityReads, uint64) {
	t.Helper()
	db := newAvailabilityReads(t)
	batch := db.NewBatch()
	defer batch.Close()
	for i := 1; i <= gaps; i++ {
		if err := batch.Put(storage.MissingCandidateKey(uint64(2*i)), []byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := batch.Write(); err != nil {
		t.Fatal(err)
	}
	return db, uint64(2*gaps + 1)
}

func BenchmarkFirstReplay(b *testing.B) {
	for _, gaps := range []int{1000, 10000, 100000} {
		b.Run(strconv.Itoa(gaps), func(b *testing.B) {
			db, end := replayGapHistory(b, gaps)
			view := chainview.NewRecords(protocol.Head{H: end}, nil, nil, db, common.Hash{}, nil)
			for b.Loop() {
				if first, err := view.FirstReplay(end); err != nil || first != end {
					b.Fatal(first, err)
				}
			}
			b.ReportMetric(float64(db.visited)/float64(b.N), "keys/op")
		})
	}
}

func TestReplayAvailabilityMaterials(t *testing.T) {
	const fixture = "../spec/testvectors/requests/TestConsecutiveKeyRotations.json"
	img := testgenesis.Approved(t)
	raw := testarchive.Records(t, fixture)[1]
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, err := r.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	db := newAvailabilityReads(t)
	network := protocol.NetworkInstanceID(img.NetworkInstanceID())
	keys := storage.NewPublicKeyStore(db, network)
	for _, key := range r.SignerKeys {
		if err := keys.Put(key.Algorithm, key.ID(network), key.PublicKey); err != nil {
			t.Fatal(err)
		}
	}
	if err := storage.StoreNativeReplay(db, f, r); err != nil {
		t.Fatal(err)
	}
	h := r.Header.Height
	view := chainview.NewRecords(protocol.Head{H: h, BlockID: common.Hash{1}}, img, nil, db, common.Hash{}, nil)
	req := AvailabilityRequest{Height: h}
	encoded, err := f.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	wantHash, err := protocol.HashNativeRecord(h, encoded)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		signed, err := view.InstalledRecord(h)
		if (err == nil) != want || want && !bytes.Equal(signed, raw) {
			t.Fatal("reference material", err)
		}
		clear(db.gets)
		page, err := req.page(view)
		if err != nil || page.HasRawSignatures != want || page.Record.Height != h || page.Record.RecordHash != wantHash {
			t.Fatal("availability", page, err)
		}
		if db.gets[string(storage.ReplayKey(h))] != 1 || db.gets[string(storage.SignatureSidecarKey(h))] > 1 {
			t.Fatal("repeated target read", db.gets)
		}
		t.Logf("signed=%t replay=%d sidecar=%d", want, db.gets[string(storage.ReplayKey(h))], db.gets[string(storage.SignatureSidecarKey(h))])
	}
	check(true)
	clear(db.gets)
	if page, err := (AvailabilityRequest{Height: h + 1}).page(view); err != nil || page.Record.Height != 0 || len(db.gets) != 0 {
		t.Fatal("read outside pinned suffix", err, db.gets)
	}
	// Remove one object at a time, using the exact keys written above.
	for _, prefix := range []string{"public-key/", "key-reveal-pop/"} {
		it := db.NewIterator([]byte(prefix), nil)
		if !it.Next() {
			it.Release()
			t.Fatal("missing fixture", prefix)
		}
		key, value := bytes.Clone(it.Key()), bytes.Clone(it.Value())
		it.Release()
		if err = db.Delete(key); err != nil {
			t.Fatal(err)
		}
		check(false)
		if err = db.Put(key, value); err != nil {
			t.Fatal(err)
		}
	}
	key := storage.SignatureSidecarKey(h)
	sidecar, err := db.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Delete(key); err != nil {
		t.Fatal(err)
	}
	check(false)
	publicHash := f.Public().RecordHash()
	i := bytes.Index(sidecar, publicHash[:])
	if i < 0 || bytes.Count(sidecar, publicHash[:]) != 1 {
		t.Fatal("missing or ambiguous public binding")
	}
	sidecar[i] ^= 1
	if err = db.Put(key, sidecar); err != nil {
		t.Fatal(err)
	}
	if _, err := view.InstalledRecord(h); err == nil || !strings.Contains(err.Error(), "signature sidecar differs from replay record") {
		t.Fatal("incorrect public binding", err)
	}
	check(false)
	sidecar[i] ^= 1
	sidecar[0] ^= 1
	if err = db.Put(key, sidecar); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestReplayAvailabilityPenaltyGap(t *testing.T) {
	raw := testarchive.Records(t, "../spec/testvectors/requests/TestInvalidTransactionReveal.json")[1]
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, err := r.NativeReplay()
	if err != nil || f.Public().Kind() != protocol.InvalidPayload {
		t.Fatal(err)
	}
	h := r.Header.Height
	db := newAvailabilityReads(t)
	if err := storage.StoreNativeReplay(db, f, nil); err != nil {
		t.Fatal(err)
	}
	view := chainview.NewRecords(protocol.Head{H: h, BlockID: common.Hash{1}}, testgenesis.Approved(t), nil, db, common.Hash{}, nil)
	q := AvailabilityRequest{Height: h}
	key := storage.InvalidCandidateKey(h)
	clear(db.gets)
	page, err := q.page(view)
	if err != nil || page.HasRawSignatures || page.Record.Height != h || db.gets[string(storage.ReplayKey(h))] != 1 || db.gets[string(key)] != 1 {
		t.Fatal("unsigned native discovery", page, err, db.gets)
	}
	encoded, err := f.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	want, err := protocol.HashNativeRecord(h, encoded)
	if err != nil || want == protocol.NativeRecordHash(f.Public().RecordHash()) || page.Record.RecordHash != want {
		t.Fatal("discovery must identify the complete penalty", err)
	}
	if err := db.Put(key, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.page(view); err == nil {
		t.Fatal("accepted damaged original")
	}
	if err := db.Delete(key); err != nil {
		t.Fatal(err)
	}
	if _, err := q.page(view); err == nil {
		t.Fatal("accepted unmarked gap")
	}
	if err := db.Put(storage.MissingCandidateKey(h), []byte{1}); err != nil {
		t.Fatal(err)
	}
	clear(db.gets)
	page, err = q.page(view)
	if err != nil || page.FirstReplay != 0 || page.Record.Height != 0 || db.gets[string(storage.ReplayKey(h))] != 0 {
		t.Fatal("served marked gap", page, err, db.gets)
	}
	view = chainview.NewRecords(protocol.Head{H: h + 2, BlockID: common.Hash{2}}, testgenesis.Approved(t), nil, db, common.Hash{}, nil)
	if first, err := view.FirstReplay(h + 2); err != nil || first != h+1 {
		t.Fatal("wrong suffix", first, err)
	}
}
