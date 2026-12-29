package da

import (
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

// Use the frozen store and its public recovery entry separately. The physical
// size includes the database log and is not a count of unique logical inputs.
func TestPreparedCandidateResources(t *testing.T) {
	for _, tc := range []struct {
		name      string
		end       uint64
		predicate uint8
	}{
		{"TestMaximumEvidenceRecord", 4, 1},
		{"TestInvalidKeyReveal", 3, 3},
		{"TestInvalidTransactionReveal", 2, 6},
	} {
		records := testarchive.Records(t, "../spec/testvectors/requests/"+tc.name+".json")
		first, err := protocol.DecodeRecord(records[0])
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(records[tc.end-1])
		if err != nil || r.Decision.Predicate != tc.predicate {
			t.Fatal(tc, err)
		}
		for _, compress := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{true: "/Zstd", false: "/NONE"}[compress], func(t *testing.T) {
				dir := t.TempDir()
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				a, err := OpenArchive(dir, false)
				check(err)
				start := time.Now()
				p, err := a.Collect(t.Context(), first.Open.Parent, SettlementTarget{}, v1Schedule, CollectionPolicy{Opening: testda.PublishedOpening, Through: tc.end, MaxWait: time.Minute, Compress: compress}, func(_ context.Context, h uint64) ([]byte, error) { return records[h-1], nil })
				check(err)
				collect := time.Since(start)
				if p.Manifest.EndHeight != tc.end {
					t.Fatal("unexpected split")
				}
				check(a.Close())
				var disk int64
				check(filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
					if err != nil || d.IsDir() {
						return err
					}
					info, err := d.Info()
					if err == nil {
						disk += info.Size()
					}
					return err
				}))
				a, err = OpenArchive(dir, true)
				check(err)
				defer func() { _ = a.Close() }()
				blobs := make([]kzg4844.Blob, len(p.BlobVersionedHashes))
				for i := range blobs {
					blobs[i], err = a.Blob(p.ID, uint32(i))
					check(err)
				}
				o, err := a.PreparedOpening(p.ID)
				check(err)
				start = time.Now()
				public, err := RecoverIndexedBatch(p.Manifest, blobs, p.BlobVersionedHashes, v1Schedule, o.ParentPublishedAnchorRoot)
				check(err)
				recovery := time.Since(start)
				last := public[len(public)-1]
				start = time.Now()
				original, err := a.PreparedInput(p.ID, tc.end, InvalidCandidateInput)
				check(err)
				read := time.Since(start)
				start = time.Now()
				full, err := last.OpenNative(original)
				check(err)
				verify := time.Since(start)
				if last.Kind() != protocol.InvalidPayload || (last.TailLen() == 0) != (tc.predicate == 1) || !full.EqualOriginal(r.OriginalInput) {
					t.Fatal("wrong projection or private object")
				}
				stream, err := Unpack(blobs, int(p.Manifest.EncodedLength))
				check(err)
				le := binary.LittleEndian
				n := le.Uint32(stream)
				dict := len(stream) - 4 - int(n)
				q, expanded, segments := 4+dict, 4+dict, 0
				for body := stream[4 : 4+n]; len(body) > 0; segments++ {
					q += int(le.Uint64(body[6:14]))
					body = body[22+le.Uint64(body[14:22]):]
				}
				for _, item := range public {
					expanded += 4 + item.ExpandedSize()
				}
				t.Logf("L=%d Q=%d R=%d segments=%d dictionary=%d blobs=%d p=%d n=%d original=%d disk=%d collect=%s recover=%s read=%s verify=%s", len(stream), q, expanded, segments, dict, len(blobs), last.SizeSSZ(), full.SizeSSZ(), len(original), disk, collect, recovery, read, verify)
			})
		}
	}
}

type preparedReads struct {
	ethdb.KeyValueStore
	reads map[string]int
}

func (d preparedReads) Get(key []byte) ([]byte, error) {
	d.reads[string(key)]++
	return d.KeyValueStore.Get(key)
}

func frozenPenalties(t testing.TB) (*Archive, Prepared, [2]protocol.PublicReplay, [2][]byte) {
	t.Helper()
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	p, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, CollectionPolicy{Opening: testda.PublishedOpening, Through: 5, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
	if err != nil || p.Manifest.EndHeight != 5 {
		t.Fatal(err)
	}
	var public [2]protocol.PublicReplay
	var expected [2][]byte
	for i, h := range []uint64{3, 5} {
		r, e := protocol.DecodeRecord(raw[h])
		if e != nil {
			t.Fatal(e)
		}
		expected[i] = r.OriginalInput
		public[i], e = r.PublicReplay()
		if e != nil {
			t.Fatal(e)
		}
	}

	return a, p, public, expected
}

func TestPreparedNativeReplayReads(t *testing.T) {
	a, p, public, expected := frozenPenalties(t)
	objects := make(map[uint64]string)
	for _, input := range public {
		h := input.Header().Height
		ref, err := a.db.Get(proverInputRef(p.ID, h, InvalidCandidateInput))
		if err != nil || len(ref) != common.HashLength {
			t.Fatal("missing candidate reference", h, err)
		}
		objects[h] = string(objectKey('o', common.Hash(ref)))
	}
	d := preparedReads{a.db, make(map[string]int)}
	a.db = d
	a.replayHashes.Remove(p.ID)
	for _, cold := range []bool{true, false} {
		clear(d.reads)
		for i, r := range public {
			f, err := a.PreparedNativeReplay(p.ID, r)
			if err != nil || !f.EqualOriginal(expected[i]) || !f.Public().Equal(r) {
				t.Fatal("wrong frozen input", err)
			}
		}
		for h := uint64(1); h <= 5; h++ {
			pub, private := 0, 0
			if cold {
				pub = 1
			}
			if h == 3 || h == 5 {
				pub++
				private++
			}
			if cold && h == 3 {
				pub--
			} // The first requested record also authenticates its Manifest slot.
			got := d.reads[string(proverInputRef(p.ID, h, ReplayInput))]
			orig := d.reads[string(proverInputRef(p.ID, h, InvalidCandidateInput))]
			if key, ok := objects[h]; ok && d.reads[key] != private {
				t.Fatalf("cold=%v H%d original object reads=%d want %d", cold, h, d.reads[key], private)
			}
			if got != pub || orig != private {
				t.Fatalf("cold=%v H%d replay=%d want %d original=%d want %d", cold, h, got, pub, orig, private)
			}
		}
	}
	// A valid but unrelated decision for H3 must not select the private object.
	other := public[0].Header()
	other.Time++
	changed, _, err := protocol.ReconstructPublicReplay(other, public[0].Body(), public[0].AppendTail(nil))
	if err != nil {
		t.Fatal(err)
	}
	clear(d.reads)
	if _, err := a.PreparedNativeReplay(p.ID, changed); !errors.Is(err, errUnusableArtifact) || d.reads[string(proverInputRef(p.ID, 3, InvalidCandidateInput))] != 0 || d.reads[objects[3]] != 0 {
		t.Fatal("unbound private read", err)
	}
}

// Measure a two-penalty export with the Manifest cache empty or already warm.
func BenchmarkReplaySeparationPrepared(b *testing.B) {
	a, p, public, expected := frozenPenalties(b)
	var err error
	for _, mode := range []string{"cold", "warm"} {
		b.Run(mode, func(b *testing.B) {
			var got [2]protocol.NativeReplay
			for b.Loop() {
				if mode == "cold" {
					a.replayHashes.Remove(p.ID)
				}
				for i, r := range public {
					got[i], err = a.PreparedNativeReplay(p.ID, r)
					if err != nil {
						b.Fatal(err)
					}
				}
			}
			for i, f := range got {
				if !f.EqualOriginal(expected[i]) {
					b.Fatal("wrong frozen original")
				}
			}
		})
	}
}
