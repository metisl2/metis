package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestSettlementReorgSigner(t *testing.T) {
	dir := os.Getenv("METIS_SETTLEMENT_REORG")
	if dir == "" {
		t.Skip("requires signed settlement reorg archive")
	}
	image := testgenesis.Approved(t)
	node, err := OpenNode(filepath.Join(dir, "producer"), image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = node.Close() }()
	signer, err := pebble.New(filepath.Join(dir, "signer"), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = signer.Close() }()
	if node.Head().H != 5 {
		t.Fatal("installed history regressed")
	}
	for h := uint64(1); h <= node.Head().H; h++ {
		raw, err := node.Records().InstalledRecord(h)
		if err != nil {
			t.Fatal(err)
		}
		source, err := os.ReadFile(filepath.Join(dir, "history", strconv.FormatUint(h, 10)+".ssz"))
		if err != nil || !bytes.Equal(source, raw) {
			t.Fatalf("signed source differs at %d: %v", h, err)
		}
		record, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		slot := storage.NewSigningSlot(protocol.ResultSigning, h)
		sig, err := slot.ReadSignature(signer)
		if err != nil || sig == nil || !bytes.Equal(*sig, record.Signature) {
			t.Fatalf("result signature differs at %d: %v", h, err)
		}
		intent, _, err := slot.ReadIntent(signer)
		if err != nil {
			t.Fatal(err)
		}
		header, err := protocol.MarshalSSZ(&record.Header)
		if err != nil || !bytes.Equal(intent, header) {
			t.Fatalf("result intent differs at %d: %v", h, err)
		}
	}
}

func TestSettlementViewMatchesInstalledLineage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	n := installed(t, dir, testgenesis.Approved(t))
	defer func() { _ = n.Close() }()
	history := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/consensus-history.tar.gz", history)
	var pinned *History
	var heads []protocol.Head
	for h := 1; h <= 3; h++ {
		data, err := os.ReadFile(filepath.Join(history, strconv.Itoa(h)+".ssz"))
		if err != nil {
			t.Fatal(err)
		}
		if err = n.Import(t.Context(), data); err != nil {
			t.Fatal(err)
		}
		heads = append(heads, n.Head())
		if h == 2 {
			if err := n.PublishSettlement(protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: common.Hash{2}, DATracking: true, DAFinalized: &heads[0]}); err != nil {
				t.Fatal(err)
			}
			pinned = n.History()
		}
	}
	if heads[0].ExecutionHash != heads[2].ExecutionHash || heads[0].BlockID == heads[2].BlockID {
		t.Fatal("fixture must contain inherited execution")
	}
	future := protocol.Head{H: 5}
	id := common.Hash{1}
	localFinalized := protocol.FinalizedRange{ID: common.Hash{5}, Head: heads[1].BlockAnchor()}
	view := protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: common.Hash{2}, SafeView: common.Hash{3}, CanonicalView: common.Hash{4}, Safe: new(heads[2].BlockAnchor()), SafeID: common.Hash{6}, Accepted: new(future.BlockAnchor()), AcceptedID: id, Finalized: new(future.BlockAnchor()), FinalizedID: id, FinalizedRecords: []protocol.FinalizedRange{{ID: id, Head: future.BlockAnchor()}, localFinalized}}
	compareTags := func(reader *History) {
		t.Helper()
		v, err := reader.SettlementView()
		if err != nil {
			t.Fatal(err)
		}
		actual, err := reader.ExecutionAnchors()
		if err != nil {
			t.Fatal(err)
		}
		expected := v.Finalized
		if v.Safe != nil && (expected == nil || v.Safe.H > expected.H) {
			expected = v.Safe
		}
		for _, pair := range [][2]*protocol.Head{{actual.Safe, expected}, {actual.Finalized, v.Finalized}} {
			if (pair[0] == nil) != (pair[1] == nil) || pair[0] != nil && *pair[0] != *pair[1] {
				t.Fatalf("fast tags %v full %v", pair[0], pair[1])
			}
		}
	}
	write := func() {
		t.Helper()
		if err := n.PublishSettlement(view); err != nil {
			t.Fatal(err)
		}
		compareTags(n.History())
		compareTags(pinned)
	}
	write()
	sample := n.History().PublishedSettlement()
	if sample == nil || sample.AtH != 3 || sample.Observed.IsZero() || sample.Safe == nil || *sample.Safe != heads[2] ||
		sample.Finalized == nil || *sample.Finalized != heads[1] || pinned.PublishedSettlement().Finalized != nil {
		t.Fatalf("settlement sample did not preserve the installed projection: %+v", sample)
	}
	t.Run("late predecessor and reversible Safe", func(t *testing.T) {
		saved := view
		defer func() { view = saved; write() }()
		view.FinalizedRecords = []protocol.FinalizedRange{{ID: common.Hash{3}, Head: heads[2].BlockAnchor()}}
		write()
		view.Safe, view.SafeID = new(heads[1].BlockAnchor()), common.Hash{7}
		view.FinalizedRecords = append(view.FinalizedRecords, protocol.FinalizedRange{ID: common.Hash{1}, Head: heads[0].BlockAnchor()})
		write()
		view.Safe, view.SafeID = nil, common.Hash{}
		write()
		got, err := pinned.ExecutionAnchors()
		if err != nil || got.Safe == nil || *got.Safe != heads[0] || got.Finalized == nil || *got.Finalized != heads[0] {
			t.Fatal(got, err)
		}
	})
	t.Run("late record retry and historical recheck", func(t *testing.T) {
		saved := view
		defer func() { view = saved; write() }()
		first := protocol.FinalizedRange{ID: common.Hash{1}, Head: heads[0].BlockAnchor()}
		last := protocol.FinalizedRange{ID: common.Hash{3}, Head: heads[2].BlockAnchor()}
		view.FinalizedRecords = []protocol.FinalizedRange{first, last}
		write()
		view.FinalizedRecords = []protocol.FinalizedRange{first, localFinalized, last}
		withoutSettlementReplay(t, n, 2, func() {
			if err := n.PublishSettlement(view); err == nil || n.Halted() {
				t.Fatal("published a missing late record or halted on read failure", err)
			}
			tags, err := pinned.ExecutionAnchors()
			if err != nil || tags.Finalized == nil || *tags.Finalized != heads[0] {
				t.Fatal("failed publication changed the pinned predecessor", tags, err)
			}
		})
		write()
		if tags, err := pinned.ExecutionAnchors(); err != nil || tags.Finalized == nil || *tags.Finalized != heads[1] {
			t.Fatal("late record was not retried", tags, err)
		}
		for _, h := range []uint64{1, 2} {
			sample := n.History().PublishedSettlement()
			withoutSettlementReplay(t, n, h, func() {
				if err := n.PublishSettlement(view); err == nil || n.Halted() {
					t.Errorf("first publication after missing H%d: %v, halted=%v", h, err, n.Halted())
				}
				if n.History().PublishedSettlement() != sample {
					t.Errorf("published a new sample despite missing H%d", h)
				}
				if _, err := n.History().SettlementView(); err == nil {
					t.Errorf("full projection skipped missing H%d", h)
				}
				tags, err := pinned.ExecutionAnchors()
				if err != nil || tags.Finalized == nil || *tags.Finalized != heads[1] {
					t.Fatal("read error displaced the last matched predecessor", tags, err)
				}
			})
			write()
		}
	})
	t.Run("install across authenticated endpoints", func(t *testing.T) {
		behind := installed(t, t.TempDir(), n.image)
		defer func() { _ = behind.Close() }()
		if err := behind.ReplayDirectory(t.Context(), history, 2, nil); err != nil {
			t.Fatal(err)
		}
		earlier := protocol.FinalizedRange{ID: common.Hash{1}, Head: heads[0].BlockAnchor()}
		later := protocol.FinalizedRange{ID: common.Hash{3}, Head: heads[2].BlockAnchor()}
		if err := behind.PublishSettlement(protocol.SettlementFacts{
			Network: view.Network, Genesis: view.Genesis, Instance: view.Instance, DATracking: true,
			Finalized: &later.Head, FinalizedID: later.ID, FinalizedRecords: []protocol.FinalizedRange{earlier, later},
		}); err != nil {
			t.Fatal(err)
		}
		if h := behind.History().PublishedDAHead(); h == nil || *h != heads[0] {
			t.Fatal("wrong floor before install", h)
		}
		// H1 has already been checked. Reaching H3 only requires the
		// newly installed endpoint, even if the old row cannot be read.
		if err := behind.cl.Delete(storage.ReplayKey(1)); err != nil {
			t.Fatal(err)
		}
		if err := behind.ReplayDirectory(t.Context(), history, 3, nil); err != nil {
			t.Fatal(err)
		}
		tags, err := behind.History().ExecutionAnchors()
		if err != nil || tags.Finalized == nil || *tags.Finalized != heads[2] {
			t.Fatal("reopened a matched predecessor", err)
		}
		if _, err := behind.History().SettlementView(); err == nil {
			t.Fatal("diagnostic projection missed unavailable history")
		}
		if h := behind.History().PublishedDAHead(); h == nil || *h != heads[2] {
			t.Fatal("reopened historical finality during install", h)
		}
	})
	for _, change := range []string{"block", "Outbox"} {
		t.Run("changed predecessor "+change, func(t *testing.T) {
			local := installed(t, t.TempDir(), n.image)
			defer func() { _ = local.Close() }()
			if err := local.ReplayDirectory(t.Context(), history, 2, nil); err != nil {
				t.Fatal(err)
			}
			first := protocol.FinalizedRange{ID: common.Hash{1}, Head: heads[0].BlockAnchor(), Outbox: new(protocol.OutboxCheckpoint)}
			facts := protocol.SettlementFacts{Network: view.Network, Genesis: view.Genesis, Instance: view.Instance,
				Finalized: &localFinalized.Head, FinalizedID: localFinalized.ID, FinalizedRecords: []protocol.FinalizedRange{first, localFinalized}}
			if err := local.PublishSettlement(facts); err != nil {
				t.Fatal(err)
			}
			// An unchanged tip, height and ID cannot hide a changed opening.
			if change == "block" {
				first.Head.ExecutionRoot[0] ^= 1
			} else {
				first.Outbox = &protocol.OutboxCheckpoint{Present: true, Count: 1}
			}
			facts.FinalizedRecords = []protocol.FinalizedRange{first, localFinalized}
			if err := local.PublishSettlement(facts); !errors.Is(err, consensus.ErrSafetyHalt) || !local.Halted() {
				t.Fatal("reused a conflicting predecessor", err)
			}
		})
	}
	t.Run("intermediate finality conflict without DA tracking", func(t *testing.T) {
		behind := installed(t, t.TempDir(), n.image)
		defer func() { _ = behind.Close() }()
		if err := behind.ReplayDirectory(t.Context(), history, 1, nil); err != nil {
			t.Fatal(err)
		}
		wrong := heads[1].BlockAnchor()
		wrong.BlockID[0] ^= 1
		facts := protocol.SettlementFacts{Network: view.Network, Genesis: view.Genesis, Instance: view.Instance,
			Finalized: new(heads[2].BlockAnchor()), FinalizedID: common.Hash{3},
			FinalizedRecords: []protocol.FinalizedRange{{ID: common.Hash{3}, Head: heads[2].BlockAnchor()}, {ID: common.Hash{2}, Head: wrong}}}
		if err := behind.PublishSettlement(facts); err != nil {
			t.Fatal(err)
		}
		if err := behind.ReplayDirectory(t.Context(), history, 3, nil); !errors.Is(err, consensus.ErrSafetyHalt) || !behind.History().Halted() || behind.Head() != heads[1] {
			t.Fatal("intermediate endpoint not checked", behind.Head(), err)
		}
	})
	t.Run("conflicting future finality", func(t *testing.T) {
		behind := installed(t, t.TempDir(), n.image)
		defer func() { _ = behind.Close() }()
		if err := behind.ReplayDirectory(t.Context(), history, 2, nil); err != nil {
			t.Fatal(err)
		}
		wrong := heads[2]
		wrong.BlockID[0] ^= 1
		record := protocol.FinalizedRange{ID: common.Hash{3}, Head: wrong.BlockAnchor()}
		if err := behind.PublishSettlement(protocol.SettlementFacts{
			Network: view.Network, Genesis: view.Genesis, Instance: view.Instance, DATracking: true,
			Finalized: new(wrong.BlockAnchor()), FinalizedID: record.ID, FinalizedRecords: []protocol.FinalizedRange{record},
		}); err != nil {
			t.Fatal(err)
		}
		err := behind.ReplayDirectory(t.Context(), history, 3, nil)
		got := behind.History()
		if !errors.Is(err, consensus.ErrSafetyHalt) || !got.Halted() || got.Head() != heads[2] || got.PublishedDAHead() != nil {
			t.Fatalf("expected installed H3 with safety halt, got H%d halted=%v err=%v", got.Head().H, got.Halted(), err)
		}
		evidence, err := storage.ReadConflictEvidence(behind.cl)
		var conflict protocol.SettlementFacts
		if err != nil || json.Unmarshal(evidence, &conflict) != nil || conflict.FinalizedID != record.ID || conflict.Finalized == nil || *conflict.Finalized != wrong.BlockAnchor() {
			t.Fatal("missing authenticated conflict evidence", err)
		}
	})
	t.Run("DA history read failure", func(t *testing.T) {
		checkDAHistoryFailure(t, n, view, heads)
	})
	view.DATracking = true
	view.DAFinalized = &heads[2]
	write()
	if old, err := pinned.SettlementView(); err != nil || old.DAFinalized == nil || *old.DAFinalized != heads[1] {
		t.Fatalf("pinned finality floor: %+v %v", old, err)
	}
	if latest, err := n.History().SettlementView(); err != nil || latest.DAFinalized == nil || *latest.DAFinalized != heads[2] {
		t.Fatalf("lost higher DA: %+v %v", latest, err)
	}
	view.DATracking = false
	view.DAFinalized = nil
	write()
	got, err := n.SettlementView()
	if err != nil || got.Safe == nil || got.Safe.H != 3 || got.Finalized == nil || *got.Finalized != heads[1] || got.FinalizedID != localFinalized.ID || got.Accepted.H != 5 {
		t.Fatalf("incorrect installed prefix %+v: %v", got, err)
	}
	anchors := got.ExecutionAnchors()
	for _, h := range []*protocol.Head{anchors.Safe, anchors.Finalized} {
		if h == nil || h.E != 1 {
			t.Fatalf("bad inherited anchor %+v", h)
		}
	}
	view.Safe, view.SafeID = new(future.BlockAnchor()), id
	view.FinalizedRecords = nil
	write()
	if got, err := n.SettlementView(); err != nil || got.ExecutionAnchors().Safe != nil {
		t.Fatal("missing ancestor was used", err)
	}
	wrong := heads[1]
	wrong.ExecutionRoot[0] ^= 1
	view.Safe = new(wrong.BlockAnchor())
	write()
	if projected, err := n.SettlementView(); err != nil || projected.Safe != nil || n.Halted() {
		t.Fatalf("unmatched Safe must be withheld: %+v, %v", projected, err)
	}
	mismatching := protocol.OutboxCheckpoint{Present: true, Count: 1}
	view.Safe, view.SafeOutbox = new(heads[1].BlockAnchor()), &mismatching
	write()
	if projected, err := n.SettlementView(); err != nil || projected.Safe != nil || n.Halted() {
		t.Fatalf("unmatched Safe Outbox must be withheld: %+v, %v", projected, err)
	}
	view.Finalized = new(wrong.BlockAnchor())
	if err = n.PublishSettlement(view); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
		t.Fatal("authenticated conflict did not halt", err)
	}
}

func TestSnapshotHistoricalAcceptedIDConflict(t *testing.T) {
	t.Parallel()
	history := archivedSourceDirectory(t)
	dir := t.TempDir()
	n := installed(t, dir, testgenesis.ApprovedFrom(t, history))
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), history, 4, nil); err != nil {
		t.Fatal(err)
	}
	base := &installedBase{Head: n.Head(), Native: *n.native, Source: n.source, OriginStorageRoot: n.frozen.OriginStorageRoot}
	base.Trust.Route.Instance = common.Hash{2}
	base.Trust.AcceptedID = common.Hash{3}
	n.useBase(base)
	if err := n.ReplayDirectory(t.Context(), history, 5, nil); err != nil {
		t.Fatal(err)
	}
	tip := n.Head()
	fromSnapshot, err := n.SettlementView()
	if err != nil || fromSnapshot.DAFinalized != nil || fromSnapshot.Safe != nil || fromSnapshot.Finalized == nil || *fromSnapshot.Finalized != base.Head {
		t.Fatalf("snapshot must only establish its own finalized anchor: %+v, %v", fromSnapshot, err)
	}
	checkSnapshotAccepted(t, n, base, tip)
	other := common.Hash{4}
	view := protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: base.Trust.Route.Instance, CanonicalView: common.Hash{1}, SafeView: common.Hash{2}, Finalized: new(tip.BlockAnchor()), FinalizedID: common.Hash{5}, FinalizedRecords: []protocol.FinalizedRange{{ID: other, Head: base.Head.BlockAnchor()}}}
	original := view
	original.FinalizedRecords = []protocol.FinalizedRange{{ID: base.Trust.AcceptedID, Head: base.Head.BlockAnchor()}, {ID: view.FinalizedID, Head: tip.BlockAnchor()}}
	if err := n.PublishSettlement(original); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.PublishSettlement(view); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
		t.Fatalf("conflicting finalized identity at base: %v", err)
	}
	evidence, err := storage.ReadConflictEvidence(n.cl)
	var pair struct {
		Prior    endpointIdentity
		Incoming json.RawMessage
	}
	if err != nil || json.Unmarshal(evidence, &pair) != nil || !bytes.Equal(pair.Incoming, raw) || pair.Prior.ID != base.Trust.AcceptedID {
		t.Fatalf("expected original conflicting view and snapshot ID as evidence: %v", err)
	}
}

func checkSnapshotAccepted(t *testing.T, n *Node, base *installedBase, tip protocol.Head) {
	t.Helper()
	wrong := tip.BlockAnchor()
	wrong.BlockID[0] ^= 1
	later := protocol.Head{H: tip.H + 1, BlockID: common.Hash{6}}
	for _, tc := range []struct {
		name     string
		observed *protocol.BlockAnchor
		outbox   *protocol.OutboxCheckpoint
		want     *protocol.Head
		id       common.Hash
	}{
		{"absent", nil, nil, &base.Head, base.Trust.AcceptedID},
		{"older", &protocol.BlockAnchor{H: base.Head.H - 1}, nil, &base.Head, base.Trust.AcceptedID},
		{"matched", new(tip.BlockAnchor()), nil, &tip, common.Hash{5}},
		{"other block", &wrong, nil, nil, common.Hash{}},
		{"other Outbox", new(tip.BlockAnchor()), &protocol.OutboxCheckpoint{Present: true, Count: 1}, nil, common.Hash{}},
		{"ahead", new(later.BlockAnchor()), nil, &later, common.Hash{5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: base.Trust.Route.Instance, CanonicalView: common.Hash{1}, Accepted: tc.observed, AcceptedOutbox: tc.outbox}
			if tc.observed != nil {
				v.AcceptedID = common.Hash{5}
			}
			if err := n.PublishSettlement(v); err != nil {
				t.Fatal(err)
			}
			got, err := n.History().SettlementView()
			if err != nil || got.CanonicalView != v.CanonicalView || got.Safe != nil || got.Finalized == nil || *got.Finalized != base.Head || got.FinalizedID != base.Trust.AcceptedID || n.Halted() {
				t.Fatalf("wrong finality: %+v %v", got, err)
			}
			raw, err := json.Marshal(got)
			var wire struct{ Accepted *protocol.Head }
			if err != nil || json.Unmarshal(raw, &wire) != nil || got.AcceptedID != tc.id || (wire.Accepted == nil) != (tc.want == nil) || tc.want != nil && *wire.Accepted != *tc.want {
				t.Fatalf("accepted %v / %s, want %v / %s", wire.Accepted, got.AcceptedID, tc.want, tc.id)
			}
			tags, err := n.History().ExecutionAnchors()
			if err != nil || tags.Safe == nil || tags.Finalized == nil || *tags.Safe != base.Head || *tags.Finalized != base.Head {
				t.Fatalf("snapshot tags: %+v %v", tags, err)
			}
		})
	}
}

func TestSettlementHistoryReadRecovery(t *testing.T) {
	t.Parallel()
	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	defer func() { _ = n.Close() }()
	dir := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/normal-history.tar.gz", dir)
	if err := n.ReplayDirectory(t.Context(), dir, 4, nil); err != nil {
		t.Fatal(err)
	}
	var records []protocol.FinalizedRange
	for h := uint64(1); h <= 3; h++ {
		head, err := n.Records().InstalledHeadAt(h)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, protocol.FinalizedRange{ID: common.Hash{byte(h)}, Head: head.BlockAnchor()})
	}
	view := protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID,
		Instance: common.Hash{2}, Finalized: &records[2].Head, FinalizedID: records[2].ID, FinalizedRecords: records}
	publish := func() {
		t.Helper()
		if err := n.PublishSettlement(view); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	for _, r := range records {
		h := r.Head
		header := n.GetHeader(h.ExecutionHash, h.E)
		if header == nil {
			t.Fatal("missing fixture header")
		}
		sample := n.History().PublishedSettlement()
		rawdb.DeleteHeader(n.el, h.ExecutionHash, h.E)
		err := n.PublishSettlement(view)
		if !errors.Is(err, storage.ErrInstalledHeaderUnavailable) || n.Halted() || n.History().PublishedSettlement() != sample {
			t.Errorf("published after losing E%d at H%d: %v", h.E, h.H, err)
		}
		if check := n.History().LastSettlementCheck(); check == nil || check.Error == "" || check.AtH != 4 || check.FirstH != 1 || check.LastH != 3 || check.Observed.IsZero() {
			t.Fatalf("missing failed check: %+v", check)
		}
		rawdb.WriteHeader(n.el, header)
		publish()
		if check := n.History().LastSettlementCheck(); check == nil || check.Error != "" {
			t.Fatalf("stale failed check: %+v", check)
		}
	}
}

func TestFinalizedOutboxMatchesInstalledRequests(t *testing.T) {
	t.Parallel()
	history := archivedSourceDirectory(t)
	dir := t.TempDir()
	n := installed(t, dir, testgenesis.ApprovedFrom(t, history))
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), history, 4, nil); err != nil {
		t.Fatal(err)
	}
	// Exercise an installed block whose authenticated request opening has no Outbox family.
	n.outboxDomain = common.Hash{9}
	h := n.Head()
	id := common.Hash{1}
	v := protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: common.Hash{2}, CanonicalView: common.Hash{3}, SafeView: common.Hash{4}, Finalized: new(h.BlockAnchor()), FinalizedID: id}
	for _, tc := range []struct {
		name      string
		records   []protocol.FinalizedRange
		wantError string
		halt      bool
	}{
		{"canonical absence", []protocol.FinalizedRange{{Head: h.BlockAnchor(), ID: id, Outbox: &protocol.OutboxCheckpoint{}}}, "", false},
		{"missing record", nil, "missing finalized Outbox record", false},
		{"missing opening", []protocol.FinalizedRange{{Head: h.BlockAnchor(), ID: id}}, "missing finalized Outbox checkpoint", false},
		{"conflicting checkpoint", []protocol.FinalizedRange{{Head: h.BlockAnchor(), ID: id, Outbox: &protocol.OutboxCheckpoint{Present: true, Identity: n.outboxDomain, Root: common.Hash{7}, Count: 1}}}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v.FinalizedRecords = tc.records
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			err = n.PublishSettlement(v)
			var view protocol.SettlementView
			if err == nil {
				view, err = n.SettlementView()
			}
			switch {
			case tc.halt:
				if !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
					t.Fatalf("expected persistent safety halt, got %v", err)
				}
				evidence, err := storage.ReadConflictEvidence(n.cl)
				if err != nil || !bytes.Equal(raw, evidence) {
					t.Fatalf("missing conflicting record: %v", err)
				}
			case tc.wantError != "":
				if err == nil || err.Error() != tc.wantError || n.Halted() {
					t.Fatalf("got %v, halted=%t", err, n.Halted())
				}
			case err != nil || view.FinalizedID != id:
				t.Fatalf("valid record: %v, ID %s", err, view.FinalizedID)
			}
		})
	}
}

func TestSettlementIgnoresExternalView(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	n := installed(t, dir, testgenesis.Approved(t))
	defer func() { _ = n.Close() }()
	h := n.Head()
	forged := protocol.SettlementFacts{
		Network: n.image.NetworkInstanceID(), Genesis: h.BlockID, Instance: common.Hash{2},
		Finalized: new(h.BlockAnchor()), FinalizedID: common.Hash{3}, SafeView: common.Hash{4}, CanonicalView: common.Hash{5},
	}
	raw, err := json.Marshal(forged)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settlement-heads.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	view, err := n.SettlementView()
	if err != nil || view.Finalized != nil || n.Halted() {
		t.Fatalf("external index reached the verification seam: %+v, %v", view, err)
	}
}

func withoutSettlementReplay(t *testing.T, n *Node, height uint64, check func()) {
	t.Helper()
	key := storage.ReplayKey(height)
	data, err := n.cl.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.cl.Delete(key); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := n.cl.Put(key, data); err != nil {
			t.Fatal(err)
		}
	}()
	check()
}

func checkDAHistoryFailure(t *testing.T, n *Node, view protocol.SettlementFacts, heads []protocol.Head) {
	t.Helper()
	view.DATracking = true
	view.Finalized, view.FinalizedID = new(heads[0].BlockAnchor()), common.Hash{9}
	view.FinalizedRecords = []protocol.FinalizedRange{{ID: view.FinalizedID, Head: heads[0].BlockAnchor()}}
	write := func() {
		t.Helper()
		if err := n.PublishSettlement(view); err != nil {
			t.Fatal(err)
		}
	}
	write()
	withoutSettlementReplay(t, n, 1, func() {
		floor, id, err := n.History().DAFloor()
		if err != nil || floor == nil || *floor != heads[0] || id != view.FinalizedID {
			t.Fatal("idle poll reopened finalized history", floor, id, err)
		}
	})
	withoutSettlementReplay(t, n, 2, func() {
		next := view
		next.DAFinalized = &heads[1]
		if err := n.PublishSettlement(next); err == nil {
			t.Fatal("published an unchecked DA endpoint")
		}
		view.Accepted, view.AcceptedID = new(heads[2].BlockAnchor()), common.Hash{8}
		write()
		got, err := n.History().SettlementView()
		if err != nil || got.DAFinalized == nil || *got.DAFinalized != heads[0] || got.AcceptedID != view.AcceptedID || n.History().Halted() {
			t.Fatal(got, err)
		}
	})
	view.DAFinalized = &heads[1]
	write()
	withoutSettlementReplay(t, n, 2, func() {
		view.SafeID = common.Hash{7}
		write()
		got, err := n.History().SettlementView()
		if err != nil || got.DAFinalized == nil || *got.DAFinalized != heads[1] || got.SafeID != view.SafeID || got.FinalizedID != view.FinalizedID || n.History().Halted() {
			t.Fatal(got, err)
		}
	})
}
