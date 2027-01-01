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

	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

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
	m, blobs, err := da.BuildBatch(raw, img.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	batch := writeBatch(t, m, blobs)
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
		invalid := writeBatch(t, changed, bad)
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

func writeBatch(t *testing.T, m da.BatchManifest, blobs []kzg4844.Blob) string {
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

func TestSignedResumeHistory(t *testing.T) {
	fixture := t.TempDir()
	testarchive.Extract(t, "../noderun/testdata/settlement-conflict.tar.gz", fixture)
	img, err := genesis.BuildApproved(filepath.Join(fixture, "source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	history := filepath.Join(fixture, "history")
	read := func(file string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(history, file))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	m, blobs, err := da.BuildBatch([][]byte{read("1.ssz"), read("2.ssz")}, img.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	batch := writeBatch(t, m, blobs)
	// The H1 filename cannot hide the conflicting H2 endpoint. Extend its
	// authenticated ancestry to the parent of H1 before changing the label.
	var first, sibling l1source.History
	if err := json.Unmarshal(read("1.history.json"), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(read("2.conflict.json"), &sibling); err != nil {
		t.Fatal(err)
	}
	sibling.Beacon = append(append(sibling.Beacon, first.Evidence.Light.Data.Finalized.Beacon), first.Beacon...)
	sibling.Execution = append(append(sibling.Execution, first.Evidence.Header), first.Execution...)
	if _, err := sibling.Successor(img.SourceAuthority(), img.Anchor()); err != nil {
		t.Fatal(err)
	}
	extended, err := json.Marshal(sibling)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode, name string
		conflict   []byte
	}{
		{"records", "2.history.json", read("2.conflict.json")},
		{"batch", "2.history.json", read("2.conflict.json")},
		{"records", "1.history.json", extended},
		{"batch", "1.history.json", extended},
	} {
		t.Run(tc.mode+"/"+tc.name, func(t *testing.T) {
			ctx := t.Context()
			dst := t.TempDir()
			before, err := Signed(ctx, img, dst, history, history, 2, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			resume := func(data []byte) error {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, tc.name), data, 0600); err != nil {
					t.Fatal(err)
				}
				if tc.mode == "records" {
					_, err := Signed(ctx, img, dst, history, dir, 2, true, &before)
					return err
				}
				var out bytes.Buffer
				err := SignedBatch(ctx, &out, img, dst, dir, history, batch, true)
				if err != nil && out.Len() != 0 {
					t.Fatal("emitted partial replay")
				}
				return err
			}
			if err := resume([]byte("{}")); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
				t.Error("invalid opening must fail without halting", err)
			}
			if err := resume(read(tc.name)); err != nil {
				t.Fatal("valid retry", err)
			}
			if err := resume(tc.conflict); !errors.Is(err, consensus.ErrSafetyHalt) {
				t.Error("missed conflicting history", err)
			}
			n, err := node.OpenNode(dst, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = n.Close() }()
			if !n.Halted() || n.Head() != before {
				t.Error("expected durable halt on original head")
			}
		})
	}
}
