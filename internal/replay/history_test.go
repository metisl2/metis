package replay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/replay/settled"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// H2 and H3 authenticate the same CL-only proposal. H4 actually publishes
// it. Replaying H1 or H2 against the H5 Published anchor would be invalid.
func TestReplayHistoryOverlap(t *testing.T) {
	archive := t.TempDir()
	testarchive.Extract(t, "../../spec/testvectors/source-history.tar.gz", archive)
	image, err := genesis.BuildApproved(archive, "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	open := func() *replayWorkspace {
		t.Helper()
		stage, err := newReplayWorkspace(t.Context(), t.TempDir(), image, false, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stage.close() })
		return stage
	}
	work := open()
	n := work.node
	if err := n.ReplayDirectory(t.Context(), archive, 5, nil); err != nil {
		t.Fatal(err)
	}
	before, source := n.Head(), n.SourceStatus()
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(archive, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var raw [][]byte
	for h := 1; h <= 5; h++ {
		raw = append(raw, read(fmt.Sprintf("%d.ssz", h)))
	}
	manifest, blobs, err := da.BuildBatch(raw, image.Schedule, image.GenesisAnchorRoot(), n.SourceInput)
	if err != nil {
		t.Fatal(err)
	}
	id, err := manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	hashes, err := da.BlobHashes(blobs)
	if err != nil {
		t.Fatal(err)
	}
	commitment, ok := da.BatchCommitment([]common.Hash{id})
	if !ok {
		t.Fatal("bad Batch commitment")
	}
	box, err := n.InstalledOutbox(before)
	if err != nil {
		t.Fatal(err)
	}
	pub := publication.Settlement{
		Accepted: checkpoint.VerifiedAccepted{StateAnchor: before.Anchor(box), BatchCommitment: commitment},
		Batches:  []publication.Batch{{Manifest: manifest, BatchID: id, BlobVersionedHashes: hashes}},
	}
	matched := make([]da.MatchedBlob, len(blobs))
	for i := range blobs {
		matched[i], err = da.MatchBlob(blobs[i][:], hashes[i])
		if err != nil {
			t.Fatal(err)
		}
	}
	reader := func(_ publication.Batch, i int) (da.MatchedBlob, error) { return matched[i], nil }
	// A valid UPDATE preimage alone cannot replace the native proof in a
	// Safe workspace or a signed Batch, even after KZG validation.
	empty := open().node
	if _, gap := settled.Restore(t.Context(), image, empty, "", "", pub, nil, reader); gap == nil || gap.Height != 1 || gap.BatchID != id || empty.Head().H != 0 || empty.Halted() {
		t.Fatalf("accepted an UPDATE without a native proof: %v", gap)
	}
	inputs, err := da.RecoverBatch(manifest, blobs, image.Schedule, image.GenesisAnchorRoot())
	if err != nil {
		t.Fatal(err)
	}
	t.Run("different public tail at the same block", func(t *testing.T) {
		penalty := inputs[4]
		wire, err := penalty.MarshalSSZ()
		if err != nil || penalty.Kind() != protocol.InvalidPayload {
			t.Fatal("missing H5 penalty", err)
		}
		// The public carrier cannot establish which reveals the absent
		// original actually contained. Only the installed row can match it.
		other, err := protocol.DecodePublicReplay(append(wire, make([]byte, protocol.KeyRevealCommitmentBytes)...))
		if err != nil || other.Header() != penalty.Header() || other.Equal(penalty) {
			t.Fatal("expected two public projections of the same header", err)
		}
		err = settled.Apply(t.Context(), n, "", &da.ReplayEntry{PublicReplay: other}, nil, pub.AcceptedID)
		if _, conflict := errors.AsType[*settled.Conflict](err); conflict || err == nil || err.Error() != "installed record differs from accepted replay inputs" || n.Halted() || n.Head() != before {
			t.Fatal("different tail is not a conflicting block", err)
		}
	})
	if err := installRecords(t.Context(), empty, "", archive, manifest, inputs, io.Discard); !errors.Is(err, ErrCandidate) || empty.Head().H != 0 {
		t.Fatalf("signed Batch accepted update preimages alone: %v", err)
	}
	supplement := func(h int, raw []byte) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.history.json", h)), raw, 0600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	// H2 and H3 have the same parent and plan. The native path still
	// authenticates each newly supplied UPDATE in its own right.
	partial := supplement(1, read("1.history.json"))
	if err := os.WriteFile(filepath.Join(partial, "2.history.json"), read("2.history.json"), 0600); err != nil {
		t.Fatal(err)
	}
	retry := open().node
	if _, gap := settled.Restore(t.Context(), image, retry, partial, "", pub, nil, reader); gap == nil || gap.Height != 3 || gap.BatchID != id || retry.Head().H != 2 || retry.Halted() {
		t.Errorf("missing H3 History with matching H2 cached, head H%d, gap %v", retry.Head().H, gap)
	}
	signedRetry := open().node
	if err := installRecords(t.Context(), signedRetry, partial, archive, manifest, inputs, io.Discard); !errors.Is(err, ErrCandidate) || signedRetry.Head().H != 2 || signedRetry.Halted() {
		t.Errorf("signed retry without H3 History, head H%d, error %v", signedRetry.Head().H, err)
	}
	for _, tc := range []struct {
		name, dir string
		bad       uint64
	}{
		{"retained", "", 0},
		{"alternate", supplement(1, read("1.alternate.history.json")), 0},
		{"repeat", supplement(3, read("2.history.json")), 0},
		{"truncated", supplement(2, []byte("{")), 2},
		{"different epoch", supplement(2, read("1.history.json")), 2},
		{"inherit", supplement(5, read("2.history.json")), 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head, gap := settled.Restore(t.Context(), image, n, tc.dir, "", pub, nil, reader)
			if tc.bad == 0 {
				if gap != nil || head != before {
					t.Fatalf("native overlap: %v, %v", head, gap)
				}
			} else if gap == nil || gap.Height != tc.bad || gap.BatchID != id {
				t.Fatalf("expected supplement gap H%d, got %v", tc.bad, gap)
			}
			if err := installRecords(t.Context(), n, tc.dir, archive, manifest, inputs, io.Discard); (err == nil) != (tc.bad == 0) {
				t.Fatalf("signed overlap: %v", err)
			}
			if n.Head() != before || n.SourceStatus() != source || n.Halted() {
				t.Fatal("supplement changed the installed history")
			}
			saved, err := n.Records().InstalledRecord(1)
			if err != nil || !bytes.Equal(saved, raw[0]) {
				t.Fatalf("lost the original signature: %v", err)
			}
		})
	}
	for i, input := range inputs {
		if err := input.CheckIdentity(uint64(i + 1)); err != nil {
			t.Fatal(err)
		}
		if (i == 1 || i == 2) && protocol.CommitResult(input.Header().Kind) == protocol.Normal {
			t.Fatal("missing CL-only UPDATE")
		}
	}
	// H2 can serve as either a saved Accepted endpoint or a Batch parent.
	// A damaged local index at that height cannot establish a conflict.
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	work.node = nil
	db, err := pebble.New(filepath.Join(work.dir, "genesis", "cl"), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.Put(storage.CommitKey(2), common.Hash{123}.Bytes()), db.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, err := node.OpenNodeContext(t.Context(), work.dir, image)
	if err == nil {
		_ = reopened.Close()
		t.Fatal("trusted a corrupt H2 commit below H5")
	}
	if !strings.Contains(err.Error(), "restore height 2: installed commit differs from replay") {
		t.Fatal("wrong failure for historical commit damage", err)
	}
}
