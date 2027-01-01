package node

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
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
	t.Run("cursor cannot extend coverage", func(t *testing.T) {
		// These are consecutive openings on the same chain. A saved
		// cursor has the right root for slot 40 but claims slot 32.
		tip, err := first.Successor(auth, parent)
		if err != nil {
			t.Fatal(err)
		}
		cursor := tip
		cursor.BeaconSlot = 32
		partial := &l1source.History{Evidence: first.Evidence}
		end, incomplete := partial.Successor(auth, cursor)
		later, err := second.Successor(auth, cursor)
		if err != nil || end.Finality != tip.Finality || incomplete == nil {
			t.Fatal("expected one authenticated tip and its true successor", incomplete, err)
		}
		for _, reverse := range []bool{false, true} {
			var trail sourceTrail
			var cause error
			if reverse {
				if err := trail.observe(cursor, later, &second, nil); err != nil {
					t.Fatal(err)
				}
				cause = trail.compare(cursor, end, partial, incomplete)
			} else {
				if err := trail.observe(cursor, end, partial, incomplete); err != nil {
					t.Fatal(err)
				}
				cause = trail.observe(cursor, later, &second, nil)
			}
			if !errors.Is(cause, l1source.ErrFinalityConflict) {
				t.Fatal("expected a tentative cursor disagreement", cause)
			}
			if err := n.ConfirmRecoveryFailure(cause); err == nil || errors.Is(err, consensus.ErrSafetyHalt) || n.Halted() {
				t.Fatal("cursor extended a verified interval across its own parent", reverse, err)
			}
		}
	})
	if err := n.StageHistory(&local); err != nil {
		t.Fatal(err)
	}
	c, err := local.Successor(auth, parent)
	if err != nil {
		t.Fatal(err)
	}
	second.Beacon = append(append(second.Beacon, first.Evidence.Light.Data.Finalized.Beacon), first.Beacon...)
	second.Execution = append(append(second.Execution, first.Evidence.Header), first.Execution...)
	t.Run("covering interval after detached tip", func(t *testing.T) {
		isolated := installed(t, t.TempDir(), img)
		defer func() { _ = isolated.Close() }()
		partial := &l1source.History{Evidence: local.Evidence}
		tip, incomplete := partial.Successor(auth, parent)
		end, err := second.Successor(auth, parent)
		if err != nil || incomplete == nil || tip.Finality != c.Finality {
			t.Fatal("expected a signed tip and a complete covering interval", incomplete, err)
		}
		var trail sourceTrail
		if err := trail.observe(parent, tip, partial, incomplete); err != nil {
			t.Fatal(err)
		}
		cause := trail.observe(parent, end, &second, nil)
		if err := isolated.ConfirmRecoveryFailure(cause); !errors.Is(err, consensus.ErrSafetyHalt) || !isolated.Halted() {
			t.Fatal("lost contradiction with authenticated tip", err)
		}
	})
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

// A fresh cursor must retain an unpublished CL-only observation for
// contradiction checks without making it available for local signing.
func TestInstalledArchiveCandidate(t *testing.T) {
	dir := t.TempDir()
	testarchive.Extract(t, "../internal/noderun/testdata/settlement-conflict.tar.gz", dir)
	img := testgenesis.ApprovedFrom(t, filepath.Join(dir, "source"))
	history := filepath.Join(dir, "history")
	sibling, err := os.ReadFile(filepath.Join(history, "2.conflict.json"))
	if err != nil {
		t.Fatal(err)
	}
	remote := installed(t, t.TempDir(), img)
	defer func() { _ = remote.Close() }()
	if err := remote.ReplayDirectory(t.Context(), history, 3, nil); err != nil {
		t.Fatal(err)
	}
	r, err := remote.Records().InstalledReplay(3)
	if err != nil {
		t.Fatal(err)
	}
	b, err := remote.ExportBundle(3)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"fresh download", "restart", "duplicate signed", "duplicate bundle"} {
		t.Run(path, func(t *testing.T) {
			dst := t.TempDir()
			n := installed(t, dst, img)
			if err := n.ReplayDirectory(t.Context(), history, 2, nil); err != nil {
				t.Fatal(err)
			}
			if path == "restart" {
				if err := n.Close(); err != nil {
					t.Fatal(err)
				}
				var err error
				n, err = OpenNode(dst, img)
				if err != nil {
					t.Fatal(err)
				}
			}
			defer func() { _ = n.Close() }()
			cur := n.CurrentArchiveCursor()
			_, root := n.PublishedL1Anchor()
			if _, ok, err := storage.LatestObservedSource(n.cl, root); err != nil || ok {
				t.Fatal("CL-only replay changed proposal selection", err)
			}
			if path == "duplicate signed" || path == "duplicate bundle" {
				installed, err := n.ExportBundle(2)
				if err != nil {
					t.Fatal(err)
				}
				replay := func(raw []byte) error {
					if path == "duplicate signed" {
						_, err := n.ReplaySigned(t.Context(), storage.SignedReplay{Record: installed.Record, Source: raw}, nil, nil, nil, nil)
						return err
					}
					installed.Source = raw
					_, err := n.ReplayBundle(t.Context(), installed, nil, nil)
					return err
				}
				for _, raw := range [][]byte{nil, installed.Source} {
					if err := replay(raw); err != nil || n.Head() != cur.Head || n.Halted() {
						t.Fatal("valid duplicate changed installation", err)
					}
				}
				if err := replay([]byte("{}")); err == nil || n.Halted() || n.Head() != cur.Head {
					t.Fatal("invalid duplicate Source must be rejected without a halt", err)
				}
				if err := replay(sibling); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != cur.Head {
					t.Fatal("duplicate ignored conflicting source", err)
				}
				return
			}
			if next, _, err := n.History().AdvanceProvenArchiveCursor(t.Context(), cur, &r, b); err != nil || next.Head != remote.Head() {
				t.Fatal("genuine suffix failed", err)
			}
			fork := b
			fork.Source = sibling
			next, _, err := n.History().AdvanceProvenArchiveCursor(t.Context(), cur, &r, fork)
			if err = n.ConfirmRecoveryFailure(err); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || next.Head != cur.Head || n.Head() != cur.Head {
				t.Fatal("lost installed CL-only contradiction", err)
			}
		})
	}
}

// A misplaced opening cannot supply an input for INHERIT. Its authenticated
// endpoint can still contradict an earlier published UPDATE.
func TestInheritedPlanObservation(t *testing.T) {
	dir := t.TempDir()
	testarchive.Extract(t, "../internal/noderun/testdata/settlement-conflict.tar.gz", dir)
	img := testgenesis.ApprovedFrom(t, filepath.Join(dir, "source"))
	history := filepath.Join(dir, "history")
	raw, err := os.ReadFile(filepath.Join(history, "5.ssz"))
	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := record.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"stage", "overlap", "proof", "archive", "live node"} {
		t.Run(path, func(t *testing.T) {
			n := installed(t, t.TempDir(), img)
			defer func() { _ = n.Close() }()
			through := uint64(4)
			if path == "overlap" {
				through = 5
			}
			if err := n.ReplayDirectory(t.Context(), history, through, nil); err != nil {
				t.Fatal(err)
			}
			before := n.Head()
			_, root := n.PublishedL1Anchor()
			if replay.BuildContext().PublicationPlan != root {
				t.Fatal("fixture requires INHERIT at H5")
			}
			check := func(name string) error {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(history, name))
				if err != nil {
					t.Fatal(err)
				}
				var h l1source.History
				if err := json.Unmarshal(data, &h); err != nil {
					t.Fatal(err)
				}
				switch path {
				case "stage":
					return n.StageReplayHistory(&h, &replay)
				case "overlap":
					return n.CheckReplayHistory(t.Context(), &h, &replay)
				case "proof":
					input := EvidenceHeight{Record: replay, Source: data}
					var outbox protocol.OutboxCheckpoint
					_, err = n.fork().preflightReplay(t.Context(), &input, &outbox, n.haltSource)
				case "archive":
					_, _, err = n.History().AdvanceArchiveCursor(t.Context(), n.CurrentArchiveCursor(), record, storage.ReplayBundle{Source: data})
				case "live node":
					_, _, err = n.AdvanceArchiveCursor(t.Context(), n.CurrentArchiveCursor(), record, storage.ReplayBundle{Source: data})
				}
				return n.ConfirmRecoveryFailure(err)
			}
			if err := check("1.history.json"); err == nil || n.Halted() || n.Head() != before {
				t.Fatal("an unrelated matching endpoint must fail without halt", err)
			}
			if err := check("1.conflict.json"); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != before {
				t.Fatal("inherited plan masked an earlier conflict", err)
			}
		})
	}
}
