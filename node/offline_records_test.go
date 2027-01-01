package node

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/internal/testgenesis"
)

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
	if err := WithOfflineBuilderInputs(dir, img, func(records OfflineBuilderInputs) error {
		offline := build(records.Records, da.CollectionPolicy{Opening: records.PublishedOpening, Anchor: records.PublicationAnchor})
		if !reflect.DeepEqual(live, offline) {
			t.Fatal("read-only and live Builder inputs differ")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestHaltedBuilderInputs(t *testing.T) {
	img := testgenesis.ApprovedFrom(t, archivedSourceDirectory(t))
	dir := t.TempDir()
	n := installed(t, dir, img)
	if err := n.HaltSettlement([]byte("settlement conflict")); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	err := WithOfflineBuilderInputs(dir, img, func(OfflineBuilderInputs) error {
		t.Fatal("released publication inputs from a halted installation")
		return nil
	})
	if !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal(err)
	}
}
