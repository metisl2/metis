package l1source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
)

func TestCollectorStartsAtFinalizedEndpoint(t *testing.T) {
	authority, genesis, first, _ := sourceArchiveFixture(t)
	e := first.Evidence
	want, err := Authenticate(authority, e)
	if err != nil {
		t.Fatal(err)
	}
	var confirmed atomic.Bool
	var mismatch atomic.Bool
	var samples atomic.Int32
	var requestedHistory atomic.Bool
	var headersAllowed atomic.Bool
	beacon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/bootstrap/"):
			_ = json.NewEncoder(w).Encode(e.Bootstrap)
		case strings.HasSuffix(r.URL.Path, "/finality_update"):
			samples.Add(1)
			_ = json.NewEncoder(w).Encode(e.Light)
		case strings.HasPrefix(r.URL.Path, "/reference/eth/v1/beacon/headers/"):
			root := want.Finality
			if mismatch.Load() {
				root = common.Hash{1}
			}
			_, _ = fmt.Fprintf(w, `{"finalized":%t,"execution_optimistic":false,"data":{"canonical":true,"root":%q}}`, confirmed.Load(), root.Hex())
		default:
			requestedHistory.Store(true)
			if headersAllowed.Load() {
				for _, header := range first.Beacon {
					if strings.HasSuffix(r.URL.Path, "/"+header.Hash().Hex()) {
						_, _ = fmt.Fprintf(w, `{"data":{"header":{"message":`)
						_ = json.NewEncoder(w).Encode(header)
						_, _ = fmt.Fprint(w, "}}}")
						return
					}
				}
			}
			http.NotFound(w, r)
		}
	}))
	defer beacon.Close()
	el := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		header := e.Header
		if req.Method == "eth_getBlockByNumber" && string(req.Params[0]) == `"0x0"` {
			header = e.ExecutionGenesis
		}
		if req.Method == "eth_getBlockByHash" && string(req.Params[0]) != fmt.Sprintf("%q", want.Execution.Hex()) {
			requestedHistory.Store(true)
			header = nil
			if headersAllowed.Load() {
				for _, ancestor := range first.Execution {
					if string(req.Params[0]) == fmt.Sprintf("%q", ancestor.Hash().Hex()) {
						header = ancestor
						break
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(struct {
			Version string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Result  *types.Header   `json:"result"`
		}{"2.0", req.ID, header}); err != nil {
			t.Error(err)
		}
	}))
	defer el.Close()
	dir := t.TempDir()
	db, err := pebble.New(dir, 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	archive := NewArchive(db, authority)
	collector := Collector{Archive: archive, Primary: Reference{beacon.URL, el.URL}, Independent: Reference{beacon.URL + "/reference", el.URL + "/reference"}}
	if advanced, err := collector.Poll(t.Context()); advanced || !errors.Is(err, ErrReferencePending) {
		t.Fatalf("pending independent source advanced=%t err=%v", advanced, err)
	}
	if _, exists, err := archive.Tip(); exists || err != nil {
		t.Fatalf("unconfirmed checkpoint exists=%t err=%v", exists, err)
	}
	confirmed.Store(true)
	mismatch.Store(true)
	if advanced, err := collector.Poll(t.Context()); advanced || err == nil || errors.Is(err, ErrFinalityConflict) {
		t.Fatalf("reference disagreement advanced=%t err=%v", advanced, err)
	}
	if samples.Load() != 1 {
		t.Fatal("lagging reference was asked to confirm a fresh primary sample")
	}
	mismatch.Store(false)
	confirmed.Store(false)
	if advanced, err := collector.Poll(t.Context()); advanced || !errors.Is(err, ErrReferencePending) {
		t.Fatalf("new sample with lagging reference advanced=%t err=%v", advanced, err)
	}
	confirmed.Store(true)
	if advanced, err := collector.Poll(t.Context()); !advanced || err != nil {
		t.Fatalf("confirmed startup advanced=%t err=%v", advanced, err)
	}
	if samples.Load() != 2 {
		t.Fatal("catching up to the saved endpoint did not unblock collection")
	}
	if requestedHistory.Load() {
		t.Fatal("cold startup walked ancestor history")
	}
	parent, err := Authenticate(authority, genesis)
	if err != nil {
		t.Fatal(err)
	}
	headersAllowed.Store(true)
	identify := func(anchor Anchor) (common.Hash, error) { return anchor.Finality, nil }
	if err := collector.Prepare(t.Context(), parent, parent.Finality, identify, 1); !errors.Is(err, ErrHistoryTooLarge) {
		t.Fatalf("under-sized publication budget: %v", err)
	}
	if err := collector.Prepare(t.Context(), parent, parent.Finality, identify, 4<<20); err != nil {
		t.Fatal(err)
	}
	if raw, ok, err := archive.Witness(parent.Finality, want.Finality); err != nil || !ok || len(raw) == 0 || !requestedHistory.Load() {
		t.Fatalf("publication worker did not backfill the first real interval: %t %v", ok, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = pebble.New(dir, 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	tip, err := NewArchive(db, authority).Visit(nil)
	if err != nil || tip.Number != want.Number || tip.Finality != want.Finality {
		t.Fatalf("reopened tip=%+v err=%v", tip, err)
	}
}

type selectionCase struct {
	name              string
	elapsed, maturity time.Duration
	want              common.Hash
	eligible          bool
}

func checkSelections(t *testing.T, a *Archive, parent common.Hash, start time.Time, cases []selectionCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, ok, err := a.Select(parent, start.Add(tc.elapsed), tc.maturity)
			if err != nil || ok != tc.eligible || ok && root != tc.want {
				t.Fatalf("after %s with %s maturity: got %s, %t, %v, want %s, %t", tc.elapsed, tc.maturity, root, ok, err, tc.want, tc.eligible)
			}
		})
	}
}

func TestL1ArchiveSelectionAndPinnedRetention(t *testing.T) {
	authority, evidence, first, second := sourceArchiveFixture(t)
	parent, err := Authenticate(authority, evidence)
	if err != nil {
		t.Fatal(err)
	}
	firstAnchor, err := first.Successor(authority, parent)
	if err != nil {
		t.Fatal(err)
	}
	secondAnchor, err := second.Successor(authority, firstAnchor)
	if err != nil {
		t.Fatal(err)
	}
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	a := NewArchive(db, authority)
	c := Collector{Archive: a}
	start := time.Unix(100, 0)
	identify := func(a Anchor) (common.Hash, error) { return a.Finality, nil }
	const proofLimit = 4 << 20
	if err := a.Seed(evidence, start); err != nil {
		t.Fatal(err)
	}
	if err := a.Import(first, start); err != nil {
		t.Fatal(err)
	}
	if err := c.Prepare(t.Context(), parent, parent.Finality, identify, proofLimit); err != nil {
		t.Fatal(err)
	}
	checkSelections(t, a, parent.Finality, start, []selectionCase{
		{"before default maturity", 59 * time.Second, DefaultAnchorMaturity, common.Hash{}, false},
		{"at default maturity", time.Minute, DefaultAnchorMaturity, firstAnchor.Finality, true},
		{"before short maturity", 9 * time.Second, 10 * time.Second, common.Hash{}, false},
		{"at short maturity", 10 * time.Second, 10 * time.Second, firstAnchor.Finality, true},
	})
	if err := a.Import(second, start.Add(45*time.Second)); err != nil {
		t.Fatal(err)
	}
	interior := Anchor{Execution: first.Execution[0].Hash(), Number: first.Execution[0].Number.Uint64(),
		Finality: first.Beacon[0].Hash(), BeaconSlot: first.Beacon[0].Slot}
	for _, tc := range []struct {
		name     string
		anchor   Anchor
		conflict bool
	}{
		{"checkpoint", parent, false},
		{"previous endpoint", firstAnchor, false},
		{"interior", interior, false},
		{"different endpoint", Anchor{Number: firstAnchor.Number, BeaconSlot: firstAnchor.BeaconSlot}, true},
		{"different execution", Anchor{Number: interior.Number, BeaconSlot: interior.BeaconSlot, Finality: interior.Finality}, true},
		{"different beacon", Anchor{Number: interior.Number, BeaconSlot: interior.BeaconSlot, Execution: interior.Execution}, true},
		{"earlier slot ahead of checkpoint execution", Anchor{Number: parent.Number + 1, BeaconSlot: parent.BeaconSlot - 1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := c.checkDelayed(archiveCursor{}, tc.anchor)
			if tc.conflict && !errors.Is(err, ErrFinalityConflict) || !tc.conflict && err != nil {
				t.Fatalf("delayed observation: %v", err)
			}
		})
	}
	if err := c.Prepare(t.Context(), parent, parent.Finality, identify, proofLimit); err != nil {
		t.Fatal(err)
	}
	checkSelections(t, a, parent.Finality, start, []selectionCase{
		{"first matures with second present", time.Minute, DefaultAnchorMaturity, firstAnchor.Finality, true},
		{"before second matures", 104 * time.Second, DefaultAnchorMaturity, firstAnchor.Finality, true},
		{"at second maturity", 105 * time.Second, DefaultAnchorMaturity, secondAnchor.Finality, true},
		{"both mature", 5 * time.Minute, DefaultAnchorMaturity, secondAnchor.Finality, true},
		{"both mature with short delay", 5 * time.Minute, 10 * time.Second, secondAnchor.Finality, true},
	})
	raw, ok, err := a.Witness(parent.Finality, secondAnchor.Finality)
	if err != nil || !ok {
		t.Fatalf("joined witness missing: %v", err)
	}
	var combined History
	if err = json.Unmarshal(raw, &combined); err != nil {
		t.Fatal(err)
	}
	if child, err := combined.Successor(authority, parent); err != nil || child.Finality != secondAnchor.Finality {
		t.Fatalf("joined successor %s: %v", child.Finality, err)
	}
	if err := a.AcceptWitness(parent, parent.Finality, firstAnchor.Finality, raw, identify, start); err == nil ||
		errors.Is(err, ErrFinalityConflict) {
		t.Fatalf("wrong target must reject without claiming a finality conflict: %v", err)
	}
	id := common.Hash{1}
	if err := a.Pin(2, 2, id, parent.Finality, firstAnchor.Finality); err != nil {
		t.Fatal(err)
	}
	if err := a.Pin(2, 1, common.Hash{2}, parent.Finality, secondAnchor.Finality); err != nil {
		t.Fatal(err)
	}
	if err := a.ReconcilePins(1, func(height, attempt uint64) (bool, error) {
		return height == 2 && attempt == 2, nil
	}); err != nil {
		t.Fatal(err)
	}
	cutoff := start.Add(3 * time.Hour)
	if err := a.Prune(cutoff, 0, 1, secondAnchor.Finality); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := a.Witness(parent.Finality, secondAnchor.Finality); err != nil || !ok {
		t.Fatalf("disabling retention removed an expired unreferenced witness: %v", err)
	}
	if err := a.Prune(cutoff, time.Hour, 1, secondAnchor.Finality); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := a.Witness(parent.Finality, firstAnchor.Finality); err != nil || !ok {
		t.Fatalf("active pin was lost: %v", err)
	}
	if _, ok, err := a.Witness(parent.Finality, secondAnchor.Finality); err != nil || ok {
		t.Fatalf("expired unpinned evidence remains: %v", err)
	}
	if tip, err := a.Visit(nil); err != nil || tip.Finality != secondAnchor.Finality {
		t.Fatalf("pruned checkpoint %s: %v", tip.Finality, err)
	}
	state, _, err := readArchiveValue[archiveCursor](a.db, cursorKey)
	if err != nil || state.First != parent.BeaconSlot || state.Floor != secondAnchor.BeaconSlot {
		t.Fatalf("unexpected coverage boundaries %+v: %v", state, err)
	}
	if err := c.checkDelayed(state, firstAnchor); !errors.Is(err, ErrCoverageMissing) {
		t.Fatalf("delayed in pruned interval: %v", err)
	}
	if err := a.save(pendingKey, archivedAnchor{Anchor: firstAnchor, History: first, Seen: start}); err != nil {
		t.Fatal(err)
	}
	if err := a.RepairCoverage(evidence, []History{first}); !errors.Is(err, ErrCoverageMissing) {
		t.Fatalf("repair without overlap: %v", err)
	}
	if err := a.RepairCoverage(evidence, []History{first, second}); err != nil {
		t.Fatal(err)
	}
	reopened := NewArchive(db, authority)
	if err := (&Collector{Archive: reopened}).checkDelayed(state, firstAnchor); err != nil {
		t.Fatalf("verified delayed observation paused the collector again: %v", err)
	}
	conflicting := firstAnchor
	conflicting.Finality[0] ^= 1
	if err := (&Collector{Archive: reopened}).checkDelayed(state, conflicting); !errors.Is(err, ErrFinalityConflict) {
		t.Fatalf("repair hid a contradictory observation at the same slot: %v", err)
	}
	if err := a.Prune(cutoff, time.Hour, 2, secondAnchor.Finality); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := a.Witness(parent.Finality, firstAnchor.Finality); err != nil || ok {
		t.Fatalf("completed obligation retained old witness: %v", err)
	}
}

func TestPublicationSurvivesPruning(t *testing.T) {
	authority, evidence, first, second := sourceArchiveFixture(t)
	parent, err := Authenticate(authority, evidence)
	if err != nil {
		t.Fatal(err)
	}
	// Each authenticated hop fits, but the joined witness must stop at EL #25.
	rawFirst, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	rawSecond, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	limit := max(len(rawFirst), len(rawSecond))
	identify := func(a Anchor) (common.Hash, error) { return a.Finality, nil }
	for _, tc := range []struct {
		name              string
		pruneFirst, relay bool
	}{
		{name: "prepared before pruning"},
		{name: "pruning before first preparation", pruneFirst: true},
		{name: "relayed candidate between checkpoints", relay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := pebble.New(t.TempDir(), 16, 16, "", false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			a := NewArchive(db, authority)
			start := time.Unix(1000, 0)
			if err := a.Seed(evidence, start); err != nil {
				t.Fatal(err)
			}
			intervals := []History{first, second}
			if tc.relay {
				middle, err := first.Successor(authority, parent)
				if err != nil {
					t.Fatal(err)
				}
				if err := a.OfferWitness(parent, rawFirst, identify, start); err != nil {
					t.Fatal(err)
				}
				joined := joinHistory(parent, archivedAnchor{Anchor: middle, History: first}, second, &first)
				intervals = []History{*joined}
			}
			for _, h := range intervals {
				if err := a.Import(h, start); err != nil {
					t.Fatal(err)
				}
			}
			// Without RPC, the archive must supply both hops even after
			// every row has aged past retention.
			installed := parent
			prune := func(cycle uint64) {
				t.Helper()
				if err := a.Prune(start.Add(time.Duration(cycle)*time.Hour), 2*time.Minute, cycle, installed.Finality); err != nil {
					t.Fatal(err)
				}
			}
			if tc.pruneFirst {
				prune(1)
			}
			for _, step := range []struct {
				cycle, number uint64
				prepareErr    error
			}{
				{2, 25, ErrHistoryTooLarge},
				{3, 32, nil},
			} {
				cycle, want := step.cycle, step.number
				collector := Collector{Archive: a}
				err := collector.Prepare(t.Context(), installed, installed.Finality, identify, limit)
				if !errors.Is(err, step.prepareErr) {
					t.Fatalf("prepare from EL #%d: got %v, want %v", installed.Number, err, step.prepareErr)
				}
				prune(cycle)
				a = NewArchive(db, authority)
				root, ok, err := a.Select(installed.Finality, start.Add(time.Duration(cycle)*time.Hour), DefaultAnchorMaturity)
				if err != nil || !ok {
					t.Fatalf("no mature successor to EL #%d: %v", installed.Number, err)
				}
				raw, found, err := a.Witness(installed.Finality, root)
				if err != nil || !found || len(raw) > limit {
					t.Fatalf("EL #%d witness: found %t, size %d, limit %d, err %v", want, found, len(raw), limit, err)
				}
				var h History
				if err := json.Unmarshal(raw, &h); err != nil {
					t.Fatal(err)
				}
				installed, err = h.Successor(authority, installed)
				if err != nil || installed.Number != want || installed.Finality != root {
					t.Fatalf("got EL #%d, want #%d: %v", installed.Number, want, err)
				}
				prune(cycle)
			}
			if tip, err := a.Visit(nil); err != nil || tip.Number != 32 {
				t.Fatalf("retained tip EL #%d: %v", tip.Number, err)
			}
			if count, err := a.Count(); err != nil || count != 0 {
				t.Fatalf("retained %d consumed intervals: %v", count, err)
			}
		})
	}
}

func TestOfflineImportPreservesPendingL1Observation(t *testing.T) {
	authority, evidence, first, second := sourceArchiveFixture(t)
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	a := NewArchive(db, authority)
	parent, err := Authenticate(authority, evidence)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := a.Seed(evidence, now); err != nil {
		t.Fatal(err)
	}
	if err := a.Import(first, now); err != nil {
		t.Fatal(err)
	}
	if err := a.Prune(now.Add(2*time.Hour), time.Hour, 0, common.Hash{}); err != nil {
		t.Fatal(err)
	}
	pending := archivedAnchor{Anchor: parent, Seen: now, History: History{Evidence: evidence}}
	if err := a.save(pendingKey, pending); err != nil {
		t.Fatal(err)
	}
	if err := a.Import(second, now); !errors.Is(err, ErrCoverageMissing) {
		t.Fatalf("forward import proceeded through missing historical coverage: %v", err)
	}
	before, ok, err := readArchiveValue[archivedAnchor](db, pendingKey)
	if err != nil || !ok || before.Anchor.Finality != parent.Finality {
		t.Fatalf("forward import lost the pending observation: %v", err)
	}
	if err := a.RepairCoverage(evidence, []History{first}); err != nil {
		t.Fatal(err)
	}
	if err := a.Import(second, now); err != nil {
		t.Fatal(err)
	}
}

func TestCollectorConsultsPublishedCoverageAcrossRollingBoundaries(t *testing.T) {
	authority, evidence, first, second := sourceArchiveFixture(t)
	parent, err := Authenticate(authority, evidence)
	if err != nil {
		t.Fatal(err)
	}
	firstAnchor, err := first.Successor(authority, parent)
	if err != nil {
		t.Fatal(err)
	}
	secondAnchor, err := second.Successor(authority, firstAnchor)
	if err != nil {
		t.Fatal(err)
	}
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	a := NewArchive(db, authority)
	if err := a.Seed(first.Evidence, time.Now()); err != nil {
		t.Fatal(err)
	}
	c := Collector{Archive: a, Coverage: func(Anchor) (bool, error) {
		return true, ErrFinalityConflict
	}}
	state, _, err := readArchiveValue[archiveCursor](db, cursorKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, child := range []Anchor{parent, secondAnchor} {
		if _, err := c.compareObservation(state, firstAnchor, archivedAnchor{Anchor: child}, nil); !errors.Is(err, ErrFinalityConflict) {
			t.Fatalf("missing Replay conflict check for Beacon slot %d: %v", child.BeaconSlot, err)
		}
	}
}

func TestReferenceRequestBudgetRenewsAcrossAncestors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for range 2 {
			_, err := referenceCall(ctx, func(request context.Context) (struct{}, error) {
				time.Sleep(3 * referenceRequestTimeout / 4)
				return struct{}{}, request.Err()
			})
			if err != nil {
				t.Fatalf("a healthy ancestor call inherited an exhausted walk budget: %v", err)
			}
		}
		_, err := referenceCall(ctx, func(request context.Context) (struct{}, error) {
			<-request.Done()
			return struct{}{}, request.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unresponsive reference call did not expire: %v", err)
		}
	})
}

type failedArchiveWrite struct{ ethdb.KeyValueStore }

func (db failedArchiveWrite) NewBatch() ethdb.Batch {
	return failedArchiveBatch{db.KeyValueStore.NewBatch()}
}

type failedArchiveBatch struct{ ethdb.Batch }

func (failedArchiveBatch) Write() error { return errors.New("test archive write failure") }

func TestConflictLatchesEvenWhenArchiveWriteFails(t *testing.T) {
	authority, _, witness, _ := sourceArchiveFixture(t)
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	a := NewArchive(failedArchiveWrite{db}, authority)
	if err := a.recordFailure(archivedAnchor{History: witness}, ErrFinalityConflict); !errors.Is(err, ErrFinalityConflict) {
		t.Fatalf("conflict was lost on archive failure: %v", err)
	}
	if disk, err := db.Has(conflictKey); err != nil || disk {
		t.Fatalf("the test must fail before the conflict record lands: %v %v", disk, err)
	}
	proof, err := a.Conflict()
	if err != nil || proof == nil || !errors.Is(a.CheckActive(), ErrFinalityConflict) {
		t.Fatalf("archive must remain halted with the in-memory proof: %v", err)
	}
}

func TestPublicationSelectsNewestMature(t *testing.T) {
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	a := NewArchive(db, Authority{})
	b := db.NewBatch()
	defer b.Close()
	parent := common.Hash{9}
	now := time.Unix(1000, 0)
	// Slot 4 arrives before slot 3 and sorts between slots 3 and 2 by root.
	for _, candidate := range []struct {
		root common.Hash
		slot uint64
		age  time.Duration
	}{
		{common.Hash{3}, 1, time.Minute},
		{common.Hash{2}, 2, 59 * time.Second},
		{common.Hash{1}, 4, 5 * time.Second},
		{common.Hash{0, 1}, 3, 0},
	} {
		key := append(append([]byte(candidateMetaPrefix), parent[:]...), candidate.root[:]...)
		if err := putArchiveValue(b, key, candidateMeta{candidate.slot, now.Add(-candidate.age)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.commit(b); err != nil {
		t.Fatal(err)
	}
	checkSelections(t, a, parent, now, []selectionCase{
		{"only slot 1 mature", 0, DefaultAnchorMaturity, common.Hash{3}, true},
		{"slot 2 mature with short delay", 0, 10 * time.Second, common.Hash{2}, true},
		{"slot 4 matures before slot 3", 55 * time.Second, DefaultAnchorMaturity, common.Hash{1}, true},
		{"all slots mature", time.Minute, DefaultAnchorMaturity, common.Hash{1}, true},
	})
}

func sourceArchiveFixture(t *testing.T) (Authority, Evidence, History, History) {
	t.Helper()
	source := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/source-history.tar.gz", source, "authority.json", "evidence.json", "1.history.json", "2.history.json")
	authority, err := jsonfile.Read[Authority](filepath.Join(source, "authority.json"))
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := jsonfile.Read[Evidence](filepath.Join(source, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := jsonfile.Read[History](filepath.Join(source, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := jsonfile.Read[History](filepath.Join(source, "2.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	return authority, evidence, first, second
}
