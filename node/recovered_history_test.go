package node

import (
	"bytes"
	"testing"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/testgenesis"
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
	a, err := da.SummarizeReplayRange(1, 1, restored.Records().InstalledReplay, img.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	b, err := da.SummarizeReplayRange(2, 3, restored.Records().InstalledReplay, img.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	rangeSet := da.SettledManifests{a, b}
	if missing, err := local.History().CompareRecovered(t.Context(), restored.History(), rangeSet); err != nil || len(missing) != 0 {
		t.Fatal("identical histories", err)
	}
	r, err := local.Records().InstalledReplay(3)
	if err != nil {
		t.Fatal(err)
	}
	plan := r.BuildContext().PublicationPlan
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
