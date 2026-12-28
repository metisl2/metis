package node

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestOfflineMissingUpdate(t *testing.T) {
	ctx := t.Context()
	source, dir := archivedSourceDirectory(t), t.TempDir()
	img := testgenesis.ApprovedFrom(t, source)
	n := installed(t, dir, img)
	if err := n.ReplayDirectory(ctx, source, 5, nil); err != nil {
		t.Fatal(err)
	}
	second, err := n.Records().InstalledPublicReplay(2)
	if err != nil {
		t.Fatal(err)
	}
	plan := second.Body().BuildContext().PublicationPlan
	if _, err := img.ReadAnchorInput(n.cl, plan); err != nil {
		t.Fatal(err)
	}
	if err := n.cl.Delete(storage.SourceInputKey(plan)); err != nil {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	a, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	if err := WithOfflineRecords(dir, img, func(v OfflineRecords) error {
		parent, err := v.InstalledHeadAt(0)
		if err != nil {
			return err
		}
		load := func(_ context.Context, h uint64) ([]byte, error) { return v.InstalledRecord(h) }
		policy := da.CollectionPolicy{Opening: v.PublishedOpening, Anchor: v.PublicationAnchor, Through: 5, MaxWait: time.Minute}
		_, err = a.Collect(ctx, parent, da.SettlementTarget{}, img.Schedule, policy, load)
		if err == nil || !strings.Contains(err.Error(), "H2") || !strings.Contains(err.Error(), plan.Hex()) {
			t.Fatal("missing offline UPDATE did not identify H2 and its plan", err)
		}
		deadline, got, err := a.SealExpiredCollection(ctx, img.Schedule)
		if err != nil || deadline.IsZero() || got != parent {
			t.Fatal("lost active collection", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if page, err := a.List(0); err != nil || len(page.IDs) != 0 {
		t.Fatal("prematurely froze a batch", err)
	}
}

// H2, H3 and H5 do not read the Published leaf in their transition witness.
// The retained native snapshot must open these legitimate Batch boundaries too.
func TestInstalledBuilderInputs(t *testing.T) {
	source := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, source)
	dir := t.TempDir()
	n := installed(t, dir, img)
	if err := n.ReplayDirectory(t.Context(), source, 5, nil); err != nil {
		t.Fatal(err)
	}
	type frozen struct {
		id      common.Hash
		opening genesis.PublishedOpening
		blobs   [][]byte
	}
	build := func(records chainview.Records, policy da.CollectionPolicy) []frozen {
		t.Helper()
		a, err := da.OpenArchive(t.TempDir(), false)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = a.Close() }()
		load := func(_ context.Context, h uint64) ([]byte, error) { return records.InstalledRecord(h) }
		var batches []frozen
		anchor := policy.Anchor
		var updates []uint64
		policy.Anchor = func(ctx context.Context, h uint64, plan common.Hash) ([]byte, error) {
			updates = append(updates, h)
			return anchor(ctx, h, plan)
		}
		for h := uint64(1); h <= 5; h++ {
			parent, err := records.InstalledHeadAt(h - 1)
			if err != nil {
				t.Fatal(err)
			}
			want, err := testda.PublishedOpening(t.Context(), parent)
			if err != nil {
				t.Fatal(err)
			}
			policy.Through, policy.MaxWait, policy.Compress = h, time.Minute, true
			p, err := a.Collect(t.Context(), parent, da.SettlementTarget{}, img.Schedule, policy, load)
			if err != nil {
				t.Fatalf("H%d: %v", h, err)
			}
			got, err := a.PreparedOpening(p.ID)
			if err != nil || got.ParentPublishedAnchorRoot != want.ParentPublishedAnchorRoot || !bytes.Equal(got.Proof, want.Proof) {
				t.Fatalf("H%d opening differs from full native tree: %v", h, err)
			}
			row := frozen{id: p.ID, opening: got}
			for i := range p.BlobVersionedHashes {
				blob, err := a.Blob(p.ID, uint32(i))
				if err != nil {
					t.Fatal(err)
				}
				row.blobs = append(row.blobs, blob[:])
			}
			batches = append(batches, row)
		}
		if !slices.Equal(updates, []uint64{1, 2, 3, 4}) {
			t.Fatal("wrong UPDATE reads", updates)
		}
		return batches
	}
	view := n.History()
	live := build(view.Records(), da.CollectionPolicy{Opening: view.PublishedOpening, Anchor: view.PublicationAnchor})
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	if err := WithOfflineRecords(dir, img, func(records OfflineRecords) error {
		offline := build(records.Records, da.CollectionPolicy{Opening: records.PublishedOpening, Anchor: records.PublicationAnchor})
		if !reflect.DeepEqual(live, offline) {
			t.Fatal("read-only and live Builder inputs differ")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The cold measurement includes opening and closing the three read-only
// stores. Neither measurement acquires an execution trie or replays history.
func BenchmarkPublishedOpening(b *testing.B) {
	ctx := b.Context()
	source, dir := b.TempDir(), b.TempDir()
	testarchive.Extract(b, "../spec/testvectors/source-history.tar.gz", source)
	img := testgenesis.ApprovedFrom(b, source)
	n := installed(b, dir, img)
	if err := n.ReplayDirectory(ctx, source, 5, nil); err != nil {
		b.Fatal(err)
	}
	var parents []protocol.Head
	for _, h := range []uint64{2, 3, 5} {
		parent, err := n.Records().InstalledHeadAt(h - 1)
		if err != nil {
			b.Fatal(err)
		}
		parents = append(parents, parent)
	}
	for _, mode := range []string{"installed", "cold"} {
		if mode == "cold" {
			if err := n.Close(); err != nil {
				b.Fatal(err)
			}
		}
		for _, parent := range parents {
			b.Run(fmt.Sprintf("%s/H%d", mode, parent.H+1), func(b *testing.B) {
				want, err := testda.PublishedOpening(ctx, parent)
				if err != nil {
					b.Fatal(err)
				}
				var got genesis.PublishedOpening
				b.ReportAllocs()
				for b.Loop() {
					if mode == "installed" {
						got, err = n.History().PublishedOpening(ctx, parent)
					} else {
						err = WithOfflineRecords(dir, img, func(view OfflineRecords) error {
							got, err = view.PublishedOpening(ctx, parent)
							return err
						})
					}
					if err != nil {
						b.Fatal(err)
					}
				}
				if got.ParentPublishedAnchorRoot != want.ParentPublishedAnchorRoot || !bytes.Equal(got.Proof, want.Proof) {
					b.Fatal("incorrect opening")
				}
				b.ReportMetric(float64(len(got.Proof)), "proof-B")
			})
		}
	}
}
