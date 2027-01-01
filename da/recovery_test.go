package da

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/mldsa"
	cryptorand "crypto/rand"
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
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/klauspost/compress/zstd"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

var v1Schedule, _ = protocol.NewSchedule(1, 0, nil)

func TestDecodeManifestFixedABI(t *testing.T) {
	vector, err := jsonfile.Read[struct {
		Manifest hexutil.Bytes
		BatchID  common.Hash
	}]("../spec/testvectors/da/current-range.json")
	if err != nil {
		t.Fatal(err)
	}
	m, err := DecodeManifest(vector.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	id, err := m.ID()
	if err != nil || id != vector.BatchID || len(vector.Manifest) != 256 {
		t.Fatal("canonical Manifest vector", id, err)
	}
	if _, err := DecodeManifest(nil); err == nil {
		t.Fatal("accepted empty manifest")
	}
	for i := 32; i < 52; i++ {
		dirty := bytes.Clone(vector.Manifest)
		dirty[i] = 1
		if _, err := DecodeManifest(dirty); err == nil {
			t.Fatal("accepted nonzero uint96 padding at byte", i)
		}
	}
}

func TestManifestABI(t *testing.T) {
	type changed struct {
		Reason string
		ABI    hexutil.Bytes
	}
	v, err := jsonfile.Read[struct {
		Cases []struct {
			Name               string
			Manifest           BatchManifest
			ABI                hexutil.Bytes
			MetadataCommitment common.Hash
			BatchID            common.Hash
		}
		Malformed, Reordered []changed
	}]("../spec/testvectors/da/manifest-abi.json")
	if err != nil {
		t.Fatal(err)
	}
	var patternID common.Hash
	for _, c := range v.Cases {
		raw, err := c.Manifest.ABIEncode()
		if err != nil || !bytes.Equal(raw, c.ABI) {
			t.Fatalf("%s: ABI mismatch %x %v", c.Name, raw, err)
		}
		got, err := DecodeManifest(c.ABI)
		if err != nil || got != c.Manifest {
			t.Fatalf("%s: manifest mismatch %+v %v", c.Name, got, err)
		}
		if metadata, err := got.MetadataCommitment(); err != nil || metadata != c.MetadataCommitment {
			t.Fatalf("%s: wrong metadata commitment %s %v", c.Name, metadata, err)
		}
		id, err := got.ID()
		if err != nil || id != c.BatchID {
			t.Fatalf("%s: BatchID mismatch %s %v", c.Name, id, err)
		}
		if c.Name == "pattern" {
			patternID = id
		}
	}
	if patternID == (common.Hash{}) {
		t.Fatal("missing asymmetric pattern case")
	}
	for _, c := range v.Malformed {
		if _, err := DecodeManifest(c.ABI); err == nil {
			t.Fatal("accepted", c.Reason)
		}
	}
	// Swapped fields can still form a valid tuple, but must not authenticate
	// the original batch.
	for _, c := range v.Reordered {
		got, err := DecodeManifest(c.ABI)
		if err != nil {
			continue
		}
		if id, err := got.ID(); err != nil || id == patternID {
			t.Fatal(c.Reason, id, err)
		}
	}
}

func TestRecoverSharedSegment(t *testing.T) {
	v, err := jsonfile.Read[struct {
		Manifest BatchManifest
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
	records, err := RecoverBatch(v.Manifest, []kzg4844.Blob{blob}, v1Schedule)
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
	plain, blobs, err := BuildBatch([][]byte{expected}, v1Schedule)
	if err != nil {
		t.Fatal(err)
	}
	got, err := RecoverBatch(plain, blobs, v1Schedule)
	if err != nil || !reflect.DeepEqual(got, records) || plain.ReplayCommitment != v.Manifest.ReplayCommitment {
		t.Fatal("NONE round trip", err)
	}
	other, _ := protocol.NewSchedule(1, 0, []protocol.ProtocolUpgrade{{Timestamp: record.Open.ExecutionTime, Version: 2}})
	if _, err := RecoverBatch(v.Manifest, []kzg4844.Blob{blob}, other); err == nil || !strings.Contains(err.Error(), "unsupported protocol version") {
		t.Fatalf("replay accepted Open outside historical schedule: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*BatchManifest)
	}{
		{"start time", func(m *BatchManifest) { m.StartExecutionTime++ }},
		{"end time", func(m *BatchManifest) { m.EndExecutionTime++ }},
		{"parent", func(m *BatchManifest) { m.ParentBlockID[0] ^= 1 }},
		{"ordered obligations", func(m *BatchManifest) { m.AuthListCommitment[0] ^= 1 }},
		{"tail", func(m *BatchManifest) { m.LastBlockID[0] ^= 1 }},
		{"range", func(m *BatchManifest) { m.EndHeight++ }},
		{"carrier", func(m *BatchManifest) { m.BlobHashesRoot = common.Hash{1} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := v.Manifest
			tc.mutate(&m)
			if _, err := RecoverBatch(m, []kzg4844.Blob{blob}, v1Schedule); err == nil {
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
			if err := visitCompactSegments(tc.change(bytes.Clone(stream)), MaxBatchBytes, func([]byte, int, bool) error { return nil }); err == nil {
				t.Fatal("accepted bad framing")
			}
		})
	}
}

type expireOnSeal struct {
	io.Writer
	active *collection
}

func (w expireOnSeal) Write(p []byte) (int, error) {
	if w.active.End == 1 {
		w.active.Deadline = w.active.First
	}
	return w.Writer.Write(p)
}

func TestDeadlineAtAdmission(t *testing.T) {
	t.Run("read", func(t *testing.T) { checkAdmissionDeadline(t, false) })
	t.Run("preflight", func(t *testing.T) { checkAdmissionDeadline(t, true) })
}

func checkAdmissionDeadline(t *testing.T, expireDuringPreflight bool) {
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	active := collection{Parent: heads[0], Compress: true}
	batch := batchStream{previous: replayLink{parent: active.Parent}}
	if expireDuringPreflight {
		// Synchronous output lets the deadline pass while H2 admission seals H1.
		out := expireOnSeal{&batch.segment.compressed, &active}
		batch.segment.writer, err = zstd.NewWriter(out, zstd.WithEncoderConcurrency(1))
		if err != nil {
			t.Fatal(err)
		}
	}
	policy := CollectionPolicy{Through: 2, MaxWait: time.Minute}
	err = batch.collect(t.Context(), a, &active, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
		if h == 2 {
			if d, ok := ctx.Deadline(); !ok || !d.Equal(active.Deadline) || ctx.Err() != nil || active.expired() {
				t.Fatal("expected a live read at the original deadline")
			}
			if expireDuringPreflight {
				batch.segmentExpanded = MaxSegmentBytes
			} else {
				active.Deadline = active.First
			}
		}
		return raw[h], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !active.Deadline.Equal(active.First) {
		t.Fatal("did not reach the cutoff")
	}
	m, err := batch.finish(heads[0], 1)
	if err != nil || m.LastBlockID != heads[1].BlockID || active.End != 1 {
		t.Errorf("admitted H%d after cutoff: %v", active.End, err)
	}
	policy.Through = 1
	p, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, policy, func(context.Context, uint64) ([]byte, error) {
		t.Fatal("reloaded the durable prefix")
		return nil, nil
	})
	if err != nil || p.Manifest.EndHeight != 1 {
		t.Fatal("durable prefix crossed the cutoff", err)
	}
	policy.Through = 2
	next, err := a.Collect(t.Context(), heads[1], SettlementTarget{}, v1Schedule, policy, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
	if err != nil || next.Manifest.StartHeight != 2 || next.Manifest.LastBlockID != heads[2].BlockID {
		t.Fatal("next collection lost H2", err)
	}
}

// Model a restart at the original cutoff without waiting on a wall clock.
func expirePending(t *testing.T, a *Archive) collection {
	t.Helper()
	active, err := a.pendingCollection()
	if err != nil || active.First.IsZero() {
		t.Fatal("missing durable prefix", err)
	}
	active.Deadline = active.First
	data, err := json.Marshal(active)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.Put([]byte(activeKey), data); err != nil {
		t.Fatal(err)
	}
	return active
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
		Manifest BatchManifest
	}]("../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "tasks")
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	settlement := SettlementTarget{Instance: common.Hash{4}}
	for _, tc := range []struct {
		name   string
		change func(*protocol.Record)
	}{
		{"uncommitted Open version", func(r *protocol.Record) { r.Open.ProtocolVersion++ }},
		{"uncommitted body", func(r *protocol.Record) { r.Winner.Bid.ExecutionHash[0] ^= 1 }},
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
	_, err = a.Collect(t.Context(), r.Open.Parent, settlement, v1Schedule, CollectionPolicy{Through: 1, MaxWait: time.Hour, Compress: true}, func(context.Context, uint64) ([]byte, error) { return body, nil })
	if err == nil {
		t.Fatal("accepted inconsistent record")
	}
	interrupted := errors.New("source interrupted")
	_, err = a.Collect(t.Context(), r.Open.Parent, settlement, v1Schedule, CollectionPolicy{Through: 2, MaxWait: time.Hour, Compress: true}, func(_ context.Context, h uint64) ([]byte, error) {
		if h == 1 {
			return input, nil
		}
		return nil, interrupted
	})
	if !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	active := expirePending(t, a)
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	originalTarget := settlement
	settlement.Instance = common.Hash{9}
	p, err := a.Collect(t.Context(), r.Open.Parent, settlement, v1Schedule, CollectionPolicy{Through: 2, MaxWait: time.Hour, Compress: false}, func(context.Context, uint64) ([]byte, error) {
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
	got, err := a.CoveredHead(r.Open.Parent, settlement, v1Schedule, installed)
	if err != nil || got != tail {
		t.Fatal("frozen cover", got, err)
	}
	got, err = a.CoveredHead(r.Open.Parent, originalTarget, v1Schedule, installed)
	if err != nil || got != r.Open.Parent {
		t.Fatal("stale target", got, err)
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
			got, err = a.CoveredHead(r.Open.Parent, settlement, v1Schedule, installed)
			if err != nil || got != r.Open.Parent {
				t.Fatal("covered unusable blob", got, err)
			}
			repaired, err := a.Collect(t.Context(), r.Open.Parent, settlement, v1Schedule, CollectionPolicy{Through: 1, MaxWait: time.Minute, Compress: true}, func(context.Context, uint64) ([]byte, error) { return input, nil })
			if err != nil || repaired.ID != p.ID || repaired.PreparedAt != p.PreparedAt {
				t.Fatal("repair changed immutable task or timing", err)
			}
			got, err = a.CoveredHead(r.Open.Parent, settlement, v1Schedule, installed)
			if err != nil || got != tail {
				t.Fatal("failed to restore coverage", got, err)
			}

		})
	}
	if p.CollectionStartedAt.After(p.FinalizationStartedAt) || p.FinalizationDuration <= 0 || p.PreparedAt.Sub(p.FinalizationStartedAt) != p.FinalizationDuration {
		t.Fatal("incorrect collected and prepared timings", p)
	}
}

func TestSummarizeReplayRangeBounds(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	cases := compactVectors(t).CandidateLimits
	if len(cases) != 4 {
		t.Fatalf("got %d candidate limit cases", len(cases))
	}
	for _, tc := range cases {
		limit := tc.Limit
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		r.Open.MaxCandidateBytes = limit
		testda.RecommitRecord(t, r)
		wire, err := r.MarshalSSZ()
		if err != nil {
			t.Fatal(err)
		}
		load := func(uint64) (protocol.ReplayRecord, error) { return r.ReplayInputs() }
		summary, err := SummarizeReplayRange(1, 1, load, v1Schedule)
		m, _, buildErr := BuildBatch([][]byte{wire}, v1Schedule)
		if tc.Valid {
			if err != nil || buildErr != nil || m.CheckReplayCommitments(summary) != nil {
				t.Errorf("valid limit %d: summary %v, build %v", limit, err, buildErr)
			}
		} else if err == nil || !strings.Contains(err.Error(), "candidate byte limit outside protocol bounds") || !errors.Is(buildErr, errCompact) {
			t.Errorf("invalid limit %d: summary %v, build %v", limit, err, buildErr)
		}
	}
	if _, err := SummarizeReplayRange(2, 2, func(uint64) (protocol.ReplayRecord, error) {
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			return protocol.ReplayRecord{}, err
		}
		return r.ReplayInputs()
	}, v1Schedule); err == nil {
		t.Error("accepted H1 for a requested H2 range")
	}
}

func TestCollectionRejectsWrongSignerKeysBeforePersistence(t *testing.T) {
	auction, heads := mixedRecords(t)
	mixed := testarchive.Records(t, "../spec/testvectors/production/mixed.json")
	for _, role := range []string{"sequencer", "validator", "swapped", "validator only"} {
		t.Run(role, func(t *testing.T) {
			raw, parent, count := auction, heads[0], 2
			if role == "validator only" {
				raw = map[uint64][]byte{1: mixed[0], 2: mixed[1]}
				first, err := protocol.DecodeRecord(raw[1])
				if err != nil {
					t.Fatal(err)
				}
				parent, count = first.BuildContext().Parent, 1
			}
			r, err := protocol.DecodeRecord(bytes.Clone(raw[2]))
			if err != nil || len(r.SignerKeys) != count {
				t.Fatal("unexpected signer count at H2", err)
			}
			keys := r.SignerKeys
			switch role {
			case "sequencer":
				keys[0] = keys[1]
			case "validator":
				keys[1] = keys[0]
			case "validator only":
				keys[0].PublicKey[0] ^= 1
			case "swapped":
				keys[0], keys[1] = keys[1], keys[0]
			}
			bad, err := protocol.MarshalSSZ(r)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			a, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			policy := CollectionPolicy{Through: 2, MaxWait: time.Minute}
			var deadline time.Time
			_, err = a.Collect(t.Context(), parent, SettlementTarget{}, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
				if h == 2 {
					deadline, _ = ctx.Deadline()
					return bad, nil
				}
				return raw[h], nil
			})
			if err == nil || !strings.Contains(err.Error(), "H2") || !strings.Contains(err.Error(), "signer") {
				t.Errorf("missing H2 signer diagnosis: %v", err)
			}
			if pending, err := a.pendingCollection(); err != nil || pending.End != 1 || !pending.Deadline.Equal(deadline) {
				t.Errorf("invalid witness changed progress: H%d, deadline %v, %v", pending.End, pending.Deadline, err)
			}
			for _, key := range [][]byte{recordKey(2), []byte(sealingKey)} {
				if found, err := a.db.Has(key); err != nil || found {
					t.Errorf("persisted %x: %v", key, err)
				}
			}
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			a, err = OpenArchive(dir, false)
			if err != nil {
				t.Fatal("cannot reopen after correcting source", err)
			}
			defer func() { _ = a.Close() }()
			p, err := a.Collect(t.Context(), parent, SettlementTarget{}, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
				if end, ok := ctx.Deadline(); !ok || !end.Equal(deadline) || h != 2 {
					t.Fatal("lost H1 or its deadline", h, end)
				}
				return raw[h], nil
			})
			if err != nil || p.Manifest.EndHeight != 2 {
				t.Fatal("retry with correct keys", err)
			}
			if _, err := a.PreparedInput(p.ID, 2, SignerKeysInput); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An unsupported future version seals an installed prefix before the first new Open.
// Collection receives installed records, so only structural commitments are needed here.
func TestCollectionSourceBoundary(t *testing.T) {
	raw, heads := mixedRecords(t)
	r, err := protocol.DecodeRecord(raw[2])
	if err != nil {
		t.Fatal(err)
	}

	r.Open.ProtocolVersion++
	r.Open.Pacing++ // Successor encoding rules may differ from V1.
	testda.RecommitRecord(t, r)
	raw[2], err = protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	schedule, err := protocol.NewSchedule(1, 0, []protocol.ProtocolUpgrade{{Timestamp: r.Open.ExecutionTime, Version: 2}})
	if err != nil {
		t.Fatal(err)
	}
	// Even a committed successor declaration must extend the derived parent.
	bad := *r
	bad.Open.Parent.ConsensusRoot[0] ^= 1
	testda.RecommitRecord(t, &bad)
	broken, err := protocol.MarshalSSZ(&bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, schedule, CollectionPolicy{Through: 2, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) {
		if h == 2 {
			return broken, nil
		}
		return raw[h], nil
	}); err == nil || err.Error() != "discontinuous compact parent" {
		t.Fatalf("accepted an unrelated parent at activation: %v", err)
	}
	p, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, schedule, CollectionPolicy{Through: 2, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
	if err != nil || p.Manifest.EndHeight != 1 || p.Manifest.StartExecutionTime != p.Manifest.EndExecutionTime || p.Manifest.EndExecutionTime >= r.Open.ExecutionTime {
		t.Fatal("collection crossed source boundary", p.Manifest, err)
	}
	if _, err := a.Collect(t.Context(), heads[1], SettlementTarget{}, schedule, CollectionPolicy{Through: 2, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }); err == nil || !strings.Contains(err.Error(), "unsupported protocol version") {
		t.Fatal("unsupported first record did not stop the next batch", err)
	}
}

func upgradeFixture(t *testing.T) (*protocol.Record, protocol.Schedule) {
	t.Helper()
	rules := protocol.V1Rules()
	rules.Enrollment = protocol.NoNewBindings()
	schedule, err := protocol.NewSchedule(1, 998, []protocol.ProtocolUpgrade{{Timestamp: 1000, Version: 2}},
		protocol.RuleTransition{From: 1, To: 2, Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	base, err := protocol.DecodeRecord(wire)
	if err != nil {
		t.Fatal(err)
	}
	return base, schedule
}

func TestExecutionTimeBatchBoundary(t *testing.T) {
	base, schedule := upgradeFixture(t)
	first := base.Open.Parent
	first.Time = 998
	history := journalHistory{parent: first.BlockID}
	parents := []protocol.Head{first}
	var records [][]byte
	for i, tc := range []struct {
		open, execution uint64
		version         protocol.ProtocolVersion
	}{{998, 999, 1}, {1000, 1000, 2}, {1010, 1010, 2}} {
		r := *base
		r.Open.Height, r.Header.Height = uint64(i+1), uint64(i+1)
		r.Open.Parent, r.Header.ParentID = parents[i], parents[i].BlockID
		r.Open.OpenTime, r.Open.ExecutionTime, r.Open.ProtocolVersion = tc.open, tc.execution, tc.version
		r.Open.BidDeadline, r.Open.SelectionDeadline = tc.open+2, tc.open+3
		r.Selection.SignedTime = r.Open.BidDeadline
		r.Selection.RevealDeadline = r.Selection.SignedTime + r.Open.RevealWindow
		r.Decision.DecisionWindowStart = r.Selection.SignedTime
		r.Header.ExecutionTime, r.Header.Time = tc.execution, r.Selection.SignedTime
		history.last = testda.RecommitRecord(t, &r)
		parents = append(parents, protocol.Head{H: r.Header.Height, E: r.Header.Height, Time: r.Header.Time, BlockID: history.last,
			ConsensusRoot: r.Header.ConsensusRoot, ExecutionHash: r.Header.ExecutionHash})
		inputs, err := r.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		history.records = append(history.records, inputs)
		raw, err := protocol.MarshalSSZ(&r)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, raw)
	}
	store, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	load := func(_ context.Context, h uint64) ([]byte, error) { return records[h-1], nil }
	target := SettlementTarget{ChainID: "1", GenesisHash: common.Hash{2}, Address: common.Address{3}, Instance: common.Hash{4}}
	var frozen []Prepared
	for _, want := range []struct {
		start, end, startTime, endTime uint64
		version                        protocol.ProtocolVersion
	}{{1, 1, 999, 999, 1}, {2, 3, 1000, 1010, 2}} {
		p, err := store.Collect(t.Context(), parents[want.start-1], target, schedule, CollectionPolicy{Through: 3, MaxWait: time.Minute}, load)
		if err != nil {
			t.Fatal(err)
		}
		frozen = append(frozen, p)
		m := p.Manifest
		if m.StartHeight != want.start || m.EndHeight != want.end || m.StartExecutionTime != want.startTime || m.EndExecutionTime != want.endTime || m.LastBlockID != parents[want.end].BlockID {
			t.Fatalf("wrong batch endpoints: %+v", m)
		}
		j, err := InstalledSignatureJournal(t.Context(), want.start, want.end, 1, schedule, history)
		if err != nil || j.ProtocolVersion != want.version || j.AuthListCommitment != m.AuthListCommitment {
			t.Fatal("incorrect journal for split range", j, err)
		}
	}
	if _, err := InstalledSignatureJournal(t.Context(), 1, 3, 1, schedule, history); err == nil {
		t.Fatal("accepted a cross-version signature range")
	}

	// Appending an unimplemented future version must leave both tasks selected.
	// Changing the codec policy would produce different bytes on a fresh build.
	extended, err := protocol.NewSchedule(1, 998, append(schedule.Upgrades(), protocol.ProtocolUpgrade{Timestamp: 1100, Version: 3}),
		protocol.RuleTransition{From: 1, To: 2, Rules: schedule.Rules(2)})
	if err != nil {
		t.Fatal(err)
	}
	covered, err := store.CoveredHead(first, target, extended, func(h uint64) (protocol.Head, error) { return parents[h], nil })
	if err != nil || covered != parents[3] {
		t.Fatal("future upgrade detached prepared history", covered, err)
	}
	for _, p := range frozen {
		reused, err := store.Collect(t.Context(), p.Parent, target, extended, CollectionPolicy{Through: 3, MaxWait: time.Minute, Compress: true}, load)
		if err != nil || reused.ID != p.ID || !reused.PreparedAt.Equal(p.PreparedAt) {
			t.Fatal("future upgrade replaced a frozen publication", reused.ID, err)
		}
	}
}

// Recommit the Open and body after each edit. This exercises time checks
// independently of signature authentication and stale SSZ commitments.
func TestReplayExecutionTimes(t *testing.T) {
	base, schedule := upgradeFixture(t)
	t.Run("zero first execution time", func(t *testing.T) {
		first := *base
		first.Open.Parent.Time, first.Open.OpenTime, first.Open.ExecutionTime = 0, 0, 0
		first.Header.ExecutionTime, first.Header.Time = 0, 1
		testda.RecommitRecord(t, &first)
		wire, err := protocol.MarshalSSZ(&first)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := replayManifest([][]byte{wire}, v1Schedule); err == nil || !strings.Contains(err.Error(), "execution time") {
			t.Fatal("first Open predates the earliest EL successor", err)
		}
	})
	base.Open.ProtocolVersion = 2
	for _, tc := range []struct {
		name string
		edit func(*protocol.Record)
	}{
		{"equal execution times", nil},
		{"interior execution regression", func(r *protocol.Record) {
			r.Open.ExecutionTime, r.Header.ExecutionTime, r.Open.OpenTime = 1000, 1000, 1000
		}},
		{"V2 endpoints with V1 interior", func(r *protocol.Record) {
			r.Open.ExecutionTime, r.Header.ExecutionTime, r.Open.OpenTime = 999, 999, 999
			r.Open.ProtocolVersion = 1
		}},
		{"forged parent consensus time", func(r *protocol.Record) { r.Open.Parent.Time = 1000 }},
		{"different signed execution time", func(r *protocol.Record) { r.Header.ExecutionTime = 1002 }},
		{"premature result", func(r *protocol.Record) {
			r.Open.ExecutionTime, r.Header.ExecutionTime, r.Open.OpenTime = 1003, 1003, 1003
		}},
		{"different interior protocol", func(r *protocol.Record) { r.Open.ProtocolVersion = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wires [][]byte
			parent := base.Open.Parent
			parent.Time = 1000
			for i, execution := range []uint64{1001, 1001, 1010} {
				r := *base
				r.Open.Height, r.Header.Height = uint64(i+1), uint64(i+1)
				r.Open.Parent, r.Header.ParentID = parent, parent.BlockID
				r.Open.OpenTime, r.Open.ExecutionTime, r.Header.ExecutionTime = execution, execution, execution
				r.Header.Time = max(execution, 1001+uint64(i))
				if i == 1 && tc.edit != nil {
					tc.edit(&r)
				}
				parent.BlockID = testda.RecommitRecord(t, &r)
				parent.Time, parent.H = r.Header.Time, r.Header.Height
				wire, err := protocol.MarshalSSZ(&r)
				if err != nil {
					t.Fatal(err)
				}
				wires = append(wires, wire)
			}
			m, err := replayManifest(wires, schedule)
			if tc.edit != nil {
				if err == nil {
					t.Fatal("accepted invalid middle record")
				}
			} else if err != nil || m.StartExecutionTime != 1001 || m.EndExecutionTime != 1010 {
				t.Fatal("wrong execution time bounds", m, err)
			}
		})
	}
	// Only the installed parent can rule out a self-consistent but backdated
	// first Open. These checks precede any changes to the durable collection.
	r := *base
	r.Open.Parent.Time, r.Open.OpenTime = 1009, 1009
	r.Open.ExecutionTime, r.Header.ExecutionTime, r.Header.Time = 1010, 1010, 1011
	testda.RecommitRecord(t, &r)
	wire, err := protocol.MarshalSSZ(&r)
	if err != nil {
		t.Fatal(err)
	}
	batch := batchStream{previous: replayLink{parent: r.Open.Parent}}
	batch.previous.parent.Time = 1010
	if _, err := batch.admit(r.Header.Height, wire, schedule, false); err == nil {
		t.Fatal("accepted rollback across batch boundary")
	}
}

func TestPreparedCoverageAndBlockedSource(t *testing.T) {
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	target := SettlementTarget{Instance: common.Hash{4}}
	installed := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	interrupted := errors.New("interrupted after H2")
	_, err = a.Collect(t.Context(), heads[0], target, v1Schedule, CollectionPolicy{Through: 3, MaxWait: time.Minute, Compress: true}, func(_ context.Context, h uint64) ([]byte, error) {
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
		_, err := a.Collect(t.Context(), heads[0], target, v1Schedule, CollectionPolicy{Through: 1, MaxWait: time.Minute, Compress: true}, load)
		if err == nil || !strings.Contains(err.Error(), "exceeds requested end height 1") {
			t.Fatalf("range through H2 returned for H1: %v", err)
		}
	}
	rejectShorterRequest()
	first, err := a.Collect(t.Context(), heads[0], target, v1Schedule, CollectionPolicy{Through: 2, MaxWait: time.Minute, Compress: true}, load)
	if err != nil {
		t.Fatal(err)
	}
	rejectShorterRequest()
	// The origin stalls after H3. Only the deadline can wake this load.
	_, err = a.Collect(t.Context(), heads[2], target, v1Schedule, CollectionPolicy{Through: 4, MaxWait: 100 * time.Millisecond, Compress: true}, func(ctx context.Context, h uint64) ([]byte, error) {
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
		got, err := a.CoveredHead(heads[tc.anchor], target, v1Schedule, installed)
		if err != nil || got != heads[tc.want] {
			t.Fatalf("anchor %d: got %+v, %v", tc.anchor, got, err)
		}
	}
	again, err := a.Collect(t.Context(), heads[0], target, v1Schedule, CollectionPolicy{Through: 4, MaxWait: time.Minute, Compress: false}, func(_ context.Context, h uint64) ([]byte, error) {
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
	if err = a.db.Delete(taskSlot(1, target)); err != nil {
		t.Fatal(err)
	}
	got, err := a.CoveredHead(heads[0], target, v1Schedule, installed)
	if err != nil || got != heads[0] {
		t.Fatal("jumped missing batch", err)
	}
}

func TestSealDisplacedCollectionBeforeSourceRead(t *testing.T) {
	raw, heads := mixedRecords(t)
	target := SettlementTarget{Instance: common.Hash{1}}
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	for _, tc := range []struct {
		name               string
		start, end, resume uint64
		reads              []uint64
	}{
		{"new parent", 1, 2, 1, []uint64{2}},
		{"repair previous batch", 3, 3, 0, []uint64{2, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			policy := CollectionPolicy{Through: 2, MaxWait: time.Minute, Compress: true}
			var first Prepared
			if tc.start == 3 {
				first, err = a.Collect(t.Context(), heads[0], target, v1Schedule, policy, load)
				if err != nil {
					t.Fatal(err)
				}
			}
			policy.Through = tc.end + 1
			stopped := errors.New("source interrupted")
			_, err = a.Collect(t.Context(), heads[tc.start-1], target, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
				if h > tc.end {
					return nil, stopped
				}
				return load(ctx, h)
			})
			if !errors.Is(err, stopped) {
				t.Fatal(err)
			}
			pending, err := a.pendingCollection()
			if err != nil || pending.End != tc.end || pending.First.IsZero() {
				t.Fatal("missing durable prefix", err)
			}
			if tc.start == 3 {
				if err := a.db.Delete(binary.BigEndian.AppendUint32(objectKey('b', first.ID), 0)); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			a, err = OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			policy.Through = 2
			policy.Compress = false
			var reads []uint64
			_, err = a.Collect(t.Context(), heads[tc.resume], target, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
				reads = append(reads, h)
				p, ok, err := a.selected(pending.Parent, taskSlot(tc.start, target))
				if err != nil || !ok || p.Manifest.EndHeight != tc.end || p.Manifest.LastBlockID != heads[tc.end].BlockID || !p.CollectionStartedAt.Equal(pending.First) {
					t.Fatalf("read H%d before freezing the entire durable prefix: %v", h, err)
				}
				if compress, err := a.repairCompression(p.ID); err != nil || !compress {
					t.Fatal("lost original compression preference", err)
				}
				if h == 1 || tc.resume == 1 {
					return nil, stopped
				}
				return load(ctx, h)
			})
			if !errors.Is(err, stopped) || !reflect.DeepEqual(reads, tc.reads) {
				t.Fatalf("unexpected tail or repair reads %v: %v", reads, err)
			}
			if active, err := a.pendingCollection(); err != nil || !active.First.IsZero() {
				t.Fatal("displaced prefix still active", err)
			}
			got, err := a.Collect(t.Context(), heads[tc.resume], target, v1Schedule, policy, load)
			if err != nil || got.Manifest.StartHeight != tc.resume+1 || got.Manifest.EndHeight != 2 || tc.resume == 0 && !reflect.DeepEqual(got, first) {
				t.Fatal("wrong batch after restart", err)
			}
		})
	}
}

func TestPreparedRetryWithInterruptedReplacement(t *testing.T) {
	raw, heads := mixedRecords(t)
	target := SettlementTarget{}
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	for _, mode := range []string{"retry", "resume selected", "interrupted deadline seal"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			a, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			policy := CollectionPolicy{Through: 2, MaxWait: time.Minute}
			first, err := a.Collect(t.Context(), heads[0], target, v1Schedule, policy, load)
			if err != nil {
				t.Fatal(err)
			}
			// A missing tail starts a replacement, interrupted after durable H1.
			stopped := errors.New("source interrupted")
			probed := false
			_, err = a.Collect(t.Context(), heads[0], target, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
				if h != 2 {
					return load(ctx, h)
				}
				if probed {
					return nil, stopped
				}
				probed = true
				return nil, nil
			})
			if !errors.Is(err, stopped) {
				t.Fatal(err)
			}
			if mode == "resume selected" {
				installed := func(h uint64) (protocol.Head, error) {
					if h == 2 {
						if pending, err := a.pendingCollection(); err != nil || !pending.First.IsZero() {
							t.Fatal("queried a selected tail before sealing its replacement", err)
						}
					}
					return heads[h], nil
				}
				if got, err := a.ResumeCovered(t.Context(), heads[0], target, v1Schedule, installed, nil); err != nil || got != heads[2] {
					t.Fatal("failed to resume original task", got, err)
				}
			}
			if mode == "interrupted deadline seal" {
				expirePending(t, a)
				failure := errors.New("interrupted sync")
				a.db = failPreparedSync{a.db, []byte(sealingKey), failure}
				if _, _, err := a.SealExpiredCollection(t.Context(), v1Schedule); !errors.Is(err, failure) {
					t.Fatal(err)
				}
				if err := a.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := OpenArchive(dir, false)
				if err != nil {
					t.Fatal(err)
				}
				a = reopened
			}
			if got, err := a.Collect(t.Context(), heads[0], target, v1Schedule, policy, load); err != nil || !reflect.DeepEqual(got, first) {
				t.Fatal("displaced the original frozen selection", err)
			}
			page, err := a.List(0)
			if err != nil || len(page.IDs) != 2 || page.IDs[0] != first.ID {
				t.Fatal("lost frozen tasks", page, err)
			}
			short, err := a.Get(page.IDs[1])
			if err != nil || short.Parent != heads[0] || short.Manifest.EndHeight != 1 {
				t.Fatal("lost the interrupted replacement", err)
			}
			for _, id := range []common.Hash{first.ID, short.ID} {
				// Check the durable owner directly. A selection alone can
				// supply a fallback owner for older archives.
				key := append(objectKey(inputOwnerPrefix, id), target.Key()...)
				if value, err := a.db.Get(key); err != nil || len(value) != 0 {
					t.Fatal("lost witness custody", id, err)
				}
			}
		})
	}
}

func TestPreparedTailReplanned(t *testing.T) {
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	var settlement SettlementTarget
	policy := CollectionPolicy{Through: 1, MaxWait: time.Minute}
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	origin, err := a.Collect(t.Context(), heads[0], settlement, v1Schedule, policy, load)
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
	next, err := a.Collect(t.Context(), heads[0], settlement, v1Schedule, policy, load)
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

type frozenReadFault struct {
	ethdb.KeyValueStore
	failure error
	intent  bool
	repair  bool
	synced  bool
}

func (db *frozenReadFault) SyncKeyValue() error {
	if err := db.KeyValueStore.SyncKeyValue(); err != nil {
		return err
	}
	found, err := db.Has([]byte(sealingKey))
	db.synced = found || db.repair
	return err
}

func (db *frozenReadFault) Get(key []byte) ([]byte, error) {
	if db.synced && db.intent && string(key) == sealingKey {
		if db.failure != nil {
			return nil, db.failure
		}
		data, err := db.KeyValueStore.Get(key)
		// Keep the JSON valid to distinguish byte comparison from decoding.
		return append(data, ' '), err
	}
	if db.synced && !db.intent && len(key) == 1+common.HashLength+4 && key[0] == 'b' {
		if db.failure != nil {
			return nil, db.failure
		}
		b, err := db.KeyValueStore.Get(key)
		if err == nil {
			b = bytes.Clone(b)
			b[len(b)-1] ^= 1
		}
		return b, err
	}
	return db.KeyValueStore.Get(key)
}

func TestPreparedHandoffAfterInterruptedSync(t *testing.T) {
	raw, heads := mixedRecords(t)
	for _, tc := range []struct {
		name    string
		intent  bool
		failure error
	}{
		{"unreadable live Blob", false, errors.New("Blob read failed after sync")},
		{"changed live Blob", false, nil},
		{"unreadable live intent", true, errors.New("sealing intent read failed after sync")},
		{"changed live intent", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			a.db = &frozenReadFault{KeyValueStore: a.db, intent: tc.intent, failure: tc.failure}
			failure := tc.failure
			if failure == nil {
				failure = errUnusableArtifact
			}
			policy := CollectionPolicy{Through: 2, MaxWait: time.Minute}
			_, err = a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, policy, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
			if !errors.Is(err, failure) {
				t.Fatal("published without verifying the synced handoff", err)
			}
			if _, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, policy, func(context.Context, uint64) ([]byte, error) {
				t.Fatal("retried a failed handoff in the same process")
				return nil, nil
			}); !errors.Is(err, failure) {
				t.Fatal("collection lost the handoff error", err)
			}
			if _, _, err := a.SealExpiredCollection(t.Context(), v1Schedule); !errors.Is(err, failure) {
				t.Fatal("deadline check lost the handoff error", err)
			}
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			reader, err := OpenArchive(dir, true)
			if err != nil {
				t.Fatal(err)
			}
			if page, err := reader.List(0); err != nil || len(page.IDs) != 0 {
				t.Fatal("unreadable task indexed", page, err)
			}
			if active, err := reader.pendingCollection(); err != nil || active.End != 2 {
				t.Fatal("lost the active prefix", err)
			}
			if err := reader.Close(); err != nil {
				t.Fatal(err)
			}
			recovered, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = recovered.Close() }()
			if page, err := recovered.List(0); err != nil || len(page.IDs) != 1 {
				t.Fatal("failed to resume after transient read error", page, err)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		prefix byte
		kind   ProverInputKind
	}{
		{"Blob", 'b', 0},
		{"compression preference", 'c', 0},
		{"replay", 'o', ReplayInput},
		{"Sidecar", 'o', SignatureInput},
		{"Signer Keys", 'o', SignerKeysInput},
	} {
		for _, damage := range []string{"missing", "corrupt"} {
			t.Run(damage+" "+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				a, err := OpenArchive(dir, false)
				if err != nil {
					t.Fatal(err)
				}
				failure := errors.New("freeze sync interrupted")
				a.db = failPreparedSync{a.db, []byte(sealingKey), failure}
				policy := CollectionPolicy{Through: 2, MaxWait: time.Minute, Compress: tc.prefix == 'c'}
				_, err = a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, policy, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
				if !errors.Is(err, failure) {
					t.Fatal("missing freeze interruption", err)
				}
				data, err := a.db.Get([]byte(sealingKey))
				var intent pendingFreeze
				if err != nil || json.Unmarshal(data, &intent) != nil {
					t.Fatal("missing sealing intent", err)
				}
				id := intent.ID
				if tc.kind != 0 {
					ref, err := a.db.Get(proverInputRef(id, 2, tc.kind))
					if err != nil {
						t.Fatal(err)
					}
					id = common.Hash(ref)
				}
				key := objectKey(tc.prefix, id)
				if tc.prefix == 'b' {
					key = binary.BigEndian.AppendUint32(key, 0)
				}
				original, err := a.db.Get(key)
				if err != nil {
					t.Fatal(err)
				}
				if damage == "corrupt" {
					bad := bytes.Clone(original)
					bad[len(bad)-1] ^= 1
					err = a.db.Put(key, bad)
				} else {
					err = a.db.Delete(key)
				}
				if err := errors.Join(err, a.Close()); err != nil {
					t.Fatal(err)
				}
				if reopened, err := OpenArchive(dir, false); err == nil {
					_ = reopened.Close()
					t.Error("resumed a handoff with unreadable objects")
				} else if !errors.Is(err, errUnusableArtifact) {
					t.Fatal(err)
				}
				read, err := OpenArchive(dir, true)
				if err != nil {
					t.Fatal(err)
				}
				if page, err := read.List(0); err != nil || len(page.IDs) != 0 {
					t.Error("incomplete task indexed", page, err)
				}
				if _, err := read.Get(intent.ID); !errors.Is(err, ErrPreparedInputNotFound) {
					t.Error("published incomplete metadata", err)
				}
				if active, err := read.pendingCollection(); err != nil || active.End != 2 || active.Parent != heads[0] {
					t.Error("lost active prefix", err)
				}
				for h := uint64(1); h <= 2; h++ {
					if got, err := read.db.Get(recordKey(h)); err != nil || !bytes.Equal(got, raw[h]) {
						t.Error("lost recovery input", h, err)
					}
				}
				if err := read.Close(); err != nil {
					t.Fatal(err)
				}
				// Restore only the exact missing object. The intent must still suffice.
				db, err := pebble.New(dir, 16, 16, "", false)
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(db.Put(key, original), db.Close()); err != nil {
					t.Fatal(err)
				}
				repaired, err := OpenArchive(dir, false)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = repaired.Close() }()
				page, err := repaired.List(0)
				if err != nil || len(page.IDs) != 1 || page.IDs[0] != intent.ID {
					t.Fatal("did not resume the original handoff", page, err)
				}
				if err := repaired.verifyFrozen(intent.Prepared, v1Schedule); err != nil {
					t.Fatal(err)
				}
				if tc.prefix == 'c' {
					if err := repaired.db.Delete(binary.BigEndian.AppendUint32(objectKey('b', intent.ID), 0)); err != nil {
						t.Fatal(err)
					}
					policy.Compress = false
					got, err := repaired.Collect(t.Context(), heads[0], intent.Target, v1Schedule, policy, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
					if err != nil || got.ID != intent.ID {
						t.Fatal("could not repair with the restored preference", err)
					}
				}
			})
		}
	}
	dir := t.TempDir()
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("freeze sync interrupted")
	a.db = failPreparedSync{a.db, []byte(sealingKey), failure}
	_, err = a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, CollectionPolicy{Through: 1, MaxWait: time.Minute, Compress: false}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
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

	if err := a.verifyFrozen(p, v1Schedule); err != nil {
		t.Fatal(err)
	}
}

func TestPreparedDuplicateCompressionPreference(t *testing.T) {
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	first, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, CollectionPolicy{Through: 1, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
	if err != nil {
		t.Fatal(err)
	}
	blob, err := a.Blob(first.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the freeze boundary directly. A compressor falling back to
	// NONE can offer the same bytes with a different local preference.
	active := collection{Parent: heads[0], Target: SettlementTarget{ChainID: "other"}, Compress: true}
	if err := active.accept(a, 1, raw[1], time.Minute); err != nil {
		t.Fatal(err)
	}
	again, err := a.freeze(t.Context(), active, time.Now(), first.Manifest, []kzg4844.Blob{blob}, first.BlobVersionedHashes, v1Schedule)
	if err != nil || !reflect.DeepEqual(again, first) {
		t.Fatal("duplicate changed original metadata", err)
	}
	if compress, err := a.repairCompression(first.ID); err != nil || compress {
		t.Fatal("duplicate replaced the original NONE preference", err)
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
		return a.Collect(t.Context(), heads[0], target, v1Schedule, policy, load)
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

// Size each replay input with its own NONE framing. An optional random suffix
// on H2 changes how much of the final Zstd block can be compressed.
func sizedInvalidRecords(t *testing.T, sizes [3]int, randomTail int) (map[uint64][]byte, map[uint64]protocol.Head, common.Hash) {
	t.Helper()
	raw, heads := mixedRecords(t)
	parent := heads[0]
	for i, size := range sizes {
		h := uint64(i + 1)
		r, err := protocol.DecodeRecord(raw[h])
		if err != nil {
			t.Fatal(err)
		}
		r.Open.Parent, r.Header.ParentID = parent, parent.BlockID
		r.Header.ExecutionHash = parent.ExecutionHash
		heads[h-1] = r.Open.Parent
		r.Open.MaxCandidateBytes = protocol.MaxCandidateBytes
		r.Header.Kind = uint8(protocol.InvalidPayload)
		r.Decision.Predicate = protocol.InvalidCandidateSSZPredicate
		r.OriginalInput = nil
		inputs, err := r.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		base, err := protocol.SizeSSZ(&inputs)
		if err != nil {
			t.Fatal(err)
		}
		if randomTail == 0 {
			// Sizes in the NONE restart case describe independent first records.
			base = 418
		}
		r.OriginalInput = make([]byte, size-singleRecordPrefix-base)
		if h == 2 && randomTail > 0 {
			rng := rand.NewChaCha8([32]byte{42})
			_, _ = rng.Read(r.OriginalInput[len(r.OriginalInput)-randomTail:])
		}
		r.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, r.OriginalInput)
		parent.BlockID = testda.RecommitRecord(t, r)
		parent.H, parent.Time, parent.ConsensusRoot = h, r.Header.Time, r.Header.ConsensusRoot
		wire, err := protocol.MarshalSSZ(r)
		if err != nil {
			t.Fatal(err)
		}
		raw[h] = wire
	}
	return raw, heads, parent.BlockID
}

// Leave less than 16 KiB free in a 16 MiB Segment after H2.
func segmentLimitRecords(t *testing.T) (map[uint64][]byte, map[uint64]protocol.Head, common.Hash) {
	t.Helper()
	return sizedInvalidRecords(t, [3]int{(8 << 20) - 4096, (8 << 20) - 4096, 16384}, 766_000)
}

// The last buffered Zstd block is less compressible than the earlier blocks.
// Only closing the Segment to make room for H3 reveals a full enough sixth Blob.
func TestSoftTargetAtSegmentLimit(t *testing.T) {
	raw, heads, _ := segmentLimitRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	policy := CollectionPolicy{Through: 3, MaxWait: time.Minute, Compress: true}
	first, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, policy, load)
	if err != nil || first.Manifest.EndHeight != 2 || first.Manifest.EncodedLength < 764_032 || first.Manifest.EncodedLength > 780_288 {
		t.Fatalf("expected H1-H2 at the sixth Blob target, got H%d and %d bytes: %v", first.Manifest.EndHeight, first.Manifest.EncodedLength, err)
	}
	next, err := a.Collect(t.Context(), heads[2], SettlementTarget{}, v1Schedule, policy, load)
	if err != nil || next.Manifest.StartHeight != 3 || next.Manifest.EndHeight != 3 || next.Manifest.ParentBlockID != first.Manifest.LastBlockID {
		t.Fatal("next Batch did not resume at H3", err)
	}
}

func TestResumeAcrossChangedSegmentBoundaries(t *testing.T) {
	t.Run("merged NONE segments", func(t *testing.T) {
		// Previously H1 and H2 overshot Blobs one and six by one byte.
		// Merging saves a 22-byte header and 184 bytes of parent fields.
		raw, heads, last := sizedInvalidRecords(t, [3]int{BlobCapacity + 1 - emptyCarrierOverhead, 5 * BlobCapacity, 4096}, 0)
		checkDurablePrefix(t, raw, heads[0], last, false)
	})
	t.Run("forced Zstd seal", func(t *testing.T) {
		// Older Builders admitted H3 even if closing H2's Segment met the target.
		raw, heads, last := segmentLimitRecords(t)
		checkDurablePrefix(t, raw, heads[0], last, true)
	})
}

func checkDurablePrefix(t *testing.T, raw map[uint64][]byte, parent protocol.Head, last common.Hash, compress bool) {
	t.Helper()
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	active := collection{Parent: parent, Compress: compress}
	for h := uint64(1); h <= 3; h++ {
		if err = active.accept(a, h, raw[h], time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	p, err := a.Collect(t.Context(), parent, active.Target, v1Schedule, CollectionPolicy{Through: 3, MaxWait: time.Minute}, nil)
	if err != nil || p.Manifest.EndHeight != 3 || p.Manifest.LastBlockID != last {
		t.Fatal("truncated durable prefix", p.Manifest.EndHeight, err)
	}
}

// Feed already framed payload sizes into the estimator independently of STF.
func (b *batchStream) append(raw []byte, compress bool) (bool, error) {
	if err := b.segment.append(raw, compress); err != nil {
		return false, err
	}
	return b.checkTarget(compress)
}

func TestSoftBlobTargetUsesSealedTail(t *testing.T) {
	const threshold = 6*BlobCapacity - BlobCapacity/8
	for _, tc := range []struct {
		size int
		full bool
	}{
		{BlobCapacity, false}, {2 * BlobCapacity, false}, {3 * BlobCapacity, false},
		{4 * BlobCapacity, false}, {5 * BlobCapacity, false},
		{threshold - 1, false}, {threshold, true}, {threshold + 1, true},
		{6 * BlobCapacity, true}, {6*BlobCapacity + 1, false},
		{threshold + BlobCapacity - 1, false}, {threshold + BlobCapacity, true},
		{8*BlobCapacity + 1, false}, {threshold + 3*BlobCapacity, true},
	} {
		var batch batchStream
		full, err := batch.append(make([]byte, tc.size-singleRecordPrefix-emptyCarrierOverhead), false)
		if err != nil || full != tc.full {
			t.Fatalf("at %d bytes full=%t, want %t: %v", tc.size, full, tc.full, err)
		}
		if tc.size < threshold && len(batch.stream) > 0 {
			t.Fatalf("premature segment seal at %d bytes", tc.size)
		}
	}
	var batch batchStream
	// NONE overshoots the target by one byte. Keep the seventh Blob open.
	full, err := batch.append(make([]byte, 6*BlobCapacity+1-singleRecordPrefix-emptyCarrierOverhead), false)
	if err != nil || full || len(batch.stream)+emptyCarrierOverhead != 6*BlobCapacity+1 {
		t.Fatal("premature seal after overshoot", full, len(batch.stream), err)
	}
	full, err = batch.append(make([]byte, BlobCapacity-1-singleRecordPrefix), false)
	if err != nil || !full || len(batch.stream)+emptyCarrierOverhead != 7*BlobCapacity {
		t.Fatal("expected seven complete blobs", full, len(batch.stream), err)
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
					p, err := a.Collect(b.Context(), head, SettlementTarget{Instance: common.Hash{4}}, v1Schedule, CollectionPolicy{Through: tail.H, MaxWait: time.Minute, Compress: tc.compress}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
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
			original := SettlementTarget{Instance: common.Hash{1}}
			first, err := a.Collect(t.Context(), heads[0], original, v1Schedule, CollectionPolicy{Through: 3, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) {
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
			p, err := a.Collect(t.Context(), heads[0], SettlementTarget{Instance: common.Hash{2}}, v1Schedule, policy, func(_ context.Context, h uint64) ([]byte, error) {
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

func TestOptionalBatchRepairReadback(t *testing.T) {
	dir := t.TempDir()
	raw, heads := mixedRecords(t)
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	policy := CollectionPolicy{Through: 2, MaxWait: time.Minute, ReadInstalled: load}
	first, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, policy, load)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.Delete(binary.BigEndian.AppendUint32(objectKey('b', first.ID), 0)); err != nil {
		t.Fatal(err)
	}
	a.db = &frozenReadFault{KeyValueStore: a.db, repair: true}
	other := SettlementTarget{Instance: common.Hash{1}}
	policy.Through = 3
	loads := 0
	unexpected := func(_ context.Context, h uint64) ([]byte, error) {
		loads++
		if h == 1 {
			return raw[h], nil
		}
		return nil, errors.New("unexpected new collection")
	}
	for range 2 {
		_, err := a.Collect(t.Context(), heads[0], other, v1Schedule, policy, unexpected)
		if !errors.Is(err, errUnusableArtifact) || !strings.Contains(err.Error(), "stored Blob 0 differs") || loads != 0 {
			t.Errorf("repair error masked, new loads %d: %v", loads, err)
		}
	}
	if pending, err := a.pendingCollection(); err != nil || !pending.First.IsZero() {
		t.Fatal("started collecting after a failed repair handoff", err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err = OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	if got, err := a.Collect(t.Context(), heads[0], other, v1Schedule, policy, unexpected); err != nil || !reflect.DeepEqual(got, first) {
		t.Fatal("failed to reuse repaired batch after writable reopen", err)
	}
}

func TestOptionalBatchReplanning(t *testing.T) {
	raw, heads := mixedRecords(t)
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	first := SettlementTarget{Instance: common.Hash{1}}
	second := SettlementTarget{Instance: common.Hash{2}}
	for _, damage := range []string{"missing signature pin", "unavailable repair source", "source error"} {
		t.Run(damage, func(t *testing.T) {
			a, err := OpenArchive(t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			policy := CollectionPolicy{Through: 2, MaxWait: time.Minute, ReadInstalled: load}
			old, err := a.Collect(t.Context(), heads[0], first, v1Schedule, policy, load)
			if err != nil {
				t.Fatal(err)
			}
			switch damage {
			case "source error":
				sourceErr := errors.New("installed source read failed")
				policy.ReadInstalled = func(context.Context, uint64) ([]byte, error) { return nil, sourceErr }
				if _, err := a.Collect(t.Context(), heads[0], second, v1Schedule, policy, load); !errors.Is(err, sourceErr) {
					t.Fatal("masked source failure during optional reuse", err)
				}
				return
			case "missing signature pin":
				err = a.db.Delete(proverInputRef(old.ID, 1, SignatureInput))
			case "unavailable repair source":
				err = a.db.Delete(binary.BigEndian.AppendUint32(objectKey('b', old.ID), 0))
				policy.ReadInstalled = func(ctx context.Context, h uint64) ([]byte, error) {
					if h == 1 {
						return nil, nil // Tail is installed, but the nonblocking probe cannot read H1.
					}
					return load(ctx, h)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if damage == "missing signature pin" {
				// A probe miss and the same boundary reproduce the old ID.
				// The failed freeze must not publish staged repairs or block
				// the next collection when more history becomes available.
				if err := a.db.Delete(binary.BigEndian.AppendUint32(objectKey('b', old.ID), 0)); err != nil {
					t.Fatal(err)
				}
				duplicate := policy
				duplicate.ReadInstalled = nil
				if _, err := a.Collect(t.Context(), heads[0], second, v1Schedule, duplicate, load); !errors.Is(err, errUnusableArtifact) {
					t.Fatal("replaced the original pin", err)
				}
				if _, err := a.Blob(old.ID, 0); !errors.Is(err, errUnusableArtifact) {
					t.Error("published partial repair", err)
				}
				if deadline, _, err := a.SealExpiredCollection(t.Context(), v1Schedule); err != nil || !deadline.IsZero() {
					t.Errorf("failed duplicate still active: %v %v", deadline, err)
				}
			}
			policy.Through = 3
			next, err := a.Collect(t.Context(), heads[0], second, v1Schedule, policy, load)
			if err != nil || next.ID == old.ID || next.Manifest.EndHeight != 3 {
				t.Fatalf("new target stopped at H%d: %v", next.Manifest.EndHeight, err)
			}
			if got, err := a.Get(old.ID); err != nil || !reflect.DeepEqual(got, old) {
				t.Fatal("replanning changed the original frozen batch", err)
			}
			if damage == "missing signature pin" {
				if _, err := a.Collect(t.Context(), heads[0], first, v1Schedule, policy, load); !errors.Is(err, errUnusableArtifact) {
					t.Fatal("lost pin must still stop the original task", err)
				}
			}
		})
	}
}

func TestResumeCoveredDisplacedBeforeMissingMetadata(t *testing.T) {
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	target := SettlementTarget{}
	policy := CollectionPolicy{Through: 3, MaxWait: time.Minute}
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	frozen, err := a.Collect(t.Context(), heads[2], target, v1Schedule, policy, load)
	if err != nil {
		t.Fatal(err)
	}
	stopped := errors.New("interrupted at H2")
	_, err = a.Collect(t.Context(), heads[0], target, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
		if h == 2 {
			return nil, stopped
		}
		return load(ctx, h)
	})
	if !errors.Is(err, stopped) {
		t.Fatal(err)
	}
	if err := a.db.Delete(objectKey('m', frozen.ID)); err != nil {
		t.Fatal(err)
	}
	installed := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	if _, err = a.ResumeCovered(t.Context(), heads[2], target, v1Schedule, installed, nil); !errors.Is(err, errUnusableArtifact) {
		t.Fatal("missing H3 metadata must still stop the walk", err)
	}
	p, ok, err := a.selected(heads[0], taskSlot(1, target))
	if err != nil || !ok || p.Manifest.EndHeight != 1 {
		t.Fatal("missing H3 metadata prevented sealing displaced H1", ok, err)
	}
}

// After a competing acceptance rolls back, the selected batch can either
// lead exactly to the interrupted collection or cover part of it.
func TestResumeCoveredAfterAcceptedRollback(t *testing.T) {
	raw, heads := mixedRecords(t)
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	for _, tc := range []struct {
		name string
		tail uint64
		seal bool
	}{
		{"leads to pending parent", 2, false},
		{"overlaps pending collection", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := OpenArchive(t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			target := SettlementTarget{}
			policy := CollectionPolicy{Through: tc.tail, MaxWait: time.Minute}
			frozen, err := a.Collect(t.Context(), heads[0], target, v1Schedule, policy, load)
			if err != nil {
				t.Fatal(err)
			}
			policy.Through = 4
			stopped := errors.New("interrupted at H4")
			_, err = a.Collect(t.Context(), heads[2], target, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
				if h == 4 {
					return nil, stopped
				}
				return load(ctx, h)
			})
			if !errors.Is(err, stopped) {
				t.Fatal(err)
			}
			pending, err := a.pendingCollection()
			if err != nil || pending.End != 3 {
				t.Fatal("expected interrupted H3", pending, err)
			}
			probe := errors.New("tail temporarily unavailable")
			_, err = a.ResumeCovered(t.Context(), heads[0], target, v1Schedule, func(h uint64) (protocol.Head, error) {
				if h == tc.tail {
					return protocol.Head{}, probe
				}
				return heads[h], nil
			}, nil)
			if !errors.Is(err, probe) {
				t.Fatal("expected a failed tail lookup", err)
			}
			after, err := a.pendingCollection()
			if err != nil {
				t.Fatal(err)
			}
			if tc.seal {
				p, ok, err := a.selected(heads[2], taskSlot(3, target))
				if err != nil || !ok || p.Manifest.EndHeight != 3 || !after.First.IsZero() {
					t.Fatal("probed overlapping tail before sealing H3", ok, after.End, err)
				}
			} else if after != pending {
				t.Fatal("cut a resumable prefix", after)
			}
			p, ok, err := a.selected(heads[0], taskSlot(1, target))
			if err != nil || !ok || p.ID != frozen.ID {
				t.Fatal("lost original selection", err)
			}
		})
	}
}

func TestCompetingAcceptedPrefixAndReorg(t *testing.T) {
	raw, heads := mixedRecords(t)
	dir := t.TempDir()
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	target := SettlementTarget{Instance: common.Hash{4}}
	local := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	whole, err := a.Collect(t.Context(), heads[0], target, v1Schedule, CollectionPolicy{Through: 3, MaxWait: time.Minute, Compress: true}, load)
	if err != nil {
		t.Fatal(err)
	}
	original, err := a.Blob(whole.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := a.CoveredHead(heads[1], target, v1Schedule, local)
	if err != nil || cursor != heads[1] {
		t.Fatalf("overlap: %+v %v", cursor, err)
	}
	suffix, err := a.Collect(t.Context(), cursor, target, v1Schedule, CollectionPolicy{Through: 3, MaxWait: time.Minute, Compress: true}, load)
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
		cursor, err := a.CoveredHead(heads[parent], target, v1Schedule, local)
		if err != nil || cursor != heads[3] {
			t.Fatalf("parent %d: %+v %v", parent, cursor, err)
		}
	}
	// A future append leaves the selection usable. If activation moves
	// inside the Batch, restart from the accepted parent without deleting it.
	for _, tc := range []struct {
		activation uint64
		want       protocol.Head
	}{
		{whole.Manifest.EndExecutionTime + 1, heads[3]},
		{whole.Manifest.EndExecutionTime, heads[0]},
	} {
		plan, err := protocol.NewSchedule(1, 0, []protocol.ProtocolUpgrade{{Timestamp: tc.activation, Version: 2}})
		if err != nil {
			t.Fatal(err)
		}
		got, err := a.CoveredHead(heads[0], target, plan, local)
		if err != nil || got != tc.want {
			t.Fatalf("after activation %d got H%d %v", tc.activation, got.H, err)
		}
	}
	again, err := a.Blob(whole.ID, 0)
	if err != nil || again != original {
		t.Fatal("original frozen carrier changed", err)
	}
}

func TestCompressedHistorySoftEstimate(t *testing.T) {
	entries := normalHistory(t)
	var b batchStream
	// Repeat the archived inputs until their uncompressed size crosses the soft target.
	var sample segmentEncoder
	var previous protocol.CommitResult
	for i := 0; b.segment.raw.Len() <= 6*BlobCapacity-BlobCapacity/8; i++ {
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
		compact := appendCompact(nil, &inputs, previous)
		previous = protocol.CommitResult(inputs.Header.Kind)
		if i < 74 {
			if err := sample.append(compact, true); err != nil {
				t.Fatal(err)
			}
		}
		_, e := b.append(compact, true)
		if e != nil {
			t.Fatal(e)
		}
		if len(b.stream) > 0 {
			t.Fatalf("premature reset at H%d", i)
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
	if len(b.stream) >= 6*BlobCapacity-BlobCapacity/8 || b.sealedRaw <= 6*BlobCapacity-BlobCapacity/8 {
		t.Fatalf("invalid calibration input: raw %d sealed %d", b.sealedRaw, len(b.stream))
	}
}

func TestCompressedOvershootKeepsShortBatchOpen(t *testing.T) {
	// The final buffered block compresses much better than the preceding
	// blocks. The estimate reaches Blob six, but only five are occupied.
	raw := make([]byte, 6*(128<<10)-16)
	rng := rand.NewChaCha8([32]byte{42})
	// Keep half of the allowed tail waste free in Blob five.
	_, _ = rng.Read(raw[:5*BlobCapacity-BlobCapacity/16])
	var b batchStream
	full, err := b.append(raw, true)
	sealed := len(b.stream) + emptyCarrierOverhead
	if err != nil || full || sealed < 5*BlobCapacity-BlobCapacity/8 || sealed > 5*BlobCapacity {
		t.Fatalf("expected a well-filled fifth Blob, got %d bytes, full=%t: %v", sealed, full, err)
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
	raw = make([]byte, 6*BlobCapacity+4096)
	_, _ = rng.Read(raw)
	var b batchStream
	full, err := b.append(raw, true)
	if err != nil || full || len(b.stream) != singleRecordPrefix+len(raw) || binary.LittleEndian.Uint16(b.stream) != codecNone {
		t.Fatalf("first segment: %d bytes, full=%t, %v", len(b.stream), full, err)
	}
	tail := make([]byte, 7*BlobCapacity-len(b.stream)-singleRecordPrefix-emptyCarrierOverhead)
	_, _ = rng.Read(tail)
	full, err = b.append(tail, true)
	if err != nil || !full || len(b.stream)+emptyCarrierOverhead != 7*BlobCapacity || binary.LittleEndian.Uint16(b.stream[singleRecordPrefix+len(raw):]) != codecNone {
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
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	collect := func(t *testing.T, target SettlementTarget) Prepared {
		t.Helper()
		p, err := a.Collect(t.Context(), heads[0], target, v1Schedule, CollectionPolicy{Through: 1, MaxWait: time.Minute}, load)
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
			if err := a.verifyFrozen(p, v1Schedule); !errors.Is(err, errUnusableArtifact) {
				t.Fatalf("incomplete prover inputs advertised as reusable: %v", err)
			}
			next, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, CollectionPolicy{Through: 2, MaxWait: time.Minute, Compress: true}, load)
			if err != nil || !reflect.DeepEqual(next, p) {
				t.Fatal("repair changed frozen identity or timing", err)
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
	if _, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, CollectionPolicy{Through: 1, MaxWait: time.Minute}, load); !errors.Is(err, errUnusableArtifact) {
		t.Fatalf("replaced lost signature pin with an unconfirmed alternative: %v", err)
	}
}

// Two valid randomized signatures satisfy the same Result obligation. Repair
// must still require the exact preimage of the first frozen sidecar.
func putTestInput(t *testing.T, a *Archive, kind ProverInputKind, data []byte) []byte {
	t.Helper()
	id := crypto.Keccak256Hash([]byte{byte(kind)}, data)
	if err := a.db.Put(objectKey('o', id), data); err != nil {
		t.Fatal(err)
	}
	return id[:]
}

func shortSignatureSidecar(t *testing.T, raw []byte) []byte {
	t.Helper()
	var s protocol.SignatureSidecar
	if err := protocol.UnmarshalSSZ(&s, raw); err != nil || len(s.Signatures) != 2 {
		t.Fatal("expected both Bid and Result signatures", err)
	}
	s.Signatures = s.Signatures[:1]
	data, err := protocol.MarshalSSZ(&s)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPreparedInputHeightBinding(t *testing.T) {
	raw, heads := mixedRecords(t)
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	installed := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	target := SettlementTarget{}
	policy := CollectionPolicy{Through: 2, MaxWait: time.Minute, Compress: true}
	for _, tc := range []struct {
		name   string
		kind   ProverInputKind
		change func(*testing.T, []byte) []byte
	}{
		{"replay height", ReplayInput, nil},
		{"signature height", SignatureInput, nil},
		{"signer keys height", SignerKeysInput, nil},
		{"signature count", SignatureInput, shortSignatureSidecar},
		{"validator", SignerKeysInput, func(t *testing.T, raw []byte) []byte {
			var keys []protocol.SigningKey
			if err := protocol.UnmarshalSSZ(&keys, raw); err != nil || len(keys) != 2 {
				t.Fatal("expected two signer openings", err)
			}
			keys[1] = keys[0]
			data, err := protocol.MarshalSSZ(&keys)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := tc.kind
			a, err := OpenArchive(t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			collect := func() (Prepared, error) {
				return a.Collect(t.Context(), heads[0], target, v1Schedule, policy, load)
			}
			p, err := collect()
			if err != nil {
				t.Fatal(err)
			}
			ref := proverInputRef(p.ID, 1, kind)
			original, err := a.db.Get(ref)
			if err != nil {
				t.Fatal(err)
			}
			var other []byte
			if tc.change == nil {
				other, err = a.db.Get(proverInputRef(p.ID, 2, kind))
			} else {
				// Keep the H1 replay and rebind the changed object by content
				// so the read reaches the role or signature count check.
				data, err := a.PreparedInput(p.ID, 1, kind)
				if err != nil {
					t.Fatal(err)
				}
				other = putTestInput(t, a, kind, tc.change(t, data))
			}
			if err != nil || bytes.Equal(original, other) {
				t.Fatal("need distinct pins", err)
			}
			if err := a.db.Put(ref, other); err != nil {
				t.Fatal(err)
			}
			if _, err := a.PreparedInput(p.ID, 1, kind); !errors.Is(err, errUnusableArtifact) {
				t.Error("served mismatched H1 object", err)
			}
			if err := a.SetPreparedWitnessPin(p.ID, common.Hash{1}, true); !errors.Is(err, errUnusableArtifact) {
				t.Error("pinned mismatched signing witness", err)
			}
			if head, err := a.CoveredHead(heads[0], target, v1Schedule, installed); err != nil || head != heads[0] {
				t.Errorf("incorrect frozen coverage H%d: %v", head.H, err)
			}
			if _, err := collect(); !errors.Is(err, errUnusableArtifact) {
				t.Error("reused mismatched input", err)
			}
			if err := a.db.Delete(binary.BigEndian.AppendUint32(objectKey('b', p.ID), 0)); err != nil {
				t.Fatal(err)
			}
			if _, err := collect(); !errors.Is(err, errUnusableArtifact) {
				t.Error("repaired with mismatched input", err)
			}
			if _, err := a.Blob(p.ID, 0); !errors.Is(err, errUnusableArtifact) {
				t.Error("partial repair became visible", err)
			}
			if err := a.db.Put(ref, original); err != nil {
				t.Fatal(err)
			}
			if got, err := collect(); err != nil || !reflect.DeepEqual(got, p) {
				t.Fatal("restoring original pin did not repair frozen batch", err)
			}
		})
	}
}

// All three objects agree with one another and have the right height. The
// frozen Batch distinguishes the two histories even when the pins agree.
func TestPreparedInputBatchBinding(t *testing.T) {
	raw, heads := mixedRecords(t)
	signed, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(signed)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	policy := CollectionPolicy{Through: 1, MaxWait: time.Minute}
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	p, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, policy, load)
	if err != nil {
		t.Fatal(err)
	}
	other, err := a.Collect(t.Context(), r.Open.Parent, SettlementTarget{Instance: common.Hash{1}}, v1Schedule, policy, func(context.Context, uint64) ([]byte, error) { return signed, nil })
	if err != nil || p.ID == other.ID || p.Parent != other.Parent || p.Manifest.NetworkInstanceID != other.Manifest.NetworkInstanceID || p.Manifest.LastBlockID == other.Manifest.LastBlockID {
		t.Fatal("need distinct H1 batches", err)
	}
	kinds := []ProverInputKind{ReplayInput, SignatureInput, SignerKeysInput}
	if _, err := a.PreparedInput(p.ID, 1, ReplayInput); err != nil {
		t.Fatal(err)
	}
	for _, kind := range kinds {
		ref, err := a.db.Get(proverInputRef(other.ID, 1, kind))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.db.Put(proverInputRef(p.ID, 1, kind), ref); err != nil {
			t.Fatal(err)
		}
		if kind == ReplayInput {
			if _, err := a.PreparedInput(p.ID, 1, kind); !errors.Is(err, errUnusableArtifact) {
				t.Error("served another H1 after a successful read", err)
			}
		}
	}
	// All three pins now agree with each other. The restart check must
	// still bind their canonical replay to the intended Manifest.
	a.handoff.Lock()
	err = a.checkStoredFreeze(p, nil, policy.Compress)
	a.handoff.Unlock()
	if !errors.Is(err, errUnusableArtifact) {
		t.Fatal("freeze readback accepted another Batch's complete H1 inputs", err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	a = reopened
	for _, kind := range kinds {
		if _, err := a.PreparedInput(p.ID, 1, kind); !errors.Is(err, errUnusableArtifact) {
			t.Error("served another Batch's H1 after restart", kind, err)
		}
		if _, err := a.PreparedInput(other.ID, 1, kind); err != nil {
			t.Fatal("valid H1 unavailable", kind, err)
		}
	}
	owner := common.Hash{9}
	if err := a.SetPreparedWitnessPin(p.ID, owner, true); !errors.Is(err, errUnusableArtifact) {
		t.Error("registered custody for another Batch's H1", err)
		if err == nil {
			// Keep an unexpected pin from masking the retirement check below.
			if err := a.SetPreparedWitnessPin(p.ID, owner, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	installed := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	if head, err := a.CoveredHead(heads[0], SettlementTarget{}, v1Schedule, installed); err != nil || head != heads[0] {
		t.Error("covered a different H1", head.H, err)
	}
	if _, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, policy, load); !errors.Is(err, errUnusableArtifact) {
		t.Error("reused a different H1", err)
	}
	// A finalized fork can match all three misplaced pins and still have a
	// different ReplayCommitment from the task being retired.
	coverage := RecoveryCoverage{manifests: SettledManifests{other.Manifest}, accepted: common.Hash{7}, domains: [2]string{"a", "b"}}
	if err := a.ReleasePreparedSignatures(t.Context(), p.ID, SettlementTarget{}, coverage, func(uint64) (protocol.ReplayRecord, error) {
		return r.ReplayInputs()
	}, allowPreparedRelease); !errors.Is(err, errUnusableArtifact) {
		t.Error("retired original Batch against another H1", err)
	}
	if err := a.verifyFrozen(other, v1Schedule); err != nil {
		t.Fatal("damaged the other batch", err)
	}
}

func TestPreparedInputSingleHeightReads(t *testing.T) {
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	policy := CollectionPolicy{Through: 3, MaxWait: time.Minute, Compress: true}
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	p, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, policy, load)
	if err != nil || p.Manifest.EndHeight != 3 {
		t.Fatal("need three heights", err)
	}
	// The first read may authenticate the ordered replays. A subsequent
	// height must not require Blob recovery or a rescan of earlier records.
	if _, err := a.PreparedInput(p.ID, 1, ReplayInput); err != nil {
		t.Fatal(err)
	}
	a.db = failPreparedRead{a.db, proverInputRef(p.ID, 1, ReplayInput), errors.New("reread H1")}
	a.db = failPreparedRead{a.db, binary.BigEndian.AppendUint32(objectKey('b', p.ID), 0), errors.New("reread Blob")}
	for _, h := range []uint64{2, 3} {
		for _, kind := range []ProverInputKind{ReplayInput, SignatureInput, SignerKeysInput} {
			if _, err := a.PreparedInput(p.ID, h, kind); err != nil {
				t.Fatalf("H%d part %d: %v", h, kind, err)
			}
		}
	}
}

// Two valid randomized signatures satisfy the same Result obligation. Repair
// must still require the exact preimage of the first frozen sidecar.
func TestRepairRequiresOriginalSignature(t *testing.T) {
	wire, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(wire)
	if err != nil {
		t.Fatal(err)
	}
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	collect := func(input []byte) (Prepared, error) {
		return a.Collect(t.Context(), r.Open.Parent, SettlementTarget{}, v1Schedule, CollectionPolicy{Through: 1, MaxWait: time.Minute}, func(context.Context, uint64) ([]byte, error) { return input, nil })
	}
	p, err := collect(wire)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := a.db.Get(proverInputRef(p.ID, 1, SignatureInput))
	if err != nil {
		t.Fatal(err)
	}
	seed := make([]byte, 32)
	seed[31] = 1 // Development Genesis Validator.
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := protocol.SigningDigest(protocol.ResultSigning, &r.Header)
	if err != nil {
		t.Fatal(err)
	}
	other, err := key.Sign(cryptorand.Reader, digest[:], nil)
	if err != nil || bytes.Equal(other, r.Signature) {
		t.Fatal("missing alternate signature", err)
	}
	for _, sig := range []protocol.NativeSignature{r.Signature, other} {
		if err := protocol.VerifySignature(protocol.SignaturePolicyFor(1), protocol.ResultSigning, &r.Header, sig, r.SignerKeys[1]); err != nil {
			t.Fatal(err)
		}
	}
	r.Signature = other
	alternative, err := protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.Delete(objectKey('o', common.Hash(ref))); err != nil {
		t.Fatal(err)
	}
	if _, err := collect(alternative); !errors.Is(err, errUnusableArtifact) || !strings.Contains(err.Error(), "original prover input") {
		t.Fatal("wrong repair failure", err)
	}
	if _, err := a.PreparedInput(p.ID, 1, SignatureInput); !errors.Is(err, errUnusableArtifact) {
		t.Fatal("replaced original signature", err)
	}
	if repaired, err := collect(wire); err != nil || !reflect.DeepEqual(repaired, p) {
		t.Fatal("original preimage did not repair Batch", err)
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
	target := SettlementTarget{ChainID: "1"}
	second := SettlementTarget{ChainID: "2"}
	collect := func(end uint64, target SettlementTarget) Prepared {
		p, err := a.Collect(t.Context(), heads[0], target, v1Schedule, CollectionPolicy{Through: end, MaxWait: time.Minute}, load)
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
	coverage := RecoveryCoverage{manifests: SettledManifests{longer.Manifest}, accepted: common.Hash{7}, domains: [2]string{"a", "b"}}
	release := func(p Prepared, target SettlementTarget) error {
		return a.ReleasePreparedSignatures(t.Context(), p.ID, target, coverage, installed, allowPreparedRelease)
	}
	wrong := func(h uint64) (protocol.ReplayRecord, error) { r, e := installed(h); r.Header.Time++; return r, e }
	if err := a.ReleasePreparedSignatures(t.Context(), first.ID, target, coverage, wrong, allowPreparedRelease); err == nil {
		t.Fatal("released unrelated history")
	}
	if err := a.ReleasePreparedSignatures(t.Context(), first.ID, target, RecoveryCoverage{}, installed, allowPreparedRelease); err == nil {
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
	// Returning the same task via --next must renew this target's claim
	// while the second owner still keeps the witness available.
	local := func(h uint64) (protocol.Head, error) { return heads[h], nil }
	policy := CollectionPolicy{Through: 2, MaxWait: time.Minute}
	_, next, err := a.ResumeRange(t.Context(), heads[0], target, v1Schedule, local, policy, true)
	if err != nil || next == nil || next.ID != first.ID {
		t.Fatal("resume shared task", err)
	}
	if err := release(first, second); err != nil {
		t.Fatal(err)
	}
	if _, err := a.PreparedInput(first.ID, 1, SignatureInput); err != nil {
		t.Fatal("resumed target lost custody", err)
	}
	if err := release(first, target); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.ResumeRange(t.Context(), heads[0], target, v1Schedule, local, policy, true); !errors.Is(err, ErrPreparedInputReleased) {
		t.Fatal("returned permanently retired task", err)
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

func TestRetiredBatchDeterministicCut(t *testing.T) {
	for _, cut := range []string{"version", "size"} {
		t.Run(cut, func(t *testing.T) {
			raw, heads := mixedRecords(t)
			schedule, end := v1Schedule, uint64(1)
			if cut == "size" {
				raw, heads, _ = segmentLimitRecords(t)
				end = 2
			} else {
				second, err := protocol.DecodeRecord(raw[2])
				if err != nil {
					t.Fatal(err)
				}
				second.Open.ProtocolVersion = 2
				testda.RecommitRecord(t, second)
				raw[2], err = second.MarshalSSZ()
				if err != nil {
					t.Fatal(err)
				}
				schedule, err = protocol.NewSchedule(1, 0, []protocol.ProtocolUpgrade{{Timestamp: second.Open.ExecutionTime, Version: 2}})
				if err != nil {
					t.Fatal(err)
				}
			}
			load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
			installed := func(h uint64) (protocol.ReplayRecord, error) {
				r, err := protocol.DecodeRecord(raw[h])
				if err != nil {
					return protocol.ReplayRecord{}, err
				}
				return r.ReplayInputs()
			}
			owner := SettlementTarget{Instance: common.Hash{1}}
			next := SettlementTarget{Instance: common.Hash{2}}
			policy := CollectionPolicy{Through: end, MaxWait: time.Minute, Compress: true, ReadInstalled: load}
			dir := t.TempDir()
			a, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			old, err := a.Collect(t.Context(), heads[0], owner, schedule, policy, load)
			if err != nil || old.Manifest.EndHeight != end {
				t.Fatal("initial batch", err)
			}
			coverage := RecoveryCoverage{manifests: SettledManifests{old.Manifest}, accepted: common.Hash{7}, domains: [2]string{"a", "b"}}
			if err := a.ReleasePreparedSignatures(t.Context(), old.ID, owner, coverage, installed, allowPreparedRelease); err != nil {
				t.Fatal(err)
			}
			policy.Through = end + 1
			for range 2 {
				if err := a.Close(); err != nil {
					t.Fatal(err)
				}
				a, err = OpenArchive(dir, false)
				if err != nil {
					t.Fatal(err)
				}
				_, err = a.Collect(t.Context(), heads[0], next, schedule, policy, load)
				if !errors.Is(err, ErrPreparedInputReleased) || !strings.Contains(err.Error(), old.ID.Hex()) ||
					!strings.Contains(err.Error(), fmt.Sprintf("H1-H%d", end)) || !strings.Contains(err.Error(), "--none") {
					t.Errorf("missing diagnosis for retired %s cut: %v", cut, err)
				}
				if pending, err := a.pendingCollection(); err != nil || pending.End != 0 {
					t.Fatal("retired duplicate blocked replanning", err)
				}
			}
			defer func() { _ = a.Close() }()
			if cut == "size" {
				policy.Through = 1
			} else {
				policy.Compress = false
			}
			p, err := a.Collect(t.Context(), heads[0], next, schedule, policy, load)
			if err != nil || p.ID == old.ID || p.Manifest.EndHeight != 1 {
				t.Fatal("explicit replan", err)
			}
			if cut == "version" {
				if err := p.Manifest.CheckReplayCommitments(old.Manifest); err != nil {
					t.Fatal("NONE changed the history", err)
				}
			}
			if _, err := a.PreparedInput(old.ID, 1, SignatureInput); !errors.Is(err, ErrPreparedInputReleased) {
				t.Fatal("reopened retired witness", err)
			}
		})
	}
}

func TestRetiredBatchReplanning(t *testing.T) {
	raw, heads := mixedRecords(t)
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	installed := func(h uint64) (protocol.ReplayRecord, error) {
		r, err := protocol.DecodeRecord(raw[h])
		if err != nil {
			return protocol.ReplayRecord{}, err
		}
		return r.ReplayInputs()
	}
	t.Run("earlier candidate after restart", func(t *testing.T) {
		dir := t.TempDir()
		a, err := OpenArchive(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		first := SettlementTarget{Instance: common.Hash{1}}
		second := SettlementTarget{Instance: common.Hash{2}}
		third := SettlementTarget{Instance: common.Hash{3}}
		policy := CollectionPolicy{Through: 2, MaxWait: time.Minute,
			InstalledHead: func(_ context.Context, h uint64) (protocol.Head, error) { return heads[h], nil },
		}
		long, err := a.Collect(t.Context(), heads[0], first, v1Schedule, policy, load)
		if err != nil || long.Manifest.EndHeight != 2 {
			t.Fatal("prepare H1-H2", err)
		}
		policy.Through = 1
		short, err := a.Collect(t.Context(), heads[0], second, v1Schedule, policy, load)
		if err != nil || short.Manifest.EndHeight != 1 {
			t.Fatal("prepare H1", err)
		}
		coverage := RecoveryCoverage{manifests: SettledManifests{short.Manifest}, accepted: common.Hash{7}, domains: [2]string{"a", "b"}}
		if err := a.ReleasePreparedSignatures(t.Context(), short.ID, second, coverage, installed, allowPreparedRelease); err != nil {
			t.Fatal(err)
		}
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		a, err = OpenArchive(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = a.Close() }()
		policy.Through = 2
		retired := func(_ context.Context, h uint64) ([]byte, error) {
			t.Fatalf("requested retired source signature at H%d", h)
			return nil, nil
		}
		for _, target := range []SettlementTarget{first, third} {
			got, err := a.Collect(t.Context(), heads[0], target, v1Schedule, policy, retired)
			if err != nil || !reflect.DeepEqual(got, long) {
				t.Fatal("lost intact earlier candidate", err)
			}
		}
		if owners, err := a.inputOwners(long); err != nil || !owners[first.Key()] || !owners[third.Key()] || owners[second.Key()] {
			t.Fatal("wrong owners after reuse", owners, err)
		}
		if _, err := a.Collect(t.Context(), heads[0], second, v1Schedule, policy, retired); !errors.Is(err, ErrPreparedInputReleased) {
			t.Fatal("replaced a retired target-specific selection", err)
		}
	})
	for _, probe := range []string{"hit", "miss"} {
		t.Run(probe, func(t *testing.T) {
			dir := t.TempDir()
			a, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			owner := SettlementTarget{Instance: common.Hash{1}}
			next := SettlementTarget{Instance: common.Hash{2}}
			policy := CollectionPolicy{Through: 1, MaxWait: time.Minute}
			old, err := a.Collect(t.Context(), heads[0], owner, v1Schedule, policy, load)
			if err != nil {
				t.Fatal(err)
			}
			coverage := RecoveryCoverage{manifests: SettledManifests{old.Manifest}, accepted: common.Hash{7}, domains: [2]string{"a", "b"}}
			if err := a.ReleasePreparedSignatures(t.Context(), old.ID, owner, coverage, installed, allowPreparedRelease); err != nil {
				t.Fatal(err)
			}
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			a, err = OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			policy.ReadInstalled = load
			if probe == "miss" {
				policy.ReadInstalled = func(context.Context, uint64) ([]byte, error) { return nil, nil }
			}
			if err := a.SetPreparedWitnessPin(old.ID, common.Hash{9}, true); !errors.Is(err, ErrPreparedInputReleased) {
				t.Fatal("retired witness was available for pinning", err)
			}
			// The same signed history and boundary produce the retired ID.
			if _, err := a.Collect(t.Context(), heads[0], next, v1Schedule, policy, load); !errors.Is(err, ErrPreparedInputReleased) {
				t.Errorf("refreeze of retired ID: %v", err)
			}
			if deadline, _, err := a.SealExpiredCollection(t.Context(), v1Schedule); err != nil || !deadline.IsZero() {
				t.Fatalf("retired duplicate left an active collection: %v %v", deadline, err)
			}
			policy.Through = 2
			p, err := a.Collect(t.Context(), heads[0], next, v1Schedule, policy, load)
			if err != nil || p.ID == old.ID || p.Manifest.EndHeight != 2 {
				t.Fatalf("independent replan stopped at H%d: %v", p.Manifest.EndHeight, err)
			}
			if _, err := a.PreparedInput(p.ID, 1, SignatureInput); err != nil {
				t.Fatal("new batch missing its witness", err)
			}
			if _, err := a.PreparedInput(old.ID, 1, SignatureInput); !errors.Is(err, ErrPreparedInputReleased) {
				t.Fatal("new batch reopened retired witness", err)
			}
			_, directErr := a.Collect(t.Context(), heads[0], owner, v1Schedule, policy, load)
			_, cursorErr := a.ResumeCovered(t.Context(), heads[0], owner, v1Schedule, func(h uint64) (protocol.Head, error) { return heads[h], nil }, nil)
			for _, err := range []error{directErr, cursorErr} {
				if !errors.Is(err, ErrPreparedInputReleased) || !strings.Contains(err.Error(), old.ID.Hex()) || !strings.Contains(err.Error(), "Accepted") || strings.Contains(err.Error(), "--none") {
					t.Error("expected diagnosis for a retired selection", err)
				}
			}
		})
	}
}

func TestCrossTargetCandidateOrdering(t *testing.T) {
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	freeze := func(target byte, end uint64, compress bool) Prepared {
		t.Helper()
		p, err := a.Collect(t.Context(), heads[0], SettlementTarget{Instance: common.Hash{target}}, v1Schedule, CollectionPolicy{Through: end, MaxWait: time.Minute, Compress: compress}, load)
		if err != nil || p.Manifest.EndHeight != end {
			t.Fatal(err)
		}
		return p
	}
	long := freeze(1, 2, true)
	other := freeze(2, 2, false)
	if long.ID == other.ID {
		t.Fatal("expected two encodings")
	}
	if bytes.Compare(long.ID[:], other.ID[:]) > 0 {
		long, other = other, long
	}
	short := freeze(3, 1, true)
	policy := CollectionPolicy{Through: 2, MaxWait: time.Minute, ReadInstalled: load}
	for i, want := range []Prepared{long, other, short} {
		got, err := a.Collect(t.Context(), heads[0], SettlementTarget{Instance: common.Hash{byte(i + 4)}}, v1Schedule, policy, func(context.Context, uint64) ([]byte, error) { return nil, errors.New("unexpected fresh read") })
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("candidate %d got %s want %s: %v", i, got.ID, want.ID, err)
		}
		if err := a.db.Delete(binary.BigEndian.AppendUint32(objectKey('b', want.ID), 0)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOptionalBatchResumedPrefix(t *testing.T) {
	raw, heads := mixedRecords(t)
	first, second := SettlementTarget{Instance: common.Hash{1}}, SettlementTarget{Instance: common.Hash{2}}
	for _, tc := range []struct {
		name                     string
		differentPrefix, expired bool
		wantReuse, wantPending   bool
	}{
		{name: "matching", wantReuse: true},
		{name: "different H1", differentPrefix: true, wantPending: true},
		{name: "expired", expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := OpenArchive(t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			policy := CollectionPolicy{Through: 2, MaxWait: time.Minute}
			frozen, err := a.Collect(t.Context(), heads[0], first, v1Schedule, policy, func(_ context.Context, h uint64) ([]byte, error) {
				return raw[h], nil
			})
			if err != nil {
				t.Fatal(err)
			}
			prefix := raw[1]
			if tc.differentPrefix {
				r, err := protocol.DecodeRecord(prefix)
				if err != nil {
					t.Fatal(err)
				}
				r.Header.Time++
				prefix, err = protocol.MarshalSSZ(r)
				if err != nil {
					t.Fatal(err)
				}
			}
			unavailable := errors.New("H2 unavailable")
			load := func(_ context.Context, h uint64) ([]byte, error) {
				if h == 1 {
					return prefix, nil
				}
				return nil, unavailable
			}
			policy.InstalledHead = func(context.Context, uint64) (protocol.Head, error) { return protocol.Head{}, nil }
			if _, err := a.Collect(t.Context(), heads[0], second, v1Schedule, policy, load); !errors.Is(err, unavailable) {
				t.Fatal("expected interrupted collection", err)
			}
			before, err := a.pendingCollection()
			if err != nil || before.End != 1 || before.Target != second {
				t.Fatal("missing accepted prefix", err)
			}
			if tc.expired {
				expirePending(t, a)
			}
			policy.MaxWait = time.Hour
			policy.InstalledHead = func(ctx context.Context, h uint64) (protocol.Head, error) {
				if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(before.Deadline) || h != 2 || tc.expired {
					t.Fatalf("unexpected probe H%d at %s, original deadline %s", h, deadline, before.Deadline)
				}
				return heads[h], nil
			}
			got, err := a.Collect(t.Context(), heads[0], second, v1Schedule, policy, load)
			switch {
			case tc.wantReuse:
				if err != nil || !reflect.DeepEqual(got, frozen) {
					t.Fatal("lost frozen task", err)
				}
			case tc.wantPending:
				if !errors.Is(err, unavailable) {
					t.Fatal("adopted an inconsistent tail", err)
				}
			default:
				if err != nil || got.Manifest.EndHeight != 1 || !got.CollectionStartedAt.Equal(before.First) {
					t.Fatal("did not seal the original prefix", err)
				}
			}
			after, err := a.pendingCollection()
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantPending {
				if !reflect.DeepEqual(after, before) {
					t.Fatal("changed the pending prefix")
				}
			} else if !after.First.IsZero() {
				t.Fatal("left the prefix active after selection")
			}
			owners, err := a.inputOwners(frozen)
			if err != nil || !owners[first.Key()] || owners[second.Key()] != tc.wantReuse {
				t.Fatal("incorrect shared custody", owners, err)
			}
		})
	}
}

type preparedReads struct {
	ethdb.KeyValueStore
	reads map[string]int
}

func (db preparedReads) Get(key []byte) ([]byte, error) {
	db.reads[string(key)]++
	return db.KeyValueStore.Get(key)
}

func TestSelectedBatchCatchup(t *testing.T) {
	raw, heads := mixedRecords(t)
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	target := SettlementTarget{Instance: common.Hash{1}}
	retired := errors.New("source retired H1")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"repair", nil},
		{"retired", retired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			policy := CollectionPolicy{MaxWait: time.Minute}
			freeze := func(owner SettlementTarget, end uint64) Prepared {
				t.Helper()
				policy.Through = end
				p, err := a.Collect(t.Context(), heads[0], owner, v1Schedule, policy, load)
				if err != nil || p.Manifest.EndHeight != end {
					t.Fatal("freeze through", end, err)
				}
				return p
			}
			original := freeze(target, 2)
			freeze(SettlementTarget{Instance: common.Hash{2}}, 1)
			freeze(SettlementTarget{Instance: common.Hash{3}}, 3)
			if err := a.db.Delete(binary.BigEndian.AppendUint32(objectKey('b', original.ID), 0)); err != nil {
				t.Fatal(err)
			}
			// H2 installs while the Builder probes the longer optional task.
			// At that point H1 is intact but H1-H2 must take precedence.
			caughtUp := false
			policy.InstalledHead = func(_ context.Context, h uint64) (protocol.Head, error) {
				if h == 3 {
					caughtUp = true
					return protocol.Head{}, nil
				}
				if h == 2 && !caughtUp {
					return protocol.Head{}, nil
				}
				return heads[h], nil
			}
			got, err := a.Collect(t.Context(), heads[0], target, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return load(ctx, h)
			})
			if !errors.Is(err, tc.err) || err == nil && !reflect.DeepEqual(got, original) {
				t.Fatalf("expected the selected task or its repair error, got H%d: %v", got.Manifest.EndHeight, err)
			}
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			a, err = OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			after, ok, err := a.selected(heads[0], taskSlot(1, target))
			if err != nil || !ok || !reflect.DeepEqual(after, original) {
				t.Fatal("lost original selection on restart", err)
			}
			end, err := a.CoveredHead(heads[0], target, v1Schedule, func(h uint64) (protocol.Head, error) { return heads[h], nil })
			if err != nil || tc.err == nil && end != heads[2] || tc.err != nil && end != heads[0] {
				t.Fatal("incorrect coverage after repair", end.H, err)
			}
		})
	}
}

func TestSelectedBatchCatchupAfterDamagedAlternative(t *testing.T) {
	for _, tc := range []struct {
		name        string
		otherEnd    uint64
		onLocalRead bool
	}{
		{"during H3 probe", 3, false},
		{"during local verification", 3, true},
		{"only selected task eligible", 5, true}, // H5 exceeds the requested H4.
	} {
		t.Run(tc.name, func(t *testing.T) {
			testSelectedBatchCatchup(t, tc.otherEnd, tc.onLocalRead)
		})
	}
}

func testSelectedBatchCatchup(t *testing.T, otherEnd uint64, onLocalRead bool) {
	t.Helper()
	raw, heads := mixedRecords(t)
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	a, err := OpenArchive(dir, false)
	check(err)
	defer func() { _ = a.Close() }()
	owner := SettlementTarget{Instance: common.Hash{1}}
	other := SettlementTarget{Instance: common.Hash{2}}
	policy := CollectionPolicy{MaxWait: time.Minute, Through: 2, Compress: true}
	original, err := a.Collect(t.Context(), heads[0], owner, v1Schedule, policy, load)
	check(err)
	policy.Through = otherEnd
	backup, err := a.Collect(t.Context(), heads[0], other, v1Schedule, policy, load)
	check(err)
	signature, err := a.PreparedInput(original.ID, 1, SignatureInput)
	check(err)

	// The online source stalls with a durable H1 replacement prefix.
	policy.Through = 4
	policy.InstalledHead = func(context.Context, uint64) (protocol.Head, error) { return protocol.Head{}, nil }
	policy.WatchTail = func(uint64) {}
	paused := errors.New("source paused")
	_, err = a.Collect(t.Context(), heads[0], owner, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
		if h > 1 {
			return nil, paused
		}
		return load(ctx, h)
	})
	if !errors.Is(err, paused) {
		t.Fatal("expected interrupted collection", err)
	}
	pending, err := a.pendingCollection()
	check(err)
	if pending.End != 1 || pending.expired() {
		t.Fatal("missing durable H1 prefix")
	}
	// Both tasks lose the shared H1 object but retain its reference.
	key, err := a.db.Get(proverInputRef(original.ID, 1, SignatureInput))
	check(err)
	shared, err := a.db.Get(proverInputRef(backup.ID, 1, SignatureInput))
	check(err)
	if !bytes.Equal(key, shared) {
		t.Fatal("expected shared H1 signature")
	}
	object := objectKey('o', common.Hash(key))
	check(a.db.Delete(object))
	check(a.Close())
	a, err = OpenArchive(dir, false)
	check(err)

	// Advance the source to H4 at the first read of the missing signature.
	// This can happen after all optional headers have already been probed.
	reads := make(map[string]int)
	a.db = preparedReads{a.db, reads}
	caughtUp := false
	policy.InstalledHead = func(ctx context.Context, h uint64) (protocol.Head, error) {
		if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(pending.Deadline) {
			t.Fatal("lost the original deadline", deadline)
		}
		if onLocalRead {
			caughtUp = reads[string(object)] > 0
		} else if h == 3 {
			caughtUp = true
		}
		if h > 1 && !caughtUp {
			return protocol.Head{}, nil
		}
		return heads[h], nil
	}
	policy.WatchTail = func(h uint64) { t.Fatalf("watched damaged task at H%d", h) }
	got, err := a.Collect(t.Context(), heads[0], owner, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
		if !caughtUp && reads[string(object)] == 0 {
			t.Fatalf("requested H%d before the source caught up", h)
		}
		return load(ctx, h)
	})
	check(err)
	if !caughtUp || !reflect.DeepEqual(got, original) {
		t.Fatalf("expected the original H2 task after catch-up, got H%d", got.Manifest.EndHeight)
	}
	check(a.Close())
	a, err = OpenArchive(dir, false)
	check(err)
	selected, ok, err := a.selected(heads[0], taskSlot(1, owner))
	check(err)
	if !ok || !reflect.DeepEqual(selected, original) {
		t.Fatal("lost the original selection on restart")
	}
	page, err := a.List(0)
	check(err)
	if len(page.IDs) != 3 {
		t.Fatal("missing separately sealed H1 prefix", page.IDs)
	}
	prefix, err := a.Get(page.IDs[2])
	check(err)
	if prefix.Manifest.EndHeight != 1 || !prefix.CollectionStartedAt.Equal(pending.First) {
		t.Fatal("incorrect replacement prefix", prefix.Manifest.EndHeight)
	}
	for _, task := range []struct {
		id     common.Hash
		target SettlementTarget
	}{{original.ID, owner}, {backup.ID, other}, {prefix.ID, owner}} {
		owned, err := a.Get(task.id)
		check(err)
		owners, err := a.inputOwners(owned)
		check(err)
		data, err := a.PreparedInput(task.id, 1, SignatureInput)
		check(err)
		if len(owners) != 1 || !owners[task.target.Key()] || !bytes.Equal(data, signature) {
			t.Fatal("incorrect custody or signature", task.id, owners)
		}
	}
}

func TestWatchBeforeOptionalRepair(t *testing.T) {
	raw, heads := mixedRecords(t)
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	ctx := t.Context()
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	policy := CollectionPolicy{Through: 2, MaxWait: time.Minute}
	original, err := a.Collect(ctx, heads[0], SettlementTarget{Instance: common.Hash{1}}, v1Schedule, policy, load)
	if err != nil {
		t.Fatal(err)
	}
	policy.Through = 1
	short, err := a.Collect(ctx, heads[0], SettlementTarget{Instance: common.Hash{2}}, v1Schedule, policy, load)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.Delete(binary.BigEndian.AppendUint32(objectKey('b', short.ID), 0)); err != nil {
		t.Fatal(err)
	}
	var watched uint64
	ready := false
	policy.Through = 2
	policy.WatchTail = func(h uint64) { watched = h }
	policy.InstalledHead = func(_ context.Context, h uint64) (protocol.Head, error) {
		if h == 2 && !ready {
			return protocol.Head{}, nil
		}
		return heads[h], nil
	}
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	policy.ReadInstalled = func(ctx context.Context, h uint64) ([]byte, error) {
		if h != 1 || watched != 2 {
			t.Fatalf("repair at H%d began with watch H%d", h, watched)
		}
		// The watcher cancels the outstanding signed read on catch-up.
		ready = true
		cancel()
		return nil, ctx.Err()
	}
	owner := SettlementTarget{Instance: common.Hash{3}}
	if _, err := a.Collect(attempt, heads[0], owner, v1Schedule, policy, load); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	got, err := a.Collect(ctx, heads[0], owner, v1Schedule, policy, func(context.Context, uint64) ([]byte, error) { t.Fatal("unnecessary signed read"); return nil, nil })
	if err != nil || !reflect.DeepEqual(got, original) {
		t.Fatal("lost complete task", err)
	}
}

func TestFutureSelectedTailKeepsCoverage(t *testing.T) {
	raw, heads := mixedRecords(t)
	for _, mode := range []string{"existing short task", "local deadline"} {
		t.Run(mode, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			dir := t.TempDir()
			a, err := OpenArchive(dir, false)
			check(err)
			defer func() { _ = a.Close() }()
			load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
			owner := SettlementTarget{Instance: common.Hash{1}}
			policy := CollectionPolicy{Through: 2, MaxWait: time.Minute}
			original, err := a.Collect(ctx, heads[0], owner, v1Schedule, policy, load)
			check(err)
			if mode == "existing short task" {
				short := policy
				short.Through = 1
				_, err := a.Collect(ctx, heads[0], SettlementTarget{Instance: common.Hash{2}}, v1Schedule, short, load)
				check(err)
			}
			policy.InstalledHead = func(_ context.Context, h uint64) (protocol.Head, error) {
				if h == 2 {
					return protocol.Head{}, nil
				}
				return heads[h], nil
			}
			policy.MaxWait = time.Nanosecond
			_, err = a.Collect(ctx, heads[0], owner, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
				if mode == "existing short task" || h != 1 {
					t.Fatalf("unexpected signed H%d", h)
				}
				return load(ctx, h)
			})
			if !errors.Is(err, ErrSelectedTailPending) {
				t.Fatal("expected pending selection", err)
			}
			check(a.Close())
			a, err = OpenArchive(dir, false)
			check(err)
			installed := func(h uint64) (protocol.Head, error) { return heads[h], nil }
			end, err := a.CoveredHead(heads[0], owner, v1Schedule, installed)
			check(err)
			if end != heads[2] {
				t.Errorf("temporary 404 shortened coverage to H%d", end.H)
			}
			page, err := a.List(0)
			check(err)
			if len(page.IDs) != 2 || page.IDs[0] != original.ID {
				t.Fatal("missing custody after restart")
			}
			if mode == "local deadline" {
				key := append(objectKey(inputOwnerPrefix, page.IDs[1]), owner.Key()...)
				if ref, err := a.db.Get(key); err != nil || len(ref) != 0 {
					t.Fatal("lost locally sealed prefix", err)
				}
			}
		})
	}
}
