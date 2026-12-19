package da

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

func TestDecodeManifestFixedABI(t *testing.T) {
	vector, err := jsonfile.Read[struct {
		Manifest hexutil.Bytes
		BatchID  common.Hash
	}]("../spec/testvectors/da/accepted-range.json")
	if err != nil {
		t.Fatal(err)
	}
	m, err := DecodeManifest(vector.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	id, err := m.ID()
	if err != nil || id != vector.BatchID || len(vector.Manifest) != 320 {
		t.Fatal("canonical Manifest vector", id, err)
	}
	for _, input := range [][]byte{nil, vector.Manifest[:319], append(bytes.Clone(vector.Manifest), 0), append(bytes.Clone(vector.Manifest), make([]byte, 32)...)} {
		if _, err := DecodeManifest(input); err == nil {
			t.Fatal("accepted wrong Manifest length", len(input))
		}
	}
	for _, word := range []int{1, 3, 4, 8} {
		dirty := bytes.Clone(vector.Manifest)
		dirty[word*32] = 1
		if _, err := DecodeManifest(dirty); err == nil {
			t.Fatal("accepted dirty integer word", word)
		}
	}
}

func TestRecoverSharedSegment(t *testing.T) {
	v, err := jsonfile.Read[struct {
		Manifest    BatchManifest
		BlockDomain common.Hash
	}]("../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../spec/testvectors/da/segment/blob.bin")
	if err != nil {
		t.Fatal(err)
	}
	var blob kzg4844.Blob
	copy(blob[:], b)
	domain := protocol.BlockIDDomain(v.BlockDomain)
	records, err := RecoverBatch(v.Manifest, []kzg4844.Blob{blob}, domain)
	expected, readErr := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil || readErr != nil || len(records) != 1 {
		t.Fatal("independent replay record mismatch", err, readErr)
	}
	record, err := protocol.DecodeRecord(expected)
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := record.ReplayInputs()
	if err != nil || !reflect.DeepEqual(records[0], inputs) {
		t.Fatal("recovered unsigned replay differs from signed source", err)
	}
	plain, blobs, err := BuildBatch([][]byte{expected}, domain)
	if err != nil {
		t.Fatal(err)
	}
	got, err := RecoverBatch(plain, blobs, domain)
	if err != nil || !reflect.DeepEqual(got, records) || plain.ReplayCommitment != v.Manifest.ReplayCommitment {
		t.Fatal("NONE round trip", err)
	}
	if _, err := RecoverBatch(v.Manifest, []kzg4844.Blob{blob}, domain, func(uint64) (common.Hash, common.Hash) {
		return common.Hash{9}, record.Open.ExecutionProfile
	}); err == nil || !strings.Contains(err.Error(), "historical source profiles") {
		t.Fatalf("replay accepted Open outside its historical Profile: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*BatchManifest)
	}{
		{"parent", func(m *BatchManifest) { m.ParentBlockID[0] ^= 1 }},
		{"ordered obligations", func(m *BatchManifest) { m.AuthListCommitment[0] ^= 1 }},
		{"tail", func(m *BatchManifest) { m.LastBlockID[0] ^= 1 }},
		{"range", func(m *BatchManifest) { m.EndHeight++ }},
		{"carrier", func(m *BatchManifest) { m.BlobHashesRoot = common.Hash{1} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := v.Manifest
			tc.mutate(&m)
			if _, err := RecoverBatch(m, []kzg4844.Blob{blob}, domain); err == nil {
				t.Fatal("accepted altered manifest")
			}
		})
	}
	stream, err := Unpack([]kzg4844.Blob{blob}, int(v.Manifest.EncodedLength))
	if err != nil {
		t.Fatal(err)
	}

	stream = stream[4 : 4+binary.LittleEndian.Uint32(stream)]
	for _, tc := range []struct {
		name   string
		change func([]byte) []byte
	}{
		{"trailing empty frame", func(s []byte) []byte {
			s = append(s, 0x28, 0xb5, 0x2f, 0xfd, 0x20, 0, 1, 0, 0)
			binary.LittleEndian.PutUint64(s[14:], uint64(len(s)-segmentHeaderSize))
			return s
		}},
		{"expanded limit", func(s []byte) []byte { binary.LittleEndian.PutUint64(s[6:], MaxSegmentBytes+1); return s }},
		{"extra record", func(s []byte) []byte { binary.LittleEndian.PutUint32(s[2:], 2); return s }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := visitSegments(tc.change(bytes.Clone(stream)), MaxBatchBytes, func([]byte) error { return nil }); err == nil {
				t.Fatal("accepted bad framing")
			}
		})
	}
}

func TestDeadlineAndPreparedRestart(t *testing.T) {
	input, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(input)
	if err != nil {
		t.Fatal(err)
	}
	v, err := jsonfile.Read[struct {
		BlockDomain common.Hash
		Manifest    BatchManifest
	}]("../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "tasks")
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	settlement, domain := SettlementTarget{Profile: common.Hash{4}}, protocol.BlockIDDomain(v.BlockDomain)
	for _, tc := range []struct {
		name   string
		change func(*protocol.Record)
	}{
		{"uncommitted Open profile", func(r *protocol.Record) { r.Open.ProtocolProfile[0] ^= 1 }},
		{"uncommitted body", func(r *protocol.Record) { r.Body.ExecutionHash[0] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := *r
			tc.change(&changed)
			inputs, err := changed.ReplayInputs()
			if err != nil {
				t.Fatal(err)
			}
			if err := validateReplayContext(&inputs); err == nil {
				t.Fatal("accepted uncommitted record")
			}
		})
	}
	invalid := *r
	invalid.Open.Height++
	body, err := protocol.MarshalSSZ(&invalid)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.Collect(t.Context(), r.Open.Parent, settlement, domain, CollectionPolicy{Through: 1, MaxWait: time.Hour, Compress: true}, func(context.Context, uint64) ([]byte, error) { return body, nil })
	if err == nil {
		t.Fatal("accepted inconsistent record")
	}
	interrupted := errors.New("source interrupted")
	_, err = a.Collect(t.Context(), r.Open.Parent, settlement, domain, CollectionPolicy{Through: 2, MaxWait: time.Hour, Compress: true}, func(_ context.Context, h uint64) ([]byte, error) {
		if h == 1 {
			return input, nil
		}
		return nil, interrupted
	})
	if !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	var active collection
	b, err := a.db.Get([]byte(activeKey))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &active); err != nil {
		t.Fatal(err)
	}
	// Persist an elapsed original deadline, as when the builder was offline.
	active.Deadline = time.Now().Add(-time.Second)
	b, err = json.Marshal(active)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.db.Put([]byte(activeKey), b); err != nil {
		t.Fatal(err)
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	originalTarget := settlement
	settlement.Profile = common.Hash{9}
	p, err := a.Collect(t.Context(), r.Open.Parent, settlement, domain, CollectionPolicy{Through: 2, MaxWait: time.Hour, Compress: false}, func(context.Context, uint64) ([]byte, error) {
		t.Fatal("re-read source or extended deadline")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.CollectionStartedAt != active.First.UTC() || p.Manifest.EncodedLength >= uint64(len(input)) {
		t.Fatal("resumed collection used replacement codec policy")
	}
	tail := protocol.Head{H: 1, BlockID: v.Manifest.LastBlockID}
	installed := func(h uint64) (protocol.Head, error) {
		if h == 0 {
			return r.Open.Parent, nil
		}
		return tail, nil
	}
	got, err := a.CoveredHead(r.Open.Parent, settlement, domain, installed)
	if err != nil || got != tail {
		t.Fatal("frozen cover", got, err)
	}
	got, err = a.CoveredHead(r.Open.Parent, originalTarget, domain, installed)
	if err != nil || got != r.Open.Parent {
		t.Fatal("stale profile", got, err)
	}
	blobKey := binary.BigEndian.AppendUint32(objectKey('b', p.ID), 0)
	for _, tc := range []struct {
		name   string
		damage func() error
	}{
		{"missing blob", func() error { return a.db.Delete(blobKey) }},
		{"wrong carrier", func() error { return a.db.Put(blobKey, make([]byte, len(kzg4844.Blob{}))) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.damage(); err != nil {
				t.Fatal(err)
			}
			got, err = a.CoveredHead(r.Open.Parent, settlement, domain, installed)
			if err != nil || got != r.Open.Parent {
				t.Fatal("covered unusable blob", got, err)
			}
			repaired, err := a.Collect(t.Context(), r.Open.Parent, settlement, domain, CollectionPolicy{Through: 1, MaxWait: time.Minute, Compress: true}, func(context.Context, uint64) ([]byte, error) { return input, nil })
			if err != nil || repaired.ID != p.ID || repaired.PreparedAt != p.PreparedAt {
				t.Fatal("repair changed immutable task or timing", err)
			}
			got, err = a.CoveredHead(r.Open.Parent, settlement, domain, installed)
			if err != nil || got != tail {
				t.Fatal("failed to restore coverage", got, err)
			}

		})
	}
	if p.CollectionStartedAt.After(p.FinalizationStartedAt) || p.FinalizationDuration <= 0 || p.PreparedAt.Sub(p.FinalizationStartedAt) != p.FinalizationDuration {
		t.Fatal("incorrect collected and prepared timings", p)
	}
}

// Exercise a source boundary without introducing a second network profile.
// Collection receives installed records, so only structural commitments are needed here.
func TestCollectionSourceBoundary(t *testing.T) {
	raw, heads := mixedRecords(t)
	r, err := protocol.DecodeRecord(raw[2])
	if err != nil {
		t.Fatal(err)
	}
	source, execution := r.Open.ProtocolProfile, r.Open.ExecutionProfile
	r.Open.ProtocolProfile[0] ^= 1
	r.Body.OpenRoot, err = protocol.HashTreeRoot(&r.Open)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.BodyRoot, err = protocol.HashTreeRoot(&r.Body)
	if err != nil {
		t.Fatal(err)
	}
	raw[2], err = protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	v, err := jsonfile.Read[struct{ BlockDomain common.Hash }]("../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	schedule := func(h uint64) (common.Hash, common.Hash) {
		if h == 1 {
			return source, execution
		}
		return r.Open.ProtocolProfile, execution
	}
	p, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, protocol.BlockIDDomain(v.BlockDomain), CollectionPolicy{Through: 2, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }, schedule)
	if err != nil || p.Manifest.EndHeight != 1 {
		t.Fatal("collection crossed source boundary", p.Manifest.EndHeight, err)
	}
}

func TestPreparedCoverageAndBlockedSource(t *testing.T) {
	raw, heads := mixedRecords(t)
	v, err := jsonfile.Read[struct {
		BlockDomain common.Hash
		Manifest    BatchManifest
	}]("../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	domain := protocol.BlockIDDomain(v.BlockDomain)
	profile := SettlementTarget{Profile: common.Hash{4}}
	installed := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	interrupted := errors.New("interrupted after H2")
	_, err = a.Collect(t.Context(), heads[0], profile, domain, CollectionPolicy{Through: 3, MaxWait: time.Minute, Compress: true}, func(_ context.Context, h uint64) ([]byte, error) {
		if h == 3 {
			return nil, interrupted
		}
		return raw[h], nil
	})
	if !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	rejectShorterRequest := func() {
		t.Helper()
		_, err := a.Collect(t.Context(), heads[0], profile, domain, CollectionPolicy{Through: 1, MaxWait: time.Minute, Compress: true}, load)
		if err == nil || !strings.Contains(err.Error(), "exceeds requested end height 1") {
			t.Fatalf("range through H2 returned for H1: %v", err)
		}
	}
	rejectShorterRequest()
	first, err := a.Collect(t.Context(), heads[0], profile, domain, CollectionPolicy{Through: 2, MaxWait: time.Minute, Compress: true}, load)
	if err != nil {
		t.Fatal(err)
	}
	rejectShorterRequest()
	// The origin stalls after H3. Only the deadline can wake this load.
	_, err = a.Collect(t.Context(), heads[2], profile, domain, CollectionPolicy{Through: 4, MaxWait: 100 * time.Millisecond, Compress: true}, func(ctx context.Context, h uint64) ([]byte, error) {
		if h == 3 {
			return raw[3], nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ anchor, want uint64 }{{0, 3}, {1, 1}, {2, 3}} {
		got, err := a.CoveredHead(heads[tc.anchor], profile, domain, installed)
		if err != nil || got != heads[tc.want] {
			t.Fatalf("anchor %d: got %+v, %v", tc.anchor, got, err)
		}
	}
	again, err := a.Collect(t.Context(), heads[0], profile, domain, CollectionPolicy{Through: 4, MaxWait: time.Minute, Compress: false}, func(_ context.Context, h uint64) ([]byte, error) {
		if h != first.Manifest.EndHeight {
			t.Fatal("duplicate worker rebuilt a frozen prefix")
		}
		return raw[h], nil
	})
	if err != nil || again.ID != first.ID {
		t.Fatal("duplicate worker changed frozen bytes", err)
	}
	page, err := a.List(0)
	if err != nil || len(page.IDs) != 2 || page.IDs[0] != first.ID {
		t.Fatal("prepared handoff", page, err)
	}
	tail, err := a.List(page.Next)
	if err != nil || len(tail.IDs) != 0 {
		t.Fatal("repeated page", tail, err)
	}
	if err = a.db.Delete(taskSlot(1, profile)); err != nil {
		t.Fatal(err)
	}
	got, err := a.CoveredHead(heads[0], profile, domain, installed)
	if err != nil || got != heads[0] {
		t.Fatal("jumped missing batch", err)
	}
}

func TestPreparedTailReplanned(t *testing.T) {
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	var domain protocol.BlockIDDomain
	var settlement SettlementTarget
	policy := CollectionPolicy{Through: 1, MaxWait: time.Minute}
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	origin, err := a.Collect(t.Context(), heads[0], settlement, domain, policy, load)
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw[1])
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Time++
	raw[1], err = protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	next, err := a.Collect(t.Context(), heads[0], settlement, domain, policy, load)
	if err != nil || next.ID == origin.ID || next.Manifest.LastBlockID == origin.Manifest.LastBlockID {
		t.Fatal("stale tail reused", err)
	}
	if _, err := a.Get(origin.ID); err != nil {
		t.Fatal("discarded old frozen artifact", err)
	}
}

type failPreparedSync struct {
	ethdb.KeyValueStore
	trigger []byte
	failure error
}

func (db failPreparedSync) SyncKeyValue() error {
	triggered, err := db.Has(db.trigger)
	if err != nil {
		return err
	}
	if triggered {
		return db.failure
	}
	return db.KeyValueStore.SyncKeyValue()
}

func TestPreparedHandoffAfterInterruptedSync(t *testing.T) {
	raw, heads := mixedRecords(t)
	dir := t.TempDir()
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("freeze sync interrupted")
	a.db = failPreparedSync{a.db, []byte(sealingKey), failure}
	var domain protocol.BlockIDDomain
	_, err = a.Collect(t.Context(), heads[0], SettlementTarget{}, domain, CollectionPolicy{Through: 1, MaxWait: time.Minute, Compress: false}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
	if !errors.Is(err, failure) {
		t.Fatal("missing freeze failure", err)
	}
	if _, err := a.List(0); !errors.Is(err, failure) {
		t.Fatal("exposed handoff before sync", err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	page, err := a.List(0)
	if err != nil || len(page.IDs) != 0 {
		t.Fatal("incomplete freeze visible to read API", page, err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	page, err = a.List(0)
	if err != nil || len(page.IDs) != 1 {
		t.Fatal("missing durable freeze after restart", page, err)
	}
	p, err := a.Get(page.IDs[0])
	if err != nil || p.PreparedAt.IsZero() || p.FinalizationDuration <= 0 {
		t.Fatal("incomplete handoff timing", p, err)
	}
	witness, err := a.PreparedInput(p.ID, 1, SignatureInput)
	var retained protocol.SignatureSidecar
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.UnmarshalSSZ(&retained, witness); err != nil {
		t.Fatal(err)
	}
	carrier, err := a.Blob(p.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := Unpack([]kzg4844.Blob{carrier}, int(p.Manifest.EncodedLength))
	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(raw[1])
	if err != nil {
		t.Fatal(err)
	}
	sigs := record.RawSignatures()
	if len(retained.Signatures) != len(sigs) {
		t.Fatal("incomplete frozen sidecar after restart")
	}
	for i, signature := range sigs {
		if !bytes.Equal(retained.Signatures[i], signature) {
			t.Fatal("frozen signature changed after restart")
		}
		if bytes.Contains(stream, signature) {
			t.Fatal("proof witness signature leaked into the Blob payload")
		}
	}

	if err := a.verifyFrozen(p, domain); err != nil {
		t.Fatal(err)
	}
}

func TestReusedPreparedCustodyRequiresSync(t *testing.T) {
	raw, heads := mixedRecords(t)
	dir := t.TempDir()
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	policy := CollectionPolicy{Through: 1, MaxWait: time.Minute, ReadInstalled: load}
	collect := func(target SettlementTarget) (Prepared, error) {
		return a.Collect(t.Context(), heads[0], target, protocol.BlockIDDomain{}, policy, load)
	}
	first, err := collect(SettlementTarget{ChainID: "1"})
	if err != nil {
		t.Fatal(err)
	}
	second := SettlementTarget{ChainID: "2"}
	failure := errors.New("custody sync interrupted")
	a.db = failPreparedSync{a.db, taskSlot(1, second), failure}
	for attempt := range 2 {
		if _, err := collect(second); !errors.Is(err, failure) {
			t.Fatalf("attempt %d acknowledged a non-durable claim: %v", attempt+1, err)
		}
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	reused, err := collect(second)
	if err != nil || reused.ID != first.ID {
		t.Fatal("recover custody claim", err)
	}
}

func TestSoftBlobTargetUsesSealedTail(t *testing.T) {
	var batch batchStream
	// NONE overshoots one Blob by one byte. The next segment should fill the tail.
	full, err := batch.append(make([]byte, BlobCapacity+1-singleRecordPrefix-emptyCarrierOverhead), false)
	if err != nil || full || len(batch.stream)+emptyCarrierOverhead != BlobCapacity+1 {
		t.Fatal("premature seal after overshoot", full, len(batch.stream), err)
	}
	full, err = batch.append(make([]byte, BlobCapacity-1-singleRecordPrefix), false)
	if err != nil || !full || len(batch.stream)+emptyCarrierOverhead != 2*BlobCapacity {
		t.Fatal("expected two complete blobs", full, len(batch.stream), err)
	}
}

func mixedRecords(t testing.TB) (map[uint64][]byte, map[uint64]protocol.Head) {
	t.Helper()
	file, err := os.Open("../spec/testvectors/consensus-history.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gz.Close() }()
	reader := tar.NewReader(gz)
	raw := map[uint64][]byte{}
	heads := map[uint64]protocol.Head{}
	for {
		entry, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		height, err := strconv.ParseUint(strings.TrimSuffix(entry.Name, ".ssz"), 10, 64)
		if err != nil {
			continue
		}
		b, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(b)
		if err != nil {
			t.Fatal(err)
		}
		raw[height] = b
		heads[height-1] = r.Open.Parent
	}
	return raw, heads
}

// Measure the whole Prepared transition including segment seals, commitments,
// independent decode and the synced immutable task, on the same signed history.
func BenchmarkPreparedHistory(b *testing.B) {
	raw, heads := mixedRecords(b)
	tail, err := jsonfile.Read[protocol.Head]("../spec/testvectors/consensus-head.json")
	if err != nil {
		b.Fatal(err)
	}
	heads[tail.H] = tail
	v, err := jsonfile.Read[struct {
		BlockDomain common.Hash
		Manifest    BatchManifest
	}]("../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		compress bool
	}{{"NONE", false}, {"Zstd", true}} {
		b.Run(tc.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				a, err := OpenArchive(b.TempDir(), false)
				if err != nil {
					b.Fatal(err)
				}
				var input, encoded, blobs uint64
				head := heads[0]
				b.StartTimer()
				for head.H < tail.H {
					p, err := a.Collect(b.Context(), head, SettlementTarget{Profile: common.Hash{4}}, protocol.BlockIDDomain(v.BlockDomain), CollectionPolicy{Through: tail.H, MaxWait: time.Minute, Compress: tc.compress}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
					if err != nil {
						b.Fatal(err)
					}
					for h := p.Manifest.StartHeight; h <= p.Manifest.EndHeight; h++ {
						input += uint64(len(raw[h]) + 4)
					}
					encoded += p.Manifest.EncodedLength
					blobs += uint64(len(p.BlobVersionedHashes))
					head = heads[p.Manifest.EndHeight]
				}
				b.StopTimer()
				if err = a.Close(); err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(blobs), "blobs/op")
				b.ReportMetric(float64(input), "input-B/op")
				b.ReportMetric(float64(encoded), "encoded-B/op")
			}
		})
	}
}

func TestOptionalBatchReuseRespectsInstalledPrefix(t *testing.T) {
	raw, heads := mixedRecords(t)
	profile, err := jsonfile.Read[struct{ BlockIDDomain common.Hash }]("../genesis/profile.json")
	if err != nil {
		t.Fatal(err)
	}
	domain := protocol.BlockIDDomain(profile.BlockIDDomain)
	for _, tc := range []struct {
		name        string
		through     uint64
		shouldProbe bool
	}{
		{"shorter requested range", 1, false},
		{"frozen tail ahead of source", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := OpenArchive(t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			original := SettlementTarget{Profile: common.Hash{1}}
			first, err := a.Collect(t.Context(), heads[0], original, domain, CollectionPolicy{Through: 3, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) {
				return raw[h], nil
			})
			if err != nil || first.Manifest.EndHeight != 3 {
				t.Fatal("prepare original target", err)
			}
			probed := false
			policy := CollectionPolicy{Through: tc.through, MaxWait: time.Minute, ReadInstalled: func(_ context.Context, h uint64) ([]byte, error) {
				if h != 3 {
					t.Fatal("wrong reusable batch tail", h)
				}
				probed = true
				return nil, nil
			}}
			p, err := a.Collect(t.Context(), heads[0], SettlementTarget{Profile: common.Hash{2}}, domain, policy, func(_ context.Context, h uint64) ([]byte, error) {
				switch h {
				case 1:
					return raw[h], nil
				case 2:
					return nil, nil
				default:
					t.Fatal("collection waited for a different target's frozen tail")
					return nil, nil
				}
			})
			if err != nil || probed != tc.shouldProbe || p.Manifest.EndHeight != 1 {
				t.Fatalf("collect available prefix: H%d, probe=%t, err=%v", p.Manifest.EndHeight, probed, err)
			}
		})
	}
}

func TestCompetingAcceptedPrefixAndReorg(t *testing.T) {
	raw, heads := mixedRecords(t)
	vector, err := jsonfile.Read[struct {
		BlockDomain common.Hash
		Manifest    BatchManifest
	}]("../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	domain := protocol.BlockIDDomain(vector.BlockDomain)
	profile := SettlementTarget{Profile: common.Hash{4}}
	local := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	whole, err := a.Collect(t.Context(), heads[0], profile, domain, CollectionPolicy{Through: 3, MaxWait: time.Minute, Compress: true}, load)
	if err != nil {
		t.Fatal(err)
	}
	original, err := a.Blob(whole.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := a.CoveredHead(heads[1], profile, domain, local)
	if err != nil || cursor != heads[1] {
		t.Fatalf("overlap: %+v %v", cursor, err)
	}
	suffix, err := a.Collect(t.Context(), cursor, profile, domain, CollectionPolicy{Through: 3, MaxWait: time.Minute, Compress: true}, load)
	if err != nil {
		t.Fatal(err)
	}
	if suffix.ID == whole.ID || suffix.Manifest.StartHeight != 2 || suffix.Parent != heads[1] || suffix.Manifest.LastBlockID != whole.Manifest.LastBlockID {
		t.Fatal("incorrect replacement suffix")
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	for _, parent := range []uint64{1, 0} {
		cursor, err := a.CoveredHead(heads[parent], profile, domain, local)
		if err != nil || cursor != heads[3] {
			t.Fatalf("parent %d: %+v %v", parent, cursor, err)
		}
	}
	again, err := a.Blob(whole.ID, 0)
	if err != nil || again != original {
		t.Fatal("original frozen carrier changed", err)
	}
}

func TestCompressedHistorySoftEstimate(t *testing.T) {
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
	var b batchStream
	// Repeat the archived inputs until their uncompressed size crosses the soft target.
	for i := 0; b.total <= BlobCapacity*7/8; i++ {
		v := entries[fmt.Sprintf("%d.ssz", i%100+1)]
		if len(v) == 0 {
			t.Fatal(i)
		}
		r, err := protocol.DecodeRecord(v)
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := r.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		canonical, err := protocol.MarshalSSZ(&inputs)
		if err != nil {
			t.Fatal(err)
		}
		b.records = append(b.records, canonical)
		_, e := b.append(canonical, true)
		if e != nil {
			t.Fatal(e)
		}
		if len(b.stream) > 0 {
			t.Fatalf("premature reset at H%d", i)
		}
	}
	var sample segmentEncoder
	for _, raw := range b.records[:74] {
		if err := sample.append(raw, true); err != nil {
			t.Fatal(err)
		}
	}
	frame, err := sample.seal(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("H1-H74 calibration: %d input bytes, %d encoded bytes", sample.raw.Len(), len(frame)-segmentHeaderSize)
	if err := b.seal(); err != nil {
		t.Fatal(err)
	}
	if len(b.stream) >= BlobCapacity*7/8 || b.total <= BlobCapacity*7/8 {
		t.Fatalf("invalid calibration input: raw %d sealed %d", b.total, len(b.stream))
	}
}

func TestLowCompressionBlobBoundary(t *testing.T) {
	// Give the encoder enough entropy to exercise actual emitted blocks and NONE fallback.
	rng := rand.NewChaCha8([32]byte{42})
	raw := make([]byte, 128<<10)
	_, _ = rng.Read(raw)
	// Exactly one emitted block leaves the empty last block header and checksum on Close.
	var frame segmentEncoder
	if err := frame.append(raw[4:], true); err != nil {
		t.Fatal(err)
	}
	emitted := frame.compressed.Len()
	if err := frame.writer.Close(); err != nil {
		t.Fatal(err)
	}
	if emitted == 0 || frame.compressed.Len()-emitted != 7 {
		t.Fatal("streaming frame close overhead", frame.compressed.Len()-emitted)
	}
	var b batchStream
	full, err := b.append(raw, true)
	if err != nil || full || len(b.stream) != singleRecordPrefix+len(raw) || binary.LittleEndian.Uint16(b.stream) != codecNone {
		t.Fatalf("first segment: %d bytes, full=%t, %v", len(b.stream), full, err)
	}
	tail := make([]byte, 2*BlobCapacity-len(b.stream)-singleRecordPrefix-emptyCarrierOverhead)
	_, _ = rng.Read(tail)
	full, err = b.append(tail, true)
	if err != nil || !full || len(b.stream)+emptyCarrierOverhead != 2*BlobCapacity || binary.LittleEndian.Uint16(b.stream[singleRecordPrefix+len(raw):]) != codecNone {
		t.Fatalf("second segment: %d bytes, full=%t, %v", len(b.stream), full, err)
	}
}

func TestPreparedInputRepairAndReuse(t *testing.T) {
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	var domain protocol.BlockIDDomain
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	collect := func(t *testing.T, target SettlementTarget) Prepared {
		t.Helper()
		p, err := a.Collect(t.Context(), heads[0], target, domain, CollectionPolicy{Through: 1, MaxWait: time.Minute}, load)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := collect(t, SettlementTarget{})
	first, err := a.PreparedInput(p.ID, 1, SignatureInput)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := a.db.Get(proverInputRef(p.ID, 1, SignatureInput))
	if err != nil {
		t.Fatal(err)
	}
	key := objectKey('o', common.Hash(ref))
	for _, damage := range []string{"missing", "corrupt"} {
		t.Run(damage, func(t *testing.T) {
			if damage == "missing" {
				err = a.db.Delete(key)
			} else {
				err = a.db.Put(key, []byte("corrupt"))
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := a.verifyFrozen(p, domain); !errors.Is(err, errUnusableArtifact) {
				t.Fatalf("incomplete prover inputs advertised as reusable: %v", err)
			}
			if next := collect(t, SettlementTarget{}); next.ID != p.ID {
				t.Fatal("repair changed BatchID")
			}
			got, err := a.PreparedInput(p.ID, 1, SignatureInput)
			if err != nil || !bytes.Equal(got, first) {
				t.Fatal("repair changed frozen bytes", err)
			}
		})
	}
	r, err := protocol.DecodeRecord(raw[1])
	if err != nil {
		t.Fatal(err)
	}
	r.Signature = append(bytes.Clone(r.Signature), 1)
	raw[1], err = protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	next := collect(t, SettlementTarget{ChainID: "another destination"})
	got, err := a.PreparedInput(next.ID, 1, SignatureInput)
	if err != nil || next.ID != p.ID || !bytes.Equal(got, first) {
		t.Fatal("refreezing the same BatchID replaced an immutable input", err)
	}
	if err := a.db.Delete(proverInputRef(p.ID, 1, SignatureInput)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.PreparedInput(p.ID, 1, SignatureInput); !errors.Is(err, errUnusableArtifact) {
		t.Fatalf("lost witness reported as an unknown height: %v", err)
	}
	if _, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, domain, CollectionPolicy{Through: 1, MaxWait: time.Minute}, load); !errors.Is(err, errUnusableArtifact) {
		t.Fatalf("replaced lost signature pin with an unconfirmed alternative: %v", err)
	}
}

func TestPreparedSignatureRetirement(t *testing.T) {
	raw, heads := mixedRecords(t)
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	installed := func(h uint64) (protocol.ReplayRecord, error) {
		r, e := protocol.DecodeRecord(raw[h])
		if e != nil {
			return protocol.ReplayRecord{}, e
		}
		return r.ReplayInputs()
	}
	dir := t.TempDir()
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	fixture, err := jsonfile.Read[struct{ BlockDomain common.Hash }]("../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	domain := protocol.BlockIDDomain(fixture.BlockDomain)
	target := SettlementTarget{ChainID: "1"}
	second := SettlementTarget{ChainID: "2"}
	collect := func(end uint64, target SettlementTarget) Prepared {
		p, err := a.Collect(t.Context(), heads[0], target, domain, CollectionPolicy{Through: end, MaxWait: time.Minute}, load)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := collect(1, target)
	duplicate := collect(1, second)
	// Distinct boundaries reuse the first height's content object.
	third := SettlementTarget{ChainID: "3"}
	longer := collect(2, third)
	if duplicate.ID != first.ID || longer.ID == first.ID {
		t.Fatal("fixture task identities")
	}
	coverage := RecoveryCoverage{manifest: longer.Manifest, accepted: common.Hash{7}, domains: [2]string{"a", "b"}}
	release := func(p Prepared, target SettlementTarget) error {
		return a.ReleasePreparedSignatures(t.Context(), p.ID, target, coverage, installed)
	}
	wrong := func(h uint64) (protocol.ReplayRecord, error) { r, e := installed(h); r.Header.Time++; return r, e }
	if err := a.ReleasePreparedSignatures(t.Context(), first.ID, target, coverage, wrong); err == nil {
		t.Fatal("released unrelated history")
	}
	if err := a.ReleasePreparedSignatures(t.Context(), first.ID, target, RecoveryCoverage{}, installed); err == nil {
		t.Fatal("released without finalized coverage")
	}
	owner := common.Hash{9}
	if err := a.SetPreparedWitnessPin(first.ID, owner, true); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := release(first, target); err == nil {
		t.Fatal("external pin lost across restart")
	}
	if err := a.SetPreparedWitnessPin(first.ID, owner, false); err != nil {
		t.Fatal(err)
	}
	if err := release(first, target); err != nil {
		t.Fatal(err)
	}
	if _, err := a.PreparedInput(first.ID, 1, SignatureInput); err != nil {
		t.Fatal("other target lost witness", err)
	}
	if err := release(first, second); err != nil {
		t.Fatal(err)
	}
	if _, err := a.PreparedInput(first.ID, 1, SignatureInput); !errors.Is(err, ErrPreparedInputReleased) {
		t.Fatal("completed Batch still serves witness", err)
	}
	if _, err := a.PreparedInput(longer.ID, 1, SignatureInput); err != nil {
		t.Fatal("other Batch lost its shared witness", err)
	}
	ref, err := a.db.Get(proverInputRef(longer.ID, 1, SignatureInput))
	if err != nil {
		t.Fatal(err)
	}
	if err := release(longer, third); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := release(longer, third); err != nil {
		t.Fatal("retry", err)
	}
	if ok, err := a.db.Has(objectKey('o', common.Hash(ref))); err != nil || ok {
		t.Fatal("orphaned shared signature", err)
	}
	for _, kind := range []ProverInputKind{ReplayInput, SignerKeysInput} {
		if _, err := a.PreparedInput(longer.ID, 1, kind); err != nil {
			t.Fatal(kind, err)
		}
	}
	if _, err := a.Blob(longer.ID, 0); err != nil {
		t.Fatal(err)
	}
}
