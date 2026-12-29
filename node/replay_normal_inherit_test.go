package node

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	elstate "github.com/ethereum/go-ethereum/core/state"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Compare stateless replay from Genesis and from installed parents with signed history.
func TestReplayNormalInheritFromArchiveParent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, dir)
	n := installed(t, t.TempDir(), img)
	defer func() { _ = n.Close() }()
	v := validatorSigner(t, t.TempDir(), 1)
	s1 := sequencerSigner(t, t.TempDir(), 2)
	s2 := sequencerSigner(t, t.TempDir(), 3)
	defer func() { _ = v.Close(); _ = s1.Close(); _ = s2.Close() }()
	h1, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	h2, err := jsonfile.Read[l1source.History](filepath.Join(dir, "2.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	a := img.Anchor()
	b, err := h1.Successor(img.SourceAuthority(), a)
	if err != nil {
		t.Fatal(err)
	}
	c, err := h2.Successor(img.SourceAuthority(), b)
	if err != nil {
		t.Fatal(err)
	}
	root := func(a l1source.Anchor) common.Hash {
		t.Helper()
		r, err := img.AnchorRoot(a)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	A, B, C := root(a), root(b), root(c)
	if A == B || B == C || A == C {
		t.Fatal("fixture sources must differ")
	}
	facts := l1source.ArchivedFacts{a.Finality: a, b.Finality: b, c.Finality: c}
	fixtureFor(v).source, fixtureFor(s1).source, fixtureFor(s2).source = facts, facts, facts

	// L1Origin packs latestSequence into the low 64 bits of its first slot.
	originSequenceSlot := common.Hash{}
	clock := testClock(n.head.Time)
	steps := []struct {
		kind                     protocol.CommitResult
		stage                    *l1source.History
		plan, published, applied common.Hash
		seq                      uint64
	}{
		{protocol.Normal, &h1, B, B, A, 0},
		{protocol.Normal, nil, B, B, B, 1},
		{protocol.Normal, nil, B, B, B, 1},
		{protocol.NoReveal, &h2, C, B, B, 1},
		{protocol.Normal, nil, C, C, B, 1},
		{protocol.NoReveal, nil, C, C, B, 1},
		{protocol.Normal, nil, C, C, C, 2},
	}
	type heightInput struct {
		record *protocol.Record
		bundle storage.ReplayBundle
		parent ArchiveCursor
	}
	inputs := make([]heightInput, 0, len(steps))
	checkCursor := func(got, want ArchiveCursor) {
		t.Helper()
		if got.Head != want.Head || root(got.Published) != root(want.Published) ||
			got.Applied != want.Applied || got.OriginStorageRoot != want.OriginStorageRoot {
			t.Fatalf("H%d replay cursor differs from installed cursor: got head %+v, want %+v; published %s vs %s; applied %s vs %s; origin storage root %s vs %s",
				want.Head.H, got.Head, want.Head, root(got.Published), root(want.Published),
				got.Applied, want.Applied, got.OriginStorageRoot, want.OriginStorageRoot)
		}
	}
	for i, step := range steps {
		h := uint64(i + 1)
		if step.stage != nil {
			if err := n.StageHistory(step.stage); err != nil {
				t.Fatalf("H%d stage: %v", h, err)
			}
		}
		prior := n.Head()
		clock = testClock(max(clock.Now(), prior.Time+1))
		offer := consensus.Offer{Index: 0, Signer: s1, Input: protocol.Quote{BidGwei: 1}}
		if step.kind == protocol.NoReveal {
			clock = testClock(max(clock.Now(), n.native.Members[1].JailUntil))
			offer.Index, offer.Signer = 1, s2
			offer.Deliver = func(ctx context.Context, sel protocol.SignedSelection, d protocol.DeliveryRecovery) (consensus.Delivery, error) {
				deadline := sel.Selection.RevealDeadline
				if d.Notice != nil {
					deadline = d.Notice.Notice.RevealDeadline
				}
				return consensus.Delivery{WindowClosed: true}, clock.WaitUntil(ctx, deadline)
			}
		}
		raw, err := n.ProduceBlock(ctx, &clock, v, Production{Offers: []consensus.Offer{offer}})
		if err != nil {
			t.Fatalf("H%d produce: %v", h, err)
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		if r.Header.Height != h || r.Header.Kind != uint8(step.kind) || r.Open.PublicationPlan != step.plan || r.Decision.Predicate != 0 {
			t.Fatalf("H%d wrong signed transition: kind=%d plan=%s predicate=%d", h, r.Header.Kind, r.Open.PublicationPlan, r.Decision.Predicate)
		}
		if err := n.Import(ctx, raw); err != nil {
			t.Fatalf("H%d import: %v", h, err)
		}
		head := n.Head()
		if head.H != h {
			t.Fatalf("installed CL height %d, want %d", head.H, h)
		}
		if step.kind == protocol.Normal {
			if head.E != prior.E+1 {
				t.Fatalf("H%d did not install EL block", h)
			}
		} else if head.E != prior.E || head.ExecutionHash != prior.ExecutionHash || head.ExecutionRoot != prior.ExecutionRoot {
			t.Fatalf("H%d CL-only changed EL", h)
		}
		if n.source.parentRoot != step.published || n.source.applied != step.applied {
			t.Fatalf("H%d wrong source cursor", h)
		}
		db, err := elstate.New(head.ExecutionRoot, n.db)
		if err != nil {
			t.Fatal(err)
		}
		if got := db.GetState(n.frozen.Origin, originSequenceSlot).Big().Uint64(); got != step.seq {
			t.Fatalf("H%d origin sequence %d != %d", h, got, step.seq)
		}
		if err := db.Error(); err != nil {
			t.Fatal(err)
		}

		bundle, err := n.ExportBundle(h)
		if err != nil {
			t.Fatalf("H%d export: %v", h, err)
		}
		if !bytes.Equal(bundle.Record, raw) || len(bundle.Witness) == 0 {
			t.Fatalf("H%d export changed the signed record or omitted its witness", h)
		}
		// Go's archive replay authenticates every UPDATE from the History carried
		// by that height, including H5's retry of the successor staged at H4.
		parentPublication := A
		if i > 0 {
			parentPublication = steps[i-1].published
		}
		if (len(bundle.Source) > 0) != (step.plan != parentPublication) {
			t.Fatalf("H%d wrong History presence for publication plan %s", h, step.plan)
		}
		inputs = append(inputs, heightInput{r, bundle, n.CurrentArchiveCursor()})
	}

	history := n.History()
	cursor := history.GenesisArchiveCursor()
	for _, input := range inputs {
		next, _, err := history.AdvanceArchiveCursor(ctx, cursor, protocol.SnapshotSignedRecord(input.record), input.bundle, nil, n.HaltL1Source)
		if err != nil {
			t.Fatalf("Genesis replay at H%d: %v", input.parent.Head.H, err)
		}
		checkCursor(next, input.parent)
		cursor = next
	}
	for cut := 1; cut < len(inputs); cut++ {
		cursor, err := history.ArchiveCursorAt(ctx, uint64(cut))
		if err != nil {
			t.Fatalf("open installed H%d parent: %v", cut, err)
		}
		checkCursor(cursor, inputs[cut-1].parent)
		if cut == 4 {
			retry := inputs[cut]
			retry.bundle.Source = nil
			after, _, err := history.AdvanceArchiveCursor(ctx, cursor, protocol.SnapshotSignedRecord(retry.record), retry.bundle, nil, n.HaltL1Source)
			if err == nil {
				t.Fatal("H4→H5 UPDATE accepted without successor History")
			}
			checkCursor(after, cursor)
		}
		for _, input := range inputs[cut:] {
			next, _, err := history.AdvanceArchiveCursor(ctx, cursor, protocol.SnapshotSignedRecord(input.record), input.bundle, nil, n.HaltL1Source)
			if err != nil {
				t.Fatalf("replay from H%d at H%d: %v", cut, input.parent.Head.H, err)
			}
			checkCursor(next, input.parent)
			cursor = next
		}
	}
}
