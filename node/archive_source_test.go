package node

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/storage"
)

// A tentative publication at slot 32 splits the incoming UPDATE. Its
// authenticated 32-48 suffix spans the local 16-40 observation.
func TestArchiveSpanningConflict(t *testing.T) {
	dir := t.TempDir()
	testarchive.Extract(t, "../internal/noderun/testdata/settlement-conflict.tar.gz", dir)
	img := testgenesis.ApprovedFrom(t, filepath.Join(dir, "source"))
	n := installed(t, t.TempDir(), img)
	defer func() { _ = n.Close() }()
	get := func(name string) l1source.History {
		t.Helper()
		v, err := jsonfile.Read[l1source.History](filepath.Join(dir, "history", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	local := get("1.conflict")
	first := get("1.history")
	second := get("2.history")
	parent := img.Anchor()
	auth := img.SourceAuthority()
	if err := n.StageHistory(&local); err != nil {
		t.Fatal(err)
	}
	c, err := local.Successor(auth, parent)
	if err != nil {
		t.Fatal(err)
	}
	second.Beacon = append(append(second.Beacon, first.Evidence.Light.Data.Finalized.Beacon), first.Beacon...)
	second.Execution = append(append(second.Execution, first.Evidence.Header), first.Execution...)
	if _, err := second.Successor(auth, parent); err != nil {
		t.Fatal(err)
	}
	// Both descending ancestry lists omit the slot 40 endpoint.
	b, el := first.Beacon[7], first.Execution[7]
	p := l1source.Anchor{BeaconSlot: b.Slot, Finality: b.Hash(), Number: el.Number.Uint64(), Execution: el.Hash()}
	if !local.Contains(p) || !second.Contains(p) {
		t.Fatal("missing common ancestor")
	}
	incoming := second.TrimAncestry(p)
	child, err := incoming.Successor(auth, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := incoming.CompareInterval(&local); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal(err)
	}
	if parent.BeaconSlot != 16 || p.BeaconSlot != 32 || c.BeaconSlot != 40 || child.BeaconSlot != 48 {
		t.Fatal("unexpected fixture interval")
	}
	// Substituting the parent must not make an incomplete opening
	// authoritative, even if the download supplied a successful status.
	bad := p
	bad.Finality[0] ^= 1
	forged := n.History().checkArchiveObservation(bad, child, &incoming, nil)
	if !errors.Is(forged, l1source.ErrFinalityConflict) {
		t.Fatal("missing tentative conflict", forged)
	}
	if err := n.ConfirmRecoveryFailure(forged); err == nil || errors.Is(err, consensus.ErrSafetyHalt) || n.Halted() {
		t.Fatal("cursor alone authorized a halt", err)
	}
	before := n.Head()
	conflict := n.History().checkArchiveObservation(p, child, &incoming, nil)
	if !errors.Is(conflict, l1source.ErrFinalityConflict) {
		t.Fatal("missing conflict", conflict)
	}
	if err := n.ConfirmRecoveryFailure(conflict); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != before {
		t.Fatal("failed to halt at the original head", err)
	}
	raw, err := storage.ReadConflictEvidence(n.cl)
	if err != nil {
		t.Fatal(err)
	}
	var pair struct {
		Prior, Incoming             l1source.History
		PriorParent, IncomingParent l1source.Anchor
	}
	if err := json.Unmarshal(raw, &pair); err != nil {
		t.Fatal(err)
	}
	if end, err := pair.Prior.Successor(auth, pair.PriorParent); err != nil || end.Finality != c.Finality || !pair.Prior.Contains(pair.IncomingParent) {
		t.Fatal("lost earlier observation or intermediate anchor", err)
	}
	if end, err := pair.Incoming.Successor(auth, pair.IncomingParent); err != nil || end.Finality != child.Finality {
		t.Fatal("lost covering interval", err)
	}
	if _, err := pair.Incoming.CompareInterval(&pair.Prior); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("persisted evidence does not reproduce conflict", err)
	}
}
