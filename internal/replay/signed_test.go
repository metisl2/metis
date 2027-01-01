package replay

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func writeSignedBatch(t *testing.T, m da.BatchManifest, blobs []kzg4844.Blob) string {
	t.Helper()
	dir := t.TempDir()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	for i := range blobs {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.blob", i)), blobs[i][:], 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestSignedModesPersistence(t *testing.T) {
	const vectors = "../../spec/testvectors"
	input := t.TempDir()
	testarchive.Extract(t, vectors+"/consensus-history.tar.gz", input,
		"manifest.json", "authority.json", "evidence.json", "commitments.json", "execution.l2state",
		"1.ssz", "2.ssz", "3.ssz", "4.ssz", "5.ssz", "1.witness.rlp", "2.witness.rlp", "3.witness.rlp", "4.witness.rlp", "5.witness.rlp")
	img, err := genesis.BuildApproved(input, "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	want, err := jsonfile.Read[protocol.Head](vectors + "/consensus-head.json")
	if err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(input, "1.ssz")
	second := filepath.Join(input, "2.ssz")
	read := func(path string) []byte {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	write := func(path string, raw []byte) {
		t.Helper()
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	raw := [][]byte{read(first), read(second), read(filepath.Join(input, "3.ssz")), read(filepath.Join(input, "4.ssz")), read(filepath.Join(input, "5.ssz"))}
	m, blobs, err := da.BuildBatch(raw, img.Schedule, img.GenesisAnchorRoot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	batch := writeSignedBatch(t, m, blobs)
	t.Run("final segment over budget", func(t *testing.T) {
		dir := t.TempDir()
		stage, err := newReplayWorkspace(t.Context(), dir, img, false, "")
		if err != nil {
			t.Fatal(err)
		}
		before := stage.node.Head()
		if err := errors.Join(stage.publish(t.Context()), stage.close()); err != nil {
			t.Fatal(err)
		}

		// BuildBatch emits one NONE segment per height. Leave the first four
		// intact and rebind the Blob so the last declaration reaches preflight.
		stream, err := da.Unpack(blobs, int(m.EncodedLength))
		if err != nil {
			t.Fatal(err)
		}
		le := binary.LittleEndian
		offset := 4
		for range len(raw) - 1 {
			offset += 22 + int(le.Uint64(stream[offset+14:]))
		}
		le.PutUint64(stream[offset+6:], da.MaxSegmentBytes+1)
		bad, err := da.Pack(stream)
		if err != nil {
			t.Fatal(err)
		}
		hashes, err := da.BlobHashes(bad)
		if err != nil {
			t.Fatal(err)
		}
		changed := m
		changed.BlobHashesRoot = da.BlobHashRoot(hashes)
		invalid := writeSignedBatch(t, changed, bad)
		var cursor bytes.Buffer
		err = SignedBatch(t.Context(), &cursor, img, dir, "", input, invalid, true)
		if !errors.Is(err, ErrCandidate) || !strings.Contains(err.Error(), "segment exceeds extent or resource limit") || cursor.Len() != 0 {
			t.Fatalf("over-budget segment returned cursor %q: %v", cursor.Bytes(), err)
		}
		n, err := node.OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		after := n.Head()
		if err := n.Close(); err != nil || before.H != 0 || after != before {
			t.Fatalf("failed Batch changed installed Head from H%d to H%d: %v", before.H, after.H, err)
		}
		if err := SignedBatch(t.Context(), io.Discard, img, dir, "", input, batch, true); err != nil {
			t.Fatal("original batch did not resume", err)
		}
	})
	direct, atomic := t.TempDir(), t.TempDir()
	witness := filepath.Join(input, "2.witness.rlp")
	witnessBytes := read(witness)
	if err := os.Remove(witness); err != nil {
		t.Fatal(err)
	}
	if _, err := Signed(t.Context(), img, direct, input, "", want.H, false, &want); err == nil {
		t.Fatal("direct replay accepted a missing Witness")
	}
	n, err := node.OpenNode(direct, img)
	if err != nil {
		t.Fatal(err)
	}
	if head := n.Head(); head.H != 1 {
		t.Fatalf("direct replay committed H%d, want verified prefix H1", head.H)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	write(witness, witnessBytes)

	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	if err := SignedBatch(t.Context(), io.Discard, img, atomic, "", input, batch, false); err == nil || !strings.Contains(err.Error(), "SIGNATURE_AUTH_PENDING") {
		t.Fatalf("missing signature diagnosis: %v", err)
	}
	if _, err := os.Stat(filepath.Join(atomic, "genesis")); !os.IsNotExist(err) {
		t.Fatalf("partial Batch installed: %v", err)
	}
	write(second, raw[0])
	if err := SignedBatch(t.Context(), io.Discard, img, atomic, "", input, batch, false); err == nil || !strings.Contains(err.Error(), "differs from published replay inputs") {
		t.Fatalf("Batch accepted mismatched signed inputs: %v", err)
	}
	bad, err := protocol.DecodeRecord(raw[1])
	if err != nil {
		t.Fatal(err)
	}
	bad.Signature[len(bad.Signature)-1] ^= 1
	badBytes, err := protocol.MarshalSSZ(bad)
	if err != nil {
		t.Fatal(err)
	}
	write(second, badBytes)
	if err := SignedBatch(t.Context(), io.Discard, img, atomic, "", input, batch, false); err == nil {
		t.Fatal("Batch accepted an invalid signature")
	}
	if _, err := os.Stat(filepath.Join(atomic, "genesis")); !os.IsNotExist(err) {
		t.Fatalf("rejected Batch installed: %v", err)
	}

	write(second, raw[1])
	write(first, raw[1])
	if _, err := Signed(t.Context(), img, direct, input, "", want.H, true, &want); err == nil || !strings.Contains(err.Error(), "for 1") {
		t.Fatalf("direct Resume accepted a different installed prefix: %v", err)
	}
	write(first, raw[0])
	if got, err := Signed(t.Context(), img, direct, input, "", want.H, true, &want); err != nil || got != want {
		t.Fatalf("direct replay after Resume: %+v, %v", got, err)
	}
	var out bytes.Buffer
	if err := SignedBatch(t.Context(), &out, img, atomic, "", input, batch, false); err != nil {
		t.Fatal(err)
	}
	for _, resume := range []bool{false, true} {
		err := SignedBatch(t.Context(), io.Discard, img, atomic, "", input, batch, resume)
		if (err == nil) != resume {
			t.Fatalf("Batch Resume=%v: %v", resume, err)
		}
	}
	dec := json.NewDecoder(&out)
	var got protocol.Head
	for h := uint64(1); h <= want.H; h++ {
		if err := dec.Decode(&got); err != nil || got.H != h {
			t.Fatalf("Batch output H%d: %+v, %v", h, got, err)
		}
	}
	if got != want {
		t.Fatalf("Batch head differs from independent vector: %+v", got)
	}
}

func TestSignedBatchUpdates(t *testing.T) {
	const archive = "../../spec/testvectors/source-history.tar.gz"
	signed, history, dir := t.TempDir(), t.TempDir(), t.TempDir()
	testarchive.Extract(t, archive, signed,
		"manifest.json", "authority.json", "evidence.json", "commitments.json", "execution.l2state",
		"1.ssz", "2.ssz", "3.ssz", "4.ssz", "5.ssz", "head.json")
	img, err := genesis.BuildApproved(signed, "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	// Each following signed record commits to the previous height's full Head.
	var raw [5][]byte
	var heads [6]protocol.Head
	for i := range raw {
		raw[i], err = os.ReadFile(filepath.Join(signed, fmt.Sprintf("%d.ssz", i+1)))
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(raw[i])
		if err != nil {
			t.Fatal(err)
		}
		heads[i] = r.BuildContext().Parent
	}
	heads[5], err = jsonfile.Read[protocol.Head](filepath.Join(signed, "head.json"))
	if err != nil || heads[5].H != 5 || heads[5].E != 2 {
		t.Fatal("unexpected signed endpoint", heads[5], err)
	}

	// Supply public preimages independently of the native History directory.
	v, err := jsonfile.Read[struct {
		Anchors []struct {
			Root common.Hash
			SSZ  hexutil.Bytes
		}
		Records []struct{ Plan, Parent, Published common.Hash }
	}]("../../spec/testvectors/da/anchor.json")
	if err != nil || len(v.Records) != len(raw) {
		t.Fatal("incomplete UPDATE vector", err)
	}
	anchors := make(map[common.Hash][]byte)
	for _, a := range v.Anchors {
		anchors[a.Root] = a.SSZ
	}
	batch := func(start, end int) string {
		t.Helper()
		m, blobs, err := da.BuildBatch(raw[start-1:end], img.Schedule, v.Records[start-1].Parent,
			func(plan common.Hash) ([]byte, error) { return anchors[plan], nil })
		if err != nil {
			t.Fatal(err)
		}
		return writeSignedBatch(t, m, blobs)
	}
	first := batch(1, 2)
	testarchive.Extract(t, archive, history, "1.history.json")
	var cursor bytes.Buffer
	err = SignedBatch(t.Context(), &cursor, img, dir, history, signed, first, false)
	if !errors.Is(err, ErrCandidate) || !errors.Is(err, storage.ErrMissingRow) ||
		!strings.Contains(err.Error(), "height 2:") || !strings.Contains(err.Error(), "missing native UPDATE History for plan "+v.Records[1].Plan.Hex()) {
		t.Fatalf("expected missing H2 History despite complete DA: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "genesis")); !os.IsNotExist(err) || cursor.Len() != 0 {
		t.Fatalf("failed Batch exposed a generation or cursor %q: %v", cursor.Bytes(), err)
	}

	testarchive.Extract(t, archive, history, "2.history.json")
	empty := t.TempDir()
	suffix := batch(3, 5)
	// H2 authenticated B under A without publishing B. With B installed
	// at H5, the same suffix must decode H3 as an UPDATE
	// against H2's A. The full overlap starts at Genesis.
	for _, tc := range []struct {
		start, end    int
		path, history string
		resume        bool
	}{
		{1, 2, first, history, false},
		{3, 5, suffix, empty, true},
		{1, 5, batch(1, 5), empty, true},
		{3, 5, suffix, empty, true},
	} {
		cursor.Reset()
		if err := SignedBatch(t.Context(), &cursor, img, dir, tc.history, signed, tc.path, tc.resume); err != nil {
			t.Fatalf("H%d–H%d: %v", tc.start, tc.end, err)
		}
		dec := json.NewDecoder(&cursor)
		for h := tc.start; h <= tc.end; h++ {
			var got protocol.Head
			if err := dec.Decode(&got); err != nil || got != heads[h] {
				t.Fatalf("H%d cursor differs from signed history: %+v, %v", h, got, err)
			}
		}
		if err := dec.Decode(new(protocol.Head)); err != io.EOF {
			t.Fatalf("unexpected cursor after H%d: %v", tc.end, err)
		}
		if err := node.WithOfflineBuilderInputs(dir, img, func(view node.OfflineBuilderInputs) error {
			if view.Head() != heads[tc.end] {
				return fmt.Errorf("installed Head differs at H%d", tc.end)
			}
			for i, row := range v.Records[:tc.end] {
				if row.Plan == row.Parent {
					continue
				}
				got, err := view.PublicationAnchor(t.Context(), uint64(i+1), row.Plan)
				if err != nil {
					return fmt.Errorf("offline UPDATE at H%d: %w", i+1, err)
				}
				if len(got) != genesis.AnchorSSZBytes || !bytes.Equal(got, anchors[row.Plan]) {
					return fmt.Errorf("offline UPDATE differs at H%d for plan %s", i+1, row.Plan)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		n, err := node.OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		head := n.Head()
		_, published := n.PublishedL1Anchor()
		if err := n.Close(); err != nil || head != heads[tc.end] || published != v.Records[tc.end-1].Published {
			t.Fatalf("reopened H%d: %+v, Published %s, %v", tc.end, head, published, err)
		}
	}
}
