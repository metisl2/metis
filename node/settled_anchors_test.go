package node

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Check the actual accepted carriers, including the two unsuccessful retries.
// Rebuild an independent native control, keeping all of its source references.
func TestSettledAnchorCarriers(t *testing.T) {
	dir := os.Getenv("METIS_SETTLED_ANCHORS")
	if dir == "" {
		t.Skip("requires a Safe, snapshot or indexed settlement archive")
	}
	image := testgenesis.ApprovedFrom(t, filepath.Join(dir, "source"))
	n := installed(t, t.TempDir(), image)
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := n.ReplayDirectory(t.Context(), filepath.Join(dir, "history"), 5, nil); err != nil {
		t.Fatal(err)
	}
	end, err := jsonfile.Read[protocol.Head](filepath.Join(dir, "head.json"))
	if err != nil || end != n.Head() {
		t.Fatal("signed control", err)
	}
	ranges := []string{"first", "next"}
	if _, err := os.Stat(filepath.Join(dir, "indexed.accepted.json")); err == nil {
		ranges = []string{"indexed"}
	}
	p := image.GenesisAnchorRoot()
	var a, b common.Hash
	var height uint64
	var anchorBytes, blobs, links int
	for _, name := range ranges {
		accepted, err := jsonfile.Read[struct {
			Height  uint64
			Batches []common.Hash
		}](filepath.Join(dir, name+".accepted.json"))
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := jsonfile.Read[struct {
			Prepared          []da.Prepared
			PublishedOpenings []genesis.PublishedOpening
		}](filepath.Join(dir, name+".inputs.json"))
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if name == "indexed" {
			want = 5
		}
		if len(accepted.Batches) != want || len(inputs.Prepared) != want || len(inputs.PublishedOpenings) != want {
			t.Fatal(name, "wrong batch or opening count")
		}
		file, err := os.Open(filepath.Join(dir, name+".blobs"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := file.Close(); err != nil {
				t.Error(err)
			}
		}()
		for i, batch := range inputs.Prepared {
			parent, err := n.Records().InstalledHeadAt(height)
			opening := inputs.PublishedOpenings[i]
			if err != nil || batch.Parent != parent || opening.ParentPublishedAnchorRoot != p || opening.Verify(image.NetworkInstanceID(), parent.ConsensusRoot) != nil {
				t.Fatal(name, i, "wrong parent opening", err)
			}
			if id, err := batch.Manifest.ID(); err != nil || id != batch.ID || id != accepted.Batches[i] {
				t.Fatal(name, i, "wrong accepted batch", err)
			}
			rows, _, err := da.RecoverLocatedBatch(batch.Manifest, batch.BlobVersionedHashes, image.Schedule, p, func(i int) (da.MatchedBlob, error) {
				var blob kzg4844.Blob
				if _, err := io.ReadFull(file, blob[:]); err != nil {
					return da.MatchedBlob{}, err
				}
				blobs++
				return da.MatchBlob(blob[:], batch.BlobVersionedHashes[i])
			})
			if err != nil || name == "indexed" && len(rows) != 1 {
				t.Fatal(name, i, err)
			}
			t.Logf("%s batch %d: L=%d, blobs=%d, private root+proof=%d", name, i, batch.Manifest.EncodedLength, len(batch.BlobVersionedHashes), 32+len(opening.Proof))
			for _, entry := range rows {
				height++
				control, err := n.Records().InstalledReplay(height)
				if err != nil || !entry.EqualInputs(&control) || height > 5 || control.Header.Kind != []uint8{1, 2, 3, 1, 3}[height-1] {
					t.Fatal("wrong height or result", height, err)
				}
				plan := control.BuildContext().PublicationPlan
				if height == 1 {
					a = plan
				}
				if height == 2 {
					b = plan
				}
				proof, err := storage.ReadArchiveSource(n.cl, height)
				if err != nil {
					t.Fatal(err)
				}
				if height <= 4 {
					if plan == p || height > 1 && (p != a || plan != b) || len(proof) == 0 || !bytes.Equal(proof, nativeHistory(t, n, p, plan)) {
						t.Fatal("wrong native UPDATE association", height)
					}
					raw, err := image.ReadAnchorInput(n.cl, plan)
					if err != nil || len(entry.Anchor) != 252 || !bytes.Equal(entry.Anchor, raw) {
						t.Fatal("wrong UPDATE preimage", height, err)
					}
					links++
				} else if p != b || plan != b || len(entry.Anchor) != 0 || proof != nil {
					t.Fatal("unexpected H5 source")
				}
				anchorBytes += len(entry.Anchor)
				if height == 1 || height == 4 {
					p = plan
				}
				source, err := n.History().InstalledPublication(height)
				if err != nil || source == nil || source.AnchorRoot != p {
					t.Fatal("wrong Published", height, err)
				}
			}
		}
		if _, err := io.ReadFull(file, make([]byte, 1)); err != io.EOF || height != accepted.Height || name == "first" && height != 2 {
			t.Fatal("wrong accepted extent", name, height, err)
		}
	}
	if height != 5 || links != 4 || anchorBytes != 1008 {
		t.Fatal(height, links, anchorBytes)
	}
	t.Logf("%d Accepted, %d Blobs, %d native links, %d Anchor bytes", len(ranges), blobs, links, anchorBytes)
}

func nativeHistory(t *testing.T, n *Node, p, plan common.Hash) []byte {
	t.Helper()
	proof, err := n.cl.Get(storage.ReplaySourceKey(p, plan))
	if err != nil {
		t.Fatal(err)
	}
	return proof
}

// Compare the reopened transport-specific installation with a signed replay
// at every height. Matching only H5 cannot detect a misplaced H2 or H3 update.
func TestSettledAnchorRecovery(t *testing.T) {
	dir, recovered := os.Getenv("METIS_SETTLED_ANCHORS"), os.Getenv("METIS_RECOVERED_ANCHORS")
	if dir == "" || recovered == "" {
		t.Skip("requires a recovered development settlement")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	image := testgenesis.ApprovedFrom(t, filepath.Join(dir, "source"))
	native := installed(t, t.TempDir(), image)
	defer func() { check(native.Close()) }()
	actual, err := OpenNode(recovered, image)
	check(err)
	defer func() { check(actual.Close()) }()
	published := image.GenesisAnchorRoot()
	applied := published
	if actual.Head().H != 5 || actual.Halted() {
		t.Fatal("reopened recovery", actual.Head())
	}
	for h := uint64(1); h <= 5; h++ {
		check(native.ReplayDirectory(t.Context(), filepath.Join(dir, "history"), h, nil))
		head := native.Head()
		step, err := actual.History().replayedNode(t.Context(), h)
		check(err)
		r, err := native.Records().InstalledReplay(h)
		check(err)
		got, err := actual.Records().InstalledReplay(h)
		check(err)
		if h == 1 || h == 4 {
			applied, published = published, r.BuildContext().PublicationPlan
		}
		if step.head != head || !reflect.DeepEqual(step.source, native.source) || step.source.parentRoot != published ||
			step.source.applied != applied || !r.EqualInputs(&got) || !bytes.Equal(r.OriginalInput, got.OriginalInput) ||
			step.native.Custody.PendingPenaltyGwei != native.native.Custody.PendingPenaltyGwei {
			t.Fatalf("H%d CL/EL head, publication or penalty differs from signed replay", h)
		}
		expectedBox, err := native.InstalledOutbox(head)
		check(err)
		box, err := actual.InstalledOutbox(step.head)
		check(err)
		wantFees, err := native.InstalledView().DAFeeConfig(h)
		check(err)
		fees, err := actual.InstalledView().DAFeeConfig(h)
		check(err)
		if box != expectedBox || !reflect.DeepEqual(fees.Source, wantFees.Source) ||
			!reflect.DeepEqual(fees.Charged, wantFees.Charged) || !reflect.DeepEqual(fees.PriceWei, wantFees.PriceWei) ||
			(fees.Charged != nil) != (h == 1 || h == 4) {
			t.Fatalf("H%d Outbox or DA fee differs from signed replay", h)
		}
		if fees.Charged != nil {
			want, err := native.InstalledView().VaultFlows(native.GetHeaderByHash(head.ExecutionHash))
			check(err)
			have, err := actual.InstalledView().VaultFlows(actual.GetHeaderByHash(head.ExecutionHash))
			check(err)
			if !reflect.DeepEqual(have, want) {
				t.Fatalf("H%d vault flows differ", h)
			}
		}
	}
	if actual.SourceStatus() != native.SourceStatus() || actual.Head() != native.Head() {
		t.Fatal("reopened endpoint differs")
	}
}
