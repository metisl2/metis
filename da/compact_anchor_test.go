package da

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
)

var (
	genesisPublished = common.HexToHash("0x37f0e40b3f3b580c12a7f2832b2328e2ef047f3b6d29a04d04a86d486c21b20f")
	matrixPublished  = common.Hash(bytes.Repeat([]byte{0x4d}, common.HashLength))
)

type anchorVectors struct {
	Invalid []struct {
		Name   string
		Parent common.Hash
		Stream hexutil.Bytes
	}
	Anchors []struct {
		Root common.Hash
		SSZ  hexutil.Bytes
	}
	Records []struct {
		Height                                              uint64
		Plan, Parent, Published, Applied, RecordHash, Block common.Hash
		Auth                                                []common.Hash
		AnchorBytes                                         int
		First, Next                                         hexutil.Bytes
	}
	Layouts []struct {
		Cuts    string
		Batches []struct {
			Start, End, L, Q, R                        int
			Hash, ReplayCommitment, AuthListCommitment common.Hash
			Segments                                   []struct{ Count, Q, R int }
		}
	}
	Retries []struct {
		Height                               uint64
		Kind                                 uint8
		Plan, Parent, Published, AnchorBytes int
		SSZ                                  hexutil.Bytes
	}
	RetryStreams []hexutil.Bytes
}

type sourceRecords struct {
	anchorVectors
	wire    [][]byte
	records []protocol.ReplayRecord
}

func loadSourceRecords(t testing.TB) sourceRecords {
	t.Helper()
	v, err := jsonfile.Read[anchorVectors]("../spec/testvectors/da/anchor.json")
	if err != nil || len(v.Records) != 5 || len(v.Layouts) != 81 || len(v.Anchors) != 3 || len(v.Retries) != 6 {
		t.Fatal("incomplete UPDATE vectors", err)
	}
	d := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/source-history.tar.gz", d, "1.ssz", "2.ssz", "3.ssz", "4.ssz", "5.ssz")
	source := sourceRecords{anchorVectors: v}
	for _, row := range v.Records {
		wire, err := os.ReadFile(filepath.Join(d, fmt.Sprintf("%d.ssz", row.Height)))
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(wire)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := r.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		source.wire = append(source.wire, wire)
		source.records = append(source.records, replay)
	}
	return source
}

func (v sourceRecords) anchor(root common.Hash) ([]byte, error) {
	for _, a := range v.Anchors {
		if root == a.Root {
			return a.SSZ, nil
		}
	}
	return nil, errors.New("unknown anchor")
}

// The expected extents and both folds are computed from the signed SSZ by
// the shared vector generator, independently of the Go projection.
func TestCompactAnchorLayouts(t *testing.T) {
	v := loadSourceRecords(t)

	previous := protocol.CommitResult(0)
	published, applied := genesisPublished, genesisPublished
	for i, row := range v.Records {
		record := &v.records[i]
		if row.Height != uint64(i+1) || row.Parent != published || row.Plan != record.BuildContext().PublicationPlan {
			t.Fatalf("H%d input differs", i+1)
		}
		wire := v.wire[i]
		unsigned := wire[binary.LittleEndian.Uint32(wire):binary.LittleEndian.Uint32(wire[4:])]
		identity, err := protocol.ReplayRecordHash(row.Height, unsigned)
		if err != nil || identity != row.RecordHash {
			t.Fatal(row.Height, "record hash", err)
		}
		roots, err := record.AuthRoots()
		if err != nil || !slices.Equal(roots, row.Auth) {
			t.Fatal(row.Height, "auth roots", err)
		}
		update, next := record.Publication(published)
		if protocol.CommitResult(record.Header.Kind) == protocol.Normal {
			applied = published
		}
		if next != row.Published || applied != row.Applied || update != (row.AnchorBytes == 252) {
			t.Fatal(row.Height, "anchor transition")
		}
		for _, layout := range []struct {
			kind   protocol.CommitResult
			prefix []byte
		}{{0, row.First}, {previous, row.Next}} {
			raw := appendCompact(nil, record, layout.kind)
			if !bytes.HasPrefix(raw, layout.prefix) || !bytes.Equal(raw[len(layout.prefix):], record.OriginalInput) {
				t.Fatalf("wrong H%d prefix or tail after %d", row.Height, layout.kind)
			}
		}
		published, previous = next, protocol.CommitResult(record.Header.Kind)
	}
	seen := make(map[string]bool)
	for _, layout := range v.Layouts {
		if len(layout.Cuts) != 4 || seen[layout.Cuts] {
			t.Fatal("invalid layout", layout.Cuts)
		}
		seen[layout.Cuts] = true
		charged, height := 0, 1
		published = genesisPublished
		for _, batch := range layout.Batches {
			if height != batch.Start {
				t.Fatal("batch gap", layout.Cuts)
			}
			parent := published
			var segments []byte
			q, r := 8, 8
			for _, seg := range batch.Segments {
				var encoder segmentEncoder
				var prev protocol.CommitResult
				expanded := 0
				for range seg.Count {
					row := v.Records[height-1]
					record := &v.records[height-1]
					raw := appendCompact(nil, record, prev)
					var anchor []byte
					if row.AnchorBytes != 0 {
						anchor, _ = v.anchor(row.Plan)
					}
					if err := encoder.append(raw, anchor, false); err != nil {
						t.Fatal(err)
					}
					expanded += 4 + record.SizeSSZ() + len(anchor)
					charged += len(anchor)
					prev = protocol.CommitResult(record.Header.Kind)
					height++
				}
				if encoder.raw.Len() != seg.Q || expanded != seg.R {
					t.Fatal("segment limits", layout.Cuts)
				}
				q += seg.Q
				r += seg.R
				var err error
				segments, err = encoder.seal(segments)
				if err != nil {
					t.Fatal(err)
				}
			}
			stream, err := frameProvenSegments(segments, nil)
			if err != nil || len(stream) != batch.L || q != batch.Q || r != batch.R || sha256.Sum256(stream) != batch.Hash || height-1 != batch.End {
				t.Fatal("BatchStream", layout.Cuts, batch.Start, err)
			}
			first, last := v.records[batch.Start-1].Header, v.records[batch.End-1].Header
			m := BatchManifest{NetworkInstanceID: first.NetworkInstanceID, StartHeight: first.Height, EndHeight: last.Height, StartExecutionTime: first.ExecutionTime, EndExecutionTime: last.ExecutionTime,
				ParentBlockID: first.ParentID, LastBlockID: v.Records[batch.End-1].Block, ReplayCommitment: batch.ReplayCommitment, AuthListCommitment: batch.AuthListCommitment}
			got, keys, err := recoverStream(stream, v1Schedule, parent, &m)
			if err != nil || len(got) != batch.End-batch.Start+1 || len(keys) != 0 {
				t.Fatalf("cuts=%s H%d-H%d: %v", layout.Cuts, batch.Start, batch.End, err)
			}
			for i, entry := range got {
				index := batch.Start + i - 1
				row := v.Records[index]
				if !entry.EqualInputs(&v.records[index]) || len(entry.Anchor) != row.AnchorBytes {
					t.Fatal(layout.Cuts, row.Height, "restoration")
				}
				_, published = entry.Publication(published)
				if published != row.Published {
					t.Fatal(layout.Cuts, row.Height, "wrong P")
				}
			}
		}
		if charged != 1008 || height != 6 {
			t.Fatal("missing UPDATE", layout.Cuts)
		}
	}
}

func TestCompactAnchorRetryBatches(t *testing.T) {
	v := loadSourceRecords(t)
	if len(v.RetryStreams) != 3 {
		t.Fatal("missing retry batches")
	}
	published := v.Anchors[0].Root
	var charged, index int
	for batch, count := range []int{2, 3, 1} {
		stream := v.RetryStreams[batch]
		rows, err := DecodeProvenReplay(stream, v1Schedule, published)
		if err != nil || len(rows) != count {
			t.Fatalf("batch %d: %d rows, %v", batch+1, len(rows), err)
		}
		var enc segmentEncoder
		var previous protocol.CommitResult
		for _, r := range rows {
			step := v.Retries[index]
			raw, err := protocol.MarshalSSZ(&r.ReplayRecord)
			if err != nil || !bytes.Equal(raw, step.SSZ) || r.Header.Height != step.Height || r.Header.Kind != step.Kind ||
				published != v.Anchors[step.Parent].Root || r.BuildContext().PublicationPlan != v.Anchors[step.Plan].Root {
				t.Fatal("retry inputs", step.Height, err)
			}
			update, next := r.Publication(published)
			if update != (step.AnchorBytes == 252) || next != v.Anchors[step.Published].Root ||
				len(r.Anchor) != step.AnchorBytes || update && !bytes.Equal(r.Anchor, v.Anchors[step.Plan].SSZ) {
				t.Fatal("retry publication", step.Height)
			}
			if err := enc.append(appendCompact(nil, &r.ReplayRecord, previous), r.Anchor, false); err != nil {
				t.Fatal(err)
			}
			published, previous = next, protocol.CommitResult(r.Header.Kind)
			charged += len(r.Anchor)
			index++
		}
		seg, err := enc.seal(nil)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := frameProvenSegments(seg, nil)
		if err != nil || !bytes.Equal(encoded, stream) {
			t.Fatal("retry framing", batch+1, err)
		}
	}
	if charged != 1008 {
		t.Fatal("wrong repeated UPDATE charge", charged)
	}
}

// Build a single Segment independently of the incremental soft target.
func (v sourceRecords) segment(t testing.TB, n int, compress bool) []byte {
	t.Helper()
	var enc segmentEncoder
	var prior protocol.CommitResult
	for i, r := range v.records[:n] {
		var anchor []byte
		if v.Records[i].AnchorBytes != 0 {
			anchor, _ = v.anchor(r.BuildContext().PublicationPlan)
		}
		if err := enc.append(appendCompact(nil, &r, prior), anchor, compress); err != nil {
			t.Fatal(err)
		}
		prior = protocol.CommitResult(r.Header.Kind)
	}
	seg, err := enc.seal(nil)
	if err != nil {
		t.Fatal(err)
	}
	return seg
}

func TestCompactAnchorCarriers(t *testing.T) {
	v := loadSourceRecords(t)

	var requested []common.Hash
	read := func(root common.Hash) ([]byte, error) { requested = append(requested, root); return v.anchor(root) }
	direct, blobs, err := BuildBatch(v.wire, v1Schedule, genesisPublished, read)
	a, b := v.Anchors[1].Root, v.Anchors[2].Root
	if err != nil || !slices.Equal(requested, []common.Hash{a, b, b, b}) || direct.EncodedLength != 1_989_223 || len(blobs) != 16 {
		t.Fatal(direct, len(blobs), requested, err)
	}
	rows, keys, err := RecoverBatchWithKeys(direct, blobs, nil, v1Schedule, genesisPublished)
	if err != nil || len(rows) != 5 || len(keys) != 0 {
		t.Fatal(err)
	}
	for i, row := range rows {
		if !row.EqualInputs(&v.records[i]) || len(row.Anchor) != v.Records[i].AnchorBytes {
			t.Fatal("wrong carrier", i)
		}
	}
	matched, err := direct.MatchPublication(t.Context(), v1Schedule, genesisPublished, func(h uint64) (protocol.ReplayRecord, error) { return v.records[h-1], nil })
	if err != nil || !matched {
		t.Fatal("publication mismatch", err)
	}
	for _, compress := range []bool{false, true} {
		requested = nil
		parent := v.records[0].BuildContext().Parent
		batch := batchStream{published: genesisPublished, previous: replayLink{parent: parent}}
		for i, r := range v.Records {
			in, err := batch.admit(r.Height, v.wire[i], v1Schedule, true, nil, read)
			if err != nil || in == nil || len(in.anchor) != r.AnchorBytes || batch.published != r.Parent || in.published != r.Published {
				t.Fatalf("admission H%d: %v", i+1, err)
			}
			if _, err = batch.commit(in, compress); err != nil || batch.published != r.Published {
				t.Fatal(i, err)
			}
		}
		m, err := batch.finish(parent, 5)
		if err != nil || batch.total+8 != 1_991_006 || !slices.Equal(requested, []common.Hash{a, b, b, b}) || m.CheckReplayCommitments(direct) != nil {
			t.Fatal(batch.total, requested, m, err)
		}
		repacked, content, hashes, err := packManifest(m, batch.stream, batch.keys)
		if err != nil {
			t.Fatal(err)
		}
		got, err := RecoverIndexedBatch(repacked, content, hashes, v1Schedule, genesisPublished)
		if err != nil || len(got) != 5 {
			t.Fatal("incremental recovery", err)
		}
		for i := range got {
			if !got[i].EqualInputs(&v.records[i]) {
				t.Fatal("record changed", i)
			}
		}
		t.Logf("compress=%t L=%d Q=%d R=%d blobs=%d", compress, repacked.EncodedLength, batch.sealedRaw+8, batch.total+8, len(hashes))
	}
}

func TestCompactAnchorInvalid(t *testing.T) {
	v := loadSourceRecords(t)
	want := map[string]string{
		"missing retry preimage":       "missing UPDATE anchor",
		"truncated retry preimage":     "missing UPDATE anchor",
		"anchor inside compact length": "invalid compact record",
		"extra UPDATE byte":            "trailing segment bytes",
		"preimage on INHERIT":          "trailing segment bytes",
	}
	if len(v.Invalid) != len(want) {
		t.Fatal("incomplete preflight vectors")
	}
	// The vectors are complete carriers. Isolate the Segment stream and
	// account for the dictionary before testing the zero-callback boundary.
	visit := func(t *testing.T, stream []byte, parent common.Hash) (int, error) {
		t.Helper()
		if len(stream) < emptyCarrierOverhead {
			t.Fatal("missing carrier framing")
		}
		end := segmentStreamExtentBytes + int(binary.LittleEndian.Uint32(stream))
		if end <= segmentStreamExtentBytes || end > len(stream)-dictionaryCountBytes {
			t.Fatal("invalid segment extent")
		}
		if _, err := decodeDictionary(stream[end:]); err != nil {
			t.Fatal(err)
		}
		delivered := 0
		err := visitCompactSegments(stream[segmentStreamExtentBytes:end], MaxBatchBytes-segmentStreamExtentBytes-len(stream[end:]), parent, func([]byte, []byte, int, bool) error { delivered++; return nil })
		return delivered, err
	}
	control, err := frameProvenSegments(v.segment(t, 2, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := visit(t, control, genesisPublished); err != nil || got != 2 {
		t.Fatal("valid UPDATE carrier", got, err)
	}
	for _, bad := range v.Invalid {
		reason, ok := want[bad.Name]
		if !ok {
			t.Fatal("unknown or duplicate invalid vector", bad.Name)
		}
		delete(want, bad.Name)
		t.Run(bad.Name, func(t *testing.T) {
			if got, err := visit(t, bad.Stream, bad.Parent); got != 0 || err == nil || err.Error() != reason {
				t.Fatalf("delivered %d records, expected %q, got %v", got, reason, err)
			}
			if rows, err := DecodeProvenReplay(bad.Stream, v1Schedule, bad.Parent); rows != nil || err == nil || err.Error() != reason {
				t.Fatalf("public decoder returned %d records and %v", len(rows), err)
			}
		})
	}
	base, err := replayManifest(v.wire[:2], v1Schedule)
	if err != nil {
		t.Fatal(err)
	}
	segment := v.segment(t, 2, false)
	body := segment[22:]
	const h2 = 828
	if binary.LittleEndian.Uint32(body) != 572 || binary.LittleEndian.Uint32(body[h2:]) != 313 || len(body) != h2+569 {
		t.Fatal("incorrect UPDATE lengths")
	}
	withBody := func(raw []byte) []byte {
		s := append(bytes.Clone(segment[:22]), raw...)
		binary.LittleEndian.PutUint64(s[6:], uint64(len(raw)))
		binary.LittleEndian.PutUint64(s[14:], uint64(len(raw)))
		return s
	}
	for _, tc := range []struct {
		name        string
		mutate      func([]byte) []byte
		badBoundary bool
	}{
		{"missing last", func(b []byte) []byte { return b[:len(b)-252] }, true},
		{"short first", func(b []byte) []byte { return slices.Delete(b, h2-1, h2) }, true},
		{"substitute", func(b []byte) []byte { copy(b[len(b)-252:], v.Anchors[1].SSZ); return b }, false},
		{"canonical size", func(b []byte) []byte { binary.LittleEndian.PutUint32(b[h2:], 812); return b }, true},
		{"length includes Anchor", func(b []byte) []byte { binary.LittleEndian.PutUint32(b[h2:], 313+252); return b }, true},
		{"invalid second tag", func(b []byte) []byte { b[h2+4] = 6; return b }, true},
		{"extra after UPDATE", func(b []byte) []byte { return append(b, v.Anchors[2].SSZ...) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := withBody(tc.mutate(bytes.Clone(body)))
			if tc.badBoundary {
				err := visitCompactSegments(changed, MaxBatchBytes, genesisPublished, func([]byte, []byte, int, bool) error { t.Fatal("delivered incomplete Segment"); return nil })
				if err == nil {
					t.Fatal("unexpected valid frame")
				}
			}
			m, blobs, hashes, err := packManifest(base, changed, nil)
			if err != nil || m.VerifyBlobHashes(hashes) != nil {
				t.Fatal(err)
			}
			got, err := RecoverIndexedBatch(m, blobs, hashes, v1Schedule, genesisPublished)
			if err == nil || got != nil || errors.Is(err, ErrBlobMismatch) {
				t.Fatal("wrong failure layer", err)
			}
		})
	}
	for n := range 252 {
		short := body[:len(body)-252+n]
		if err := visitCompactSegments(withBody(short), MaxBatchBytes, genesisPublished, func([]byte, []byte, int, bool) error { t.Fatal("callback before exhaustion"); return nil }); err == nil {
			t.Fatal("truncated UPDATE", n)
		}
	}
	// A repeated CL-only proposal must open B again, including after a
	// Segment boundary. An INHERIT can never carry an extra copy.
	for _, i := range []int{2, 3, 4} {
		m, err := replayManifest(v.wire[i:i+1], v1Schedule)
		if err != nil {
			t.Fatal(err)
		}
		var extra []byte
		if i == 4 {
			extra = v.Anchors[2].SSZ
		}
		modified := appendRecordSegment(nil, &v.records[i], extra)
		rebound, blobs, hashes, err := packManifest(m, modified, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := RecoverIndexedBatch(rebound, blobs, hashes, v1Schedule, v.Records[i].Parent); err == nil || got != nil {
			t.Fatal("wrong conditional suffix", i)
		}
	}
}

func TestDecodedUpdateAuthority(t *testing.T) {
	v := loadSourceRecords(t)
	dir := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/source-history.tar.gz", dir)
	img := testgenesis.ApprovedFrom(t, dir)
	a := img.Anchor()
	parent := protocol.SourcePublication{AnchorRoot: img.GenesisAnchorRoot(), BeaconSlot: a.BeaconSlot, ExecutionNumber: a.Number}
	var entries []ReplayEntry
	for i, r := range v.records {
		var input []byte
		if v.Records[i].AnchorBytes > 0 {
			var err error
			input, err = v.anchor(r.BuildContext().PublicationPlan)
			if err != nil {
				t.Fatal(err)
			}
		}
		entries = append(entries, ReplayEntry{r, input})
	}
	if _, err := CheckUpdates(img, parent, entries); err != nil {
		t.Fatal(err)
	}
	// Rebind the Plan so the SSZ root check succeeds. The installed
	// Ethereum network, fork, time and authentication rules must still hold.
	for _, pos := range []int{8, 80, 112, 248} {
		raw := bytes.Clone(entries[0].Anchor)
		raw[pos] ^= 1
		root, err := genesis.AnchorInputRoot(raw)
		if err != nil {
			t.Fatal(err)
		}
		record, err := protocol.DecodeRecord(v.wire[0])
		if err != nil {
			t.Fatal(err)
		}
		record.Open.PublicationPlan = root
		input, err := record.ReplayInputs()
		if err != nil || input.BuildContext().PublicationPlan != root {
			t.Fatal("test Plan", err)
		}
		if h, err := CheckUpdates(img, parent, []ReplayEntry{{input, raw}}); err == nil || h != 1 {
			t.Fatal("recommitted invalid Anchor", pos, h, err)
		}
	}
	child, err := img.PublishedAnchor(entries[0].Anchor, v.Records[0].Plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []protocol.SourcePublication{
		{AnchorRoot: parent.AnchorRoot, BeaconSlot: child.BeaconSlot, ExecutionNumber: a.Number},
		{AnchorRoot: parent.AnchorRoot, BeaconSlot: a.BeaconSlot, ExecutionNumber: child.Number},
	} {
		if h, err := CheckUpdates(img, p, entries); err == nil || h != 1 {
			t.Fatal("partial successor", err)
		}
	}
}
