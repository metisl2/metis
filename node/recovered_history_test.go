package node

import (
	"bytes"
	"errors"
	"testing"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// A CL-only UPDATE is a required preimage even when the local Published tip
// has not moved. Its absence permits staging, never an in-place repair.
func TestRecoveredHistoryComparison(t *testing.T) {
	dir := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, dir)
	local, restored := installed(t, t.TempDir(), img), installed(t, t.TempDir(), img)
	defer func() { _ = local.Close(); _ = restored.Close() }()
	for _, n := range []*Node{local, restored} {
		if err := n.ReplayDirectory(t.Context(), dir, 3, nil); err != nil {
			t.Fatal(err)
		}
	}
	a, err := da.SummarizeReplayRange(1, 1, restored.Records().InstalledPublicReplay, img.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	b, err := da.SummarizeReplayRange(2, 3, restored.Records().InstalledPublicReplay, img.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	rangeSet := da.SettledManifests{a, b}
	if missing, err := local.History().CompareRecovered(t.Context(), restored.History(), rangeSet); err != nil || len(missing) != 0 {
		t.Fatal("identical histories", err)
	}
	r, err := local.Records().InstalledPublicReplay(3)
	if err != nil {
		t.Fatal(err)
	}
	plan := r.Body().BuildContext().PublicationPlan
	key := storage.SourceInputKey(plan)
	raw, err := local.cl.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = local.cl.Delete(key); err != nil {
		t.Fatal(err)
	}
	missing, err := local.History().CompareRecovered(t.Context(), restored.History(), rangeSet)
	if err != nil || len(missing) != 1 || !bytes.Equal(missing[plan], raw) {
		t.Fatal("lost shared preimage", err)
	}
	view := local.History()
	cur := view.GenesisArchiveCursor()
	conflict := func(*l1source.History, *l1source.History) error { return l1source.ErrFinalityConflict }
	for h := uint64(1); h <= 3; h++ {
		bundle, err := restored.History().ExportBundle(h)
		if err != nil {
			t.Fatal(err)
		}
		record, err := protocol.DecodeSignedRecord(bundle.Record)
		if err != nil {
			t.Fatal(err)
		}
		if h == 2 {
			withoutProof := bundle
			withoutProof.Source = nil
			if _, _, err := view.AdvanceArchiveCursor(t.Context(), cur, record, withoutProof, missing, conflict); !errors.Is(err, storage.ErrPublishedSourceMissing) {
				t.Fatal("staged preimage substituted for native UPDATE proof", err)
			}
			if _, _, err := view.AdvanceArchiveCursor(t.Context(), cur, record, bundle, nil, conflict); err == nil {
				t.Fatal("another audit saw staged preimage")
			}
		}
		cur, _, err = view.AdvanceArchiveCursor(t.Context(), cur, record, bundle, missing, conflict)
		if err != nil {
			t.Fatalf("archive audit H%d with recovered input: %v", h, err)
		}
	}
	if has, err := local.cl.Has(key); err != nil || has {
		t.Fatal("comparison wrote staged input", err)
	}
	changed := bytes.Clone(raw)
	changed[0] ^= 1
	if err = local.cl.Put(key, changed); err != nil {
		t.Fatal(err)
	}
	if result, err := local.History().CompareRecovered(t.Context(), restored.History(), rangeSet); err == nil || result != nil {
		t.Fatal("conflicting local preimage accepted")
	}
	if err = local.cl.Put(key, raw); err != nil {
		t.Fatal(err)
	}
	if err = local.cl.Delete(storage.VaultFlowKey(local.Head().ExecutionHash)); err != nil {
		t.Fatal(err)
	}
	if result, err := local.History().CompareRecovered(t.Context(), restored.History(), rangeSet); err == nil || result != nil {
		t.Fatal("missing fee history accepted")
	}
}
