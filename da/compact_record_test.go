package da

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

type compactCases struct {
	Same, Split    hexutil.Bytes
	SSZ            []hexutil.Bytes
	InvalidExtents []struct {
		Predicate, Index, Stage uint8
		Tail                    int
		Minimum, Limit          uint64
	}
	CandidateTails struct {
		First, Second int
		Fill          byte
		Cases         []struct {
			Limit             uint64
			Length, Callbacks int
		}
	}
	RepeatedKey struct {
		ID     common.Hash
		Stream hexutil.Bytes
		SSZ    []hexutil.Bytes
	}
	Frames struct {
		Valid   hexutil.Bytes
		Invalid map[string]hexutil.Bytes
	}
	Matrix []struct {
		SSZ, First, Next hexutil.Bytes
		Block            common.Hash
	}
	Invalid []struct {
		Index, Offset int
		Bytes         hexutil.Bytes
		Reason        string
	}
}

func compactVectors(t testing.TB) compactCases {
	t.Helper()
	v, err := jsonfile.Read[compactCases]("../spec/testvectors/da/compact.json")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCompactRecords(t *testing.T) {
	v := compactVectors(t)
	var previous replayLink
	var segments []byte
	var same segmentEncoder
	for i, row := range v.Matrix {
		var r protocol.ReplayRecord
		if err := r.UnmarshalPublicSSZ(row.SSZ); err != nil {
			t.Fatal(i, err)
		}
		if err := checkCompactSource(&r, previous); err != nil {
			t.Fatal(i, err)
		}
		segments = appendRecordSegment(segments, &r, nil)
		for _, pos := range []struct {
			link   replayLink
			prefix []byte
		}{{replayLink{}, row.First}, {previous, row.Next}} {
			raw := appendCompact(nil, &r, pos.link.kind)
			f, n, err := compactExtent(raw, pos.link.kind)
			if err != nil || f != len(pos.prefix) || n != r.ExpandedSize() || !bytes.Equal(raw[:f], pos.prefix) || !bytes.Equal(raw[f:], r.ReplayTail()) {
				t.Fatalf("H%d after %d: prefix %d want %d SSZ %d: %v", i+1, pos.link.kind, f, len(pos.prefix), n, err)
			}
			for j := range f {
				if _, _, err := compactExtent(raw[:j], pos.link.kind); err == nil {
					t.Fatal(i, j, "truncated prefix")
				}
			}
			got, err := restoreCompact(raw, f, pos.link, v1Schedule)
			if err != nil {
				t.Fatal(i, err)
			}
			data, err := protocol.MarshalSSZ(&got.ReplayRecord)
			if err != nil || !bytes.Equal(data, row.SSZ) || !bytes.Equal(raw, appendCompact(nil, &got.ReplayRecord, pos.link.kind)) {
				for j := range data {
					if j >= len(row.SSZ) || data[j] != row.SSZ[j] {
						t.Fatalf("H%d first difference at %d: %x", i+1, j, data[j])
					}
				}
				t.Fatal(i, err)
			}
		}
		if err := same.append(appendCompact(nil, &r, previous.kind), nil, true); err != nil {
			t.Fatal(err)
		}
		previous, _ = nextLink(&r, row.Block)
	}
	sealed, err := same.seal(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range [][]byte{segments, sealed} {
		body, err := frameProvenSegments(s, nil)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := DecodeProvenReplay(body, v1Schedule, matrixPublished)
		if err != nil || len(rows) != len(v.Matrix) {
			t.Fatal("chain", err)
		}
		for i := range rows {
			b, err := protocol.MarshalSSZ(&rows[i].ReplayRecord)
			a, e := rows[i].Obligations()
			if err != nil || e != nil || !bytes.Equal(b, v.Matrix[i].SSZ) || a.BlockID() != v.Matrix[i].Block {
				t.Fatal(i, err, e)
			}
		}
	}
	failures := map[string]string{
		"tag": errCompact.Error(), "predicate": errCompact.Error(),
		"index": errCompact.Error(), "stage": errCompact.Error(),
		"height": protocol.ErrHeightOverflow.Error(), "attempt": protocol.ErrOpenTime.Error(),
		"open":            "record execution time differs from Open or parent",
		"execution":       "record execution time differs from Open or parent",
		"early-selection": "selection outside deadline", "late-selection": "selection outside deadline",
		"early-result": "premature auction result", "no-reveal": "premature auction result",
		"candidate-limit": errCompact.Error(), "length": errCompact.Error(),
		"recovery": "invalid recovery window", "overflow": "decision deadline overflow",
	}
	for _, tc := range v.Invalid {
		row := v.Matrix[tc.Index]
		raw := append(bytes.Clone(row.First), row.SSZ[binary.LittleEndian.Uint32(row.SSZ[189:]):]...)
		copy(raw[tc.Offset:], tc.Bytes)
		f, _, err := compactExtent(raw, 0)
		if err == nil {
			_, err = restoreCompact(raw, f, replayLink{}, v1Schedule)
		}
		if want := failures[tc.Reason]; err == nil || err.Error() != want {
			t.Errorf("%s: got %v, want %q", tc.Reason, err, want)
		}
	}
}

func uncompressedSegment(t testing.TB, records ...[]byte) []byte {
	t.Helper()
	var enc segmentEncoder
	for _, raw := range records {
		if err := enc.append(raw, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	frame, err := enc.seal(nil)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func TestCompactFaultLocatorPreflight(t *testing.T) {
	v := compactVectors(t)
	// Keep the first record valid. Each shared locator mutation in the
	// continuation must reject the entire segment before its first callback.
	first, retry := v.Matrix[11], v.Matrix[12]
	a := append(bytes.Clone(first.First), first.SSZ[binary.LittleEndian.Uint32(first.SSZ[189:]):]...)
	b := append(bytes.Clone(retry.Next), retry.SSZ[binary.LittleEndian.Uint32(retry.SSZ[189:]):]...)
	check := func(second []byte, want int) {
		t.Helper()
		frame := uncompressedSegment(t, a, second)
		calls := 0
		err := visitCompactSegments(frame, MaxBatchBytes, matrixPublished, func([]byte, []byte, int, bool) error { calls++; return nil })
		if calls != want || (err == nil) != (want == 2) {
			t.Fatalf("received %d callbacks, want %d, error %v", calls, want, err)
		}
	}
	check(b, 2)
	mutations := 0
	for _, tc := range v.Invalid {
		if tc.Index != 12 || tc.Reason != "index" && tc.Reason != "stage" {
			continue
		}
		second := bytes.Clone(b)
		copy(second[tc.Offset-(len(retry.First)-len(retry.Next)):], tc.Bytes)
		check(second, 0)
		mutations++
	}
	if mutations != 3 {
		t.Fatal("incomplete fault locator vectors", mutations)
	}
}

func TestCompactBudgets(t *testing.T) {
	source := loadSourceRecords(t)
	single := source.segment(t, 5, false)
	for _, tc := range []struct {
		limit, calls int
		want         string
	}{
		{2864, 0, "batch compact byte budget exceeded"},
		{2865, 0, "batch expanded byte budget exceeded"},
		{1990965, 0, "batch expanded byte budget exceeded"},
		{1990966, 5, ""},
	} {
		calls := 0
		err := visitCompactSegments(single, tc.limit-8, genesisPublished, func([]byte, []byte, int, bool) error { calls++; return nil })
		if calls != tc.calls || (err == nil) != (tc.want == "") || err != nil && err.Error() != tc.want {
			t.Fatal("conditional budget", tc, calls, err)
		}
	}
	v := compactVectors(t)
	wires, _ := mixedRecords(t)
	m, blobs, err := BuildBatch([][]byte{wires[1], wires[2]}, v1Schedule, genesisPublished, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Unpack(blobs, int(m.EncodedLength))
	if err != nil || !bytes.Equal(s, v.Split) || len(s) != 942 || len(v.Same) != 768 {
		t.Fatal(len(s), err)
	}
	if m.ReplayCommitment != common.HexToHash("0x5c6b9e25def0976c045aa5e5bfc3eccf8a521edbcab2f576a0d5ddf06c625af5") || m.AuthListCommitment != common.HexToHash("0x525cf4d6a80158c8c63c760403a95d1a7090e3ab0b5b54086a7bfe587bf4ff7a") {
		t.Fatal(m)
	}
	for _, s := range [][]byte{v.Same, v.Split, v.Frames.Valid} {
		got, err := DecodeProvenReplay(s, v1Schedule, genesisPublished)
		if err != nil || len(got) != 2 {
			t.Fatal(err)
		}
		if err := m.VerifyReplayCommitments(canonicalRecords(got), v1Schedule); err != nil {
			t.Fatal(err)
		}
		for i := range got {
			b, err := protocol.MarshalSSZ(&got[i].ReplayRecord)
			if err != nil || !bytes.Equal(b, v.SSZ[i]) {
				t.Fatal(i, err)
			}
		}
	}
	for name, s := range v.Frames.Invalid {
		if err := visitCompactSegments(s[4:len(s)-4], MaxBatchBytes, genesisPublished, func([]byte, []byte, int, bool) error {
			t.Fatal("early callback", name)
			return nil
		}); err == nil {
			t.Fatal("accepted", name)
		} else if name == "concatenated" && err.Error() != "expected exactly one Zstd frame without dictionary" {
			t.Fatal("second empty frame must fail the single-frame check", err)
		}
	}
	for _, tc := range []struct {
		body         []byte
		limit, calls int
		which        string
	}{
		{v.Same, 1632, 2, ""}, {v.Split, 1632, 2, ""}, {v.Same, 1631, 0, "expanded"}, {v.Split, 1631, 1, "expanded"},
		{v.Same, 745, 0, "compact"}, {v.Same, 746, 0, "expanded"}, {v.Split, 897, 1, "compact"},
	} {
		count := 0
		err := visitCompactSegments(tc.body[4:len(tc.body)-4], tc.limit-8, genesisPublished, func([]byte, []byte, int, bool) error { count++; return nil })
		if count != tc.calls || (err == nil) != (tc.which == "") || err != nil && err.Error() != fmt.Sprintf("batch %s byte budget exceeded", tc.which) {
			t.Fatal(tc.limit, count, err)
		}
	}
	for _, offset := range []int{2, 6, 14, 22, 451, 455} {
		s := bytes.Clone(v.Same[4 : len(v.Same)-4])
		s[offset] ^= 0x80
		if err := visitCompactSegments(s, MaxBatchBytes, genesisPublished, func([]byte, []byte, int, bool) error { t.Fatal("early callback", offset); return nil }); err == nil {
			t.Fatal("accepted", offset)
		}
	}
}

func TestCompactDeliveryOwnership(t *testing.T) {
	source := loadSourceRecords(t)
	stream, err := frameProvenSegments(source.segment(t, 5, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := DecodeProvenReplay(stream, v1Schedule, genesisPublished)
	if err != nil || len(rows) != 5 {
		t.Fatal(err)
	}
	clear(stream)
	for i, entry := range rows {
		row := source.Records[i]
		if len(entry.Anchor) != row.AnchorBytes || !entry.EqualInputs(&source.records[i]) {
			t.Fatal("lost UPDATE carrier", i)
		}
		if row.AnchorBytes != 0 {
			if err := checkAnchor(row.Plan, entry.Anchor); err != nil {
				t.Fatal(i, err)
			}
			clear(entry.Anchor)
		}
	}
	v := compactVectors(t)
	records, err := DecodeProvenReplay(v.Same, v1Schedule, genesisPublished)
	if err != nil {
		t.Fatal(err)
	}
	clear(v.Same)
	for i := range records {
		ssz, err := protocol.MarshalSSZ(&records[i].ReplayRecord)
		if err != nil || !bytes.Equal(ssz, v.SSZ[i]) {
			t.Fatal(i, err)
		}
	}
}

func TestCompactRepeatedOpening(t *testing.T) {
	v := compactVectors(t).RepeatedKey
	rows, keys, err := decodeProvenReplay(v.Stream, v1Schedule, matrixPublished)
	if err != nil || len(keys) != 1 || len(rows) != 2 {
		t.Fatal("repeated opening", len(keys), len(rows), err)
	}
	var prior common.Hash
	for i := range rows {
		r := &rows[i].ReplayRecord
		ssz, err := protocol.MarshalSSZ(r)
		if err != nil || !bytes.Equal(ssz, v.SSZ[i]) {
			t.Fatal(i, err)
		}
		roots, err := r.AuthRoots()
		if err != nil || len(roots) != 3 || roots[2] == prior {
			t.Fatal("lost or repeated PoP obligation", err)
		}
		prior = roots[2]
		refs, err := r.KeyRevealAuthStatements()
		if err != nil || len(refs) != 1 || refs[0].Context.KeyID != protocol.Hash(v.ID) {
			t.Fatal("wrong KeyID", err)
		}
		seen := map[protocol.Hash]bool{protocol.Hash(v.ID): true}
		if err := keys.checkRecord(r, refs, seen, protocol.NoNewBindings()); err == nil {
			t.Fatal("cached opening bypassed enrollment")
		}
		signed := protocol.Record{Header: r.Header, KeyRevealWitnesses: []protocol.KeyRevealSidecar{{PublicKey: []byte{0}}}}
		if _, _, err := keys.additions(&signed, refs, protocol.ImplementedAlgorithms()); err == nil || err.Error() != "conflicting public key openings" {
			t.Fatal("accepted conflicting opening", err)
		}
	}
}

func TestCompactSegmentContinuity(t *testing.T) {
	history := testarchive.Records(t, "../spec/testvectors/requests/TestMaximumRecoveryRecords.json")
	m, blobs, err := BuildBatch(history, v1Schedule, genesisPublished, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Unpack(blobs, int(m.EncodedLength))
	if err != nil {
		t.Fatal(err)
	}
	var segments [][]byte
	for body := s[4 : len(s)-4]; len(body) > 0; {
		end := segmentHeaderSize + binary.LittleEndian.Uint64(body[14:])
		segments = append(segments, body[:end])
		body = body[end:]
	}
	for _, order := range [][]int{{0, 2, 3, 4, 5}, {0, 2, 1, 3, 4, 5}, {0, 1, 1, 2, 3, 4, 5}} {
		var changed []byte
		for _, i := range order {
			changed = append(changed, segments[i]...)
		}
		rebound, packed, hashes, err := packManifest(m, changed, nil)
		if err != nil || rebound.BlobHashesRoot == m.BlobHashesRoot {
			t.Fatal("failed to rebind carrier", err)
		}
		rows, err := RecoverIndexedBatch(rebound, packed, hashes, v1Schedule, genesisPublished)
		if err == nil || err.Error() != "discontinuous compact parent" || rows != nil {
			t.Fatalf("order %v: expected parent rejection, got %v", order, err)
		}
	}
}

func TestCompactSourceCommitments(t *testing.T) {
	wires, heads := mixedRecords(t)
	for _, tc := range []struct {
		name   string
		change func(r *protocol.Record)
		want   string
	}{
		{"pacing", func(r *protocol.Record) { r.Open.Pacing++ }, "invalid compact record"},
		{"open", func(r *protocol.Record) { r.Open.BidDeadline++ }, "inconsistent auction Open"},
		{"selection", func(r *protocol.Record) { r.Selection.WinningBid[0] ^= 1 }, "inconsistent auction Selection"},
		{"deadline", func(r *protocol.Record) { r.Selection.RevealDeadline++ }, "inconsistent auction Selection"},
		{"execution", func(r *protocol.Record) { r.Header.ExecutionHash[0] ^= 1 }, "inconsistent auction execution hash"},
		{"descriptor", func(r *protocol.Record) { r.Winner.Descriptor.OriginalBytesHash[0] ^= 1 }, "unattributable candidate"},
		{"payload", func(r *protocol.Record) { r.Winner.Bid.Payload[0] ^= 1 }, "invalid auction payload"},
		{"auction", func(r *protocol.Record) { r.Winner.Bid.AuctionID[0] ^= 1 }, "invalid auction payload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := protocol.DecodeRecord(wires[1])
			if err != nil {
				t.Fatal(err)
			}
			tc.change(r)
			// Retain a coherent Selection when testing its underlying Bid.
			if tc.name == "payload" || tc.name == "auction" {
				r.Selection, err = r.Open.SelectBid(&r.Winner.Bid, r.Selection.SignedTime)
				if err != nil {
					t.Fatal(err)
				}
			}
			r.Header.BodyRoot, err = r.BodyRoot()
			if err != nil {
				t.Fatal(err)
			}
			wire, err := protocol.MarshalSSZ(r)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := BuildBatch([][]byte{wire}, v1Schedule, genesisPublished, nil); err == nil || err.Error() != tc.want {
				t.Fatal("direct projection", err)
			}
			b := batchStream{published: genesisPublished, previous: replayLink{parent: heads[0]}}
			if _, err := b.admit(1, wire, v1Schedule, false, nil, nil); err == nil || err.Error() != tc.want {
				t.Fatal("incremental admission", err)
			}
		})
	}
}

func TestCompactEvidenceBinding(t *testing.T) {
	t.Run("dictionary", func(t *testing.T) {
		checkEvidenceBinding(t, testarchive.Records(t, maximumEvidenceHistory), nil, genesisPublished)
	})
	t.Run("accepted_H6", func(t *testing.T) {
		dir := t.TempDir()
		testarchive.Extract(t, "../spec/testvectors/settlement-capacity/maximum-recovery-history.tar.gz", dir, "maximum.json", "maximum.inputs.json", "source/authority.json", "source/evidence.json")
		in, err := jsonfile.Read[struct{ Prepared []Prepared }](filepath.Join(dir, "maximum.inputs.json"))
		if err != nil || len(in.Prepared) != 1 {
			t.Fatal("expected a single Prepared entry", err)
		}
		history := testarchive.Records(t, filepath.Join(dir, "maximum.json"))
		if len(history) != 6 {
			t.Fatal("missing recovery history")
		}
		checkEvidenceBinding(t, history[5:], &in.Prepared[0], testda.GenesisPublished(t, filepath.Join(dir, "source")))
	})
}

func checkEvidenceBinding(t *testing.T, history [][]byte, expected *Prepared, published common.Hash) {
	t.Helper()
	m, blobs, err := BuildBatch(history, v1Schedule, published, nil)
	if err != nil {
		t.Fatal(err)
	}
	if expected != nil {
		if id, err := m.ID(); err != nil || id != expected.ID || m != expected.Manifest {
			t.Fatal("did not reproduce the frozen carrier", err)
		}
		if _, err := RecoverIndexedBatch(m, blobs, expected.BlobVersionedHashes, v1Schedule, published); err != nil {
			t.Fatal(err)
		}
	}
	hashes, err := BlobHashes(blobs)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Unpack(blobs, int(m.EncodedLength))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := DecodeProvenReplay(s, v1Schedule, published)
	if err != nil {
		t.Fatal(err)
	}
	last := &rows[len(rows)-1]
	end := 4 + int(binary.LittleEndian.Uint32(s))
	if last.Decision().Predicate != protocol.InvalidCandidateSSZPredicate || !last.PublicOnly() || len(last.ReplayTail()) != 0 {
		t.Fatal("expected empty penalty projection")
	}
	signed, err := protocol.DecodeRecord(history[len(history)-1])
	if err != nil {
		t.Fatal(err)
	}
	original := bytes.Clone(signed.OriginalInput)
	if _, err := last.WithCandidate(original); err != nil {
		t.Fatal(err)
	}
	original[len(original)-1] ^= 1
	if _, err := last.WithCandidate(original); err == nil {
		t.Fatal("expected original descriptor mismatch")
	}
	// Change the descriptor hash while leaving the extent and predicate legal.
	end -= 25
	s[end-1] ^= 1
	tampered, err := Pack(s)
	if err != nil {
		t.Fatal(err)
	}
	var bad *BlobError
	if _, err := RecoverIndexedBatch(m, tampered, hashes, v1Schedule, published); !errors.As(err, &bad) || bad.Index != (end-1)/BlobCapacity || !errors.Is(err, ErrBlobMismatch) {
		t.Fatal("expected KZG position mismatch", err)
	}
	changed, err := BlobHashes(tampered)
	if err != nil {
		t.Fatal(err)
	}
	before, err := m.ID()
	if err != nil {
		t.Fatal(err)
	}
	m.BlobHashesRoot = BlobHashRoot(changed)
	if id, err := m.ID(); err != nil || id == before {
		t.Fatal("failed to rebind changed carrier", err)
	}
	if got, err := RecoverIndexedBatch(m, tampered, changed, v1Schedule, published); err == nil || err.Error() != "manifest differs from recovered history" || got != nil {
		t.Fatal("expected terminal commitment mismatch", err)
	}
}

func FuzzCompactReplay(f *testing.F) {
	v := compactVectors(f)
	f.Add([]byte(v.Same))
	f.Add([]byte(v.Split))
	source := loadSourceRecords(f)
	for _, n := range []int{1, 2, 5} {
		seed, err := frameProvenSegments(source.segment(f, n, n == 5), nil)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(seed)
		if n == 1 {
			f.Add(slices.Delete(bytes.Clone(seed), len(seed)-5, len(seed)-4))
		}
	}
	f.Fuzz(func(t *testing.T, stream []byte) {
		if len(stream) > 64<<10 {
			return
		}
		records, err := DecodeProvenReplay(stream, v1Schedule, genesisPublished)
		if err != nil {
			return
		}
		for i := range records {
			r := &records[i].ReplayRecord
			raw := appendCompact(nil, r, 0)
			p, _, err := compactExtent(raw, 0)
			if err != nil {
				t.Fatal(err)
			}
			got, err := restoreCompact(raw, p, replayLink{}, v1Schedule)
			if err != nil || !got.EqualInputs(r) {
				t.Fatal(i, err)
			}
		}
	})
}

func TestCompactCandidatePreflight(t *testing.T) {
	v := compactVectors(t)
	tails := v.CandidateTails
	first, second := v.Matrix[tails.First], v.Matrix[tails.Second]
	a := append(bytes.Clone(first.First), first.SSZ[binary.LittleEndian.Uint32(first.SSZ[189:]):]...)
	if len(tails.Cases) != 4 || binary.LittleEndian.Uint64(second.Next[81:]) != 1<<20 {
		t.Fatal("expected a 1 MiB continuation and all four boundary cases")
	}
	for _, tc := range tails.Cases {
		b := bytes.Clone(second.Next)
		binary.LittleEndian.PutUint64(b[209:], uint64(tc.Length))
		binary.LittleEndian.PutUint64(b[81:], tc.Limit)
		frame := uncompressedSegment(t, a, b)
		batch := replayDecoder{published: matrixPublished, schedule: v1Schedule}
		calls := 0
		err := visitCompactSegments(frame, MaxBatchBytes, matrixPublished, func(raw, anchor []byte, prefix int, first bool) error {
			calls++
			return batch.push(raw, anchor, prefix, first)
		})
		var wantErr error
		if tc.Callbacks == 0 {
			wantErr = errCompact
		}
		if calls != tc.Callbacks || len(batch.records) != tc.Callbacks || !errors.Is(err, wantErr) {
			t.Fatalf("limit %d, tail %d: callbacks %d, restored %d: %v", tc.Limit, tc.Length, calls, len(batch.records), err)
		}
	}
}

func TestNoRevealDescriptorPreflight(t *testing.T) {
	v := compactVectors(t)
	// H6 and H7 are consecutive NO_REVEALs. Neither has a delivered
	// candidate, so even the largest valid declaration fits this exact R.
	first, second := v.Matrix[5].First, v.Matrix[6].Next
	const budget = 2 * (4 + 804)
	for _, length := range []uint64{0, 1, 8 << 20, 8<<20 + 1, ^uint64(0)} {
		b := bytes.Clone(second)
		binary.LittleEndian.PutUint64(b[81:], 8<<20)
		binary.LittleEndian.PutUint64(b[209:], length)
		calls := 0
		err := visitCompactSegments(uncompressedSegment(t, first, b), budget, matrixPublished, func([]byte, []byte, int, bool) error {
			calls++
			return nil
		})
		if length == 1 || length == 8<<20 {
			if err != nil || calls != 2 {
				t.Errorf("length %d charged undelivered bytes: callbacks %d, error %v", length, calls, err)
			}
		} else if !errors.Is(err, errCompact) || calls != 0 {
			t.Errorf("length %d escaped preflight: callbacks %d, error %v", length, calls, err)
		}
	}
}

func TestCompactSegmentLimits(t *testing.T) {
	source := loadSourceRecords(t)
	for _, extra := range []int{0, 1} {
		b := batchStream{published: genesisPublished, previous: replayLink{parent: source.records[0].BuildContext().Parent}}
		first, err := b.admit(1, source.wire[0], v1Schedule, false, nil, source.anchor)
		if err != nil || first == nil {
			t.Fatal(err)
		}
		if _, err = b.commit(first, false); err != nil {
			t.Fatal(err)
		}
		// Leave enough room for the record and all but (extra) Anchor bytes.
		b.segmentExpanded = MaxSegmentBytes - (4 + 804 + 252) + extra
		second, err := b.admit(2, source.wire[1], v1Schedule, false, nil, source.anchor)
		if err != nil || second == nil || len(second.compact) != []int{305, 457}[extra] || len(second.anchor) != 252 || b.published != source.Anchors[1].Root {
			t.Fatal("UPDATE did not select the correct Segment prefix", extra, err)
		}
		b.total = MaxBatchBytes - 8 - (4 + 804 + 252) + extra
		second, err = b.admit(2, source.wire[1], v1Schedule, false, nil, source.anchor)
		if err != nil || (second != nil) != (extra == 0) || b.published != source.Anchors[1].Root {
			t.Fatal("UPDATE incorrectly reserved Batch capacity", extra, err)
		}
	}
	v := compactVectors(t)
	// Two predicate-1 records with a shared 804-byte canonical prefix.
	for _, extra := range []int{0, 1} {
		first, next := bytes.Clone(v.Matrix[8].First), bytes.Clone(v.Matrix[9].Next)
		binary.LittleEndian.PutUint64(first[265:], 8<<20)
		binary.LittleEndian.PutUint64(next[81:], 8<<20)
		n := MaxSegmentBytes/2 - 4 - 804
		binary.LittleEndian.PutUint64(first[393:], uint64(n))
		binary.LittleEndian.PutUint64(next[209:], uint64(n+extra))
		s := uncompressedSegment(t, first, next)
		calls := 0
		err := visitCompactSegments(s, MaxBatchBytes, matrixPublished, func([]byte, []byte, int, bool) error { calls++; return nil })
		if extra == 0 && (err != nil || calls != 2) || extra == 1 && (err == nil || err.Error() != "segment expanded byte budget exceeded" || calls != 0) {
			t.Fatal(extra, calls, err)
		}
	}
	for _, extra := range []int{0, 1} {
		raw := bytes.Clone(v.Matrix[4].First)
		binary.LittleEndian.PutUint64(raw[393:], uint64(protocol.MaxCandidateBytes+extra))
		if _, _, err := compactExtent(append(bytes.Clone(raw), 1), 0); err == nil {
			t.Fatal("accepted candidate byte in public record")
		}
		binary.LittleEndian.PutUint64(raw[265:], protocol.MaxCandidateBytes)
		f, _, err := compactExtent(raw, 0)
		if (err == nil) != (extra == 0) {
			t.Fatal("candidate extent", extra, err)
		}
		if err == nil {
			_, err = restoreCompact(raw, f, replayLink{}, v1Schedule)
		}
		if (err == nil) != (extra == 0) {
			t.Fatal(extra, err)
		}
	}
}

func TestFrameCapacityAndTie(t *testing.T) {
	// Isolate q: these two length-prefixed frames have no replay semantics.
	for _, extra := range []int{0, 1} {
		frame := uncompressedSegment(t, make([]byte, 8<<20-4), make([]byte, 8<<20+extra-4))
		calls := 0
		err := visitSegments(frame, MaxBatchBytes, func(body []byte, count uint32) error {
			for range count {
				_, rest, err := takeCompact(body)
				if err != nil {
					return err
				}
				body = rest
				calls++
			}
			if len(body) != 0 {
				t.Fatal("trailing bytes")
			}
			return nil
		})
		if extra == 0 && (calls != 2 || err != nil) || extra == 1 && (calls != 0 || err == nil) {
			t.Fatal("frame limit", extra, calls, err)
		}
	}
	// Find an actual tie under the locked Zstd version. Compare the complete
	// frame, including its checksum, against the length-prefixed raw bytes.
	for n := 8; n <= 64; n++ {
		var enc segmentEncoder
		if err := enc.append(make([]byte, n), nil, true); err != nil {
			t.Fatal(err)
		}
		frame, err := enc.seal(nil)
		if err != nil {
			t.Fatal(err)
		}
		if enc.raw.Len() == enc.compressed.Len() {
			if binary.LittleEndian.Uint16(frame) != codecNone || !bytes.Equal(frame[22:], enc.raw.Bytes()) {
				t.Fatal("tie did not choose NONE")
			}
			t.Logf("equal encodings: %d bytes", enc.raw.Len())
			return
		}
	}
	t.Fatal("no compression tie")
}

func TestCompactMinimumOriginal(t *testing.T) {
	cases := compactVectors(t).InvalidExtents
	if len(cases) != 27 {
		t.Fatal("missing candidate boundary cases")
	}
	for _, c := range cases {
		d := protocol.AuctionDecision{Predicate: c.Predicate}
		if c.Stage != 0 {
			d.Evidence = protocol.DecisionEvidence{Variant: 1, Data: protocol.KeyRevealFaultLocator{Index: c.Index, Stage: protocol.KeyRevealFaultStage(c.Stage)}}
		}
		ok := func(n uint64, tail int) bool {
			return d.CheckInvalidExtent(n, protocol.MaxCandidateBytes, c.Limit, tail) == nil
		}
		if !ok(c.Minimum, c.Tail) || ok(c.Minimum-1, c.Tail) || ok(c.Minimum, c.Tail+1) || ok(c.Minimum, c.Tail+74) {
			t.Fatal(c)
		}
		if c.Predicate == 3 && c.Tail != 0 && ok(c.Minimum, c.Tail-74) {
			t.Fatal("missing obligation", c)
		}
		if c.Predicate == 4 && d.CheckInvalidExtent(protocol.MaxCandidateBytes, protocol.MaxCandidateBytes, 65536, 0) == nil {
			t.Fatal("impossible count")
		}
	}
}
