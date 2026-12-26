package l1source

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
)

func TestCoveredEndpointAfterSkippedSlot(t *testing.T) {
	authority, evidence, proof, _ := sourceArchiveFixture(t)
	parent, err := Authenticate(authority, evidence)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the interval check after endpoint authentication. The
	// first child links directly to its parent across an empty slot.
	proof.Beacon = nil
	header := &proof.Evidence.Light.Data.Finalized.Beacon
	header.ParentRoot = parent.Finality
	header.Slot = parent.BeaconSlot + 2
	if err := proof.verifyBeaconParent(parent); err != nil {
		t.Fatal(err)
	}
	delayed := parent
	delayed.BeaconSlot++
	delayed.Finality[0] ^= 1
	if ok, err := proof.CheckCoveredEndpoint(parent, delayed); !ok || !errors.Is(err, ErrFinalityConflict) {
		t.Fatal("a complete path excludes blocks in skipped slots", ok, err)
	}
	if ok, err := proof.CheckCoveredEndpoint(parent, parent); !ok || err != nil {
		t.Fatal("missing authenticated parent", err)
	}
	delayed.BeaconSlot = parent.BeaconSlot - 1
	if ok, err := proof.CheckCoveredEndpoint(parent, delayed); ok || err != nil {
		t.Fatal("an earlier slot is outside this interval", err)
	}
}

func TestArchivedReplayIntervals(t *testing.T) {
	authority, evidence, first, second := sourceArchiveFixture(t)
	g, err := Authenticate(authority, evidence)
	if err != nil {
		t.Fatal(err)
	}
	a, err := first.Successor(authority, g)
	if err != nil {
		t.Fatal(err)
	}
	b, err := second.Successor(authority, a)
	if err != nil {
		t.Fatal(err)
	}
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	archive := NewArchive(db, authority)
	identify := func(v Anchor) (common.Hash, error) { return v.Finality, nil }
	send := func(h History) error {
		t.Helper()
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		return archive.AcceptWitness(g, g.Finality, b.Finality, raw, identify, time.Now())
	}
	var calls int
	known := a
	archive.CheckInterval = func(parent, child Anchor, proof *History) error {
		calls++
		if !sameFinalized(parent, g) || !sameFinalized(child, b) {
			t.Fatal("wrong authenticated endpoints")
		}
		if proof != nil && !proof.Contains(known) {
			return ErrFinalityConflict
		}
		return nil
	}
	bad := second
	bad.Evidence.Header = nil
	if err := send(bad); err == nil || calls != 0 {
		t.Fatal("unauthenticated endpoint entered conflict processing", err)
	}
	// A -> B is incomplete for G -> B. It authenticates B alone.
	if err := send(second); err == nil || errors.Is(err, ErrFinalityConflict) || calls != 1 {
		t.Fatal("a missing path implied a contradiction", err)
	}
	combined := second
	combined.Execution = append(combined.Execution, first.Evidence.Header)
	combined.Execution = append(combined.Execution, first.Execution...)
	combined.Beacon = append(combined.Beacon, first.Evidence.Light.Data.Finalized.Beacon)
	combined.Beacon = append(combined.Beacon, first.Beacon...)
	if err := send(combined); err != nil || calls != 2 {
		t.Fatal("verified interval lost its intermediate candidate", err)
	}
	prior, err := LatestWitness(db, authority, g, g.Finality, common.Hash{})
	if err != nil || prior == nil || !prior.Contains(a) {
		t.Fatal("offline cursor did not reopen the rolling candidate", err)
	}
	known.Finality[0] ^= 1
	if err := send(combined); !errors.Is(err, ErrFinalityConflict) || calls != 3 {
		t.Fatal("verified interval did not check the prior candidate", err)
	}
	if conflict, err := NewArchive(db, authority).Conflict(); err != nil || conflict == nil || !conflict.Contains(a) {
		t.Fatal("did not retain the authenticated conflict evidence", err)
	}
}

func TestDelayedReplayBeforeFirstSample(t *testing.T) {
	authority, evidence, first, second := sourceArchiveFixture(t)
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	a := NewArchive(db, authority)
	if err := a.Seed(second.Evidence, time.Now()); err != nil {
		t.Fatal(err)
	}
	known, err := Authenticate(authority, first.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	c := Collector{Archive: a, Coverage: func(Anchor) (bool, error) { return false, nil }}
	if err := c.checkDelayed(archiveCursor{}, known); !errors.Is(err, ErrCoverageMissing) {
		t.Fatal("uncovered historical observation was considered resolved", err)
	}
	pending := archivedAnchor{Anchor: known, History: first, Seen: time.Now()}
	pending.Anchor.Finality[0] ^= 1
	if err := a.save(pendingKey, pending); err != nil {
		t.Fatal(err)
	}
	if err := a.RepairCoverage(evidence, []History{first, second}); err == nil || errors.Is(err, ErrFinalityConflict) {
		t.Fatal("damaged local locator caused a false halt", err)
	}
	pending.Anchor = known
	if err := a.save(pendingKey, pending); err != nil {
		t.Fatal(err)
	}
	if err := a.RepairCoverage(evidence, []History{first, second}); err != nil {
		t.Fatal(err)
	}
	if err := c.checkDelayed(archiveCursor{}, known); err != nil {
		t.Fatal("repaired interval did not confirm its intermediate endpoint", err)
	}
	known.Finality[0] ^= 1
	if err := c.checkDelayed(archiveCursor{}, known); !errors.Is(err, ErrFinalityConflict) {
		t.Fatal("missed a contradiction after repairing the gap", err)
	}
}
