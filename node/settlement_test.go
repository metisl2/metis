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
	}
	if heads[0].ExecutionHash != heads[2].ExecutionHash || heads[0].BlockID == heads[2].BlockID {
		t.Fatal("fixture must contain inherited execution")
	}
	future := protocol.Head{H: 5}
	id := common.Hash{1}
	localFinalized := protocol.FinalizedRange{ID: common.Hash{5}, Head: heads[1]}
	view := protocol.SettlementView{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: common.Hash{2}, SafeView: common.Hash{3}, CanonicalView: common.Hash{4}, Safe: &heads[2], SafeID: common.Hash{6}, Accepted: &future, AcceptedID: id, Finalized: &future, FinalizedID: id, FinalizedRecords: []protocol.FinalizedRange{{ID: id, Head: future}, localFinalized}}
	write := func() {
		t.Helper()
		if err := n.PublishSettlement(view); err != nil {
			t.Fatal(err)
		}
	}
	write()
	got, err := n.SettlementView()
	if err != nil || got.Safe == nil || got.Safe.H != 3 || got.Finalized == nil || *got.Finalized != localFinalized.Head || got.FinalizedID != localFinalized.ID || got.Accepted.H != 5 {
		t.Fatalf("incorrect installed prefix %+v: %v", got, err)
	}
	for _, finalized := range []bool{false, true} {
		h := got.ExecutionAnchor(finalized)
		if h == nil || h.E != 1 {
			t.Fatalf("bad inherited anchor %+v", h)
		}
	}
	view.Safe, view.SafeID = &future, id
	view.FinalizedRecords = nil
	write()
	if got, err := n.SettlementView(); err != nil || got.ExecutionAnchor(false) != nil {
		t.Fatal("missing ancestor was used", err)
	}
	wrong := heads[1]
	wrong.ExecutionRoot[0] ^= 1
	view.Safe = &wrong
	write()
	if projected, err := n.SettlementView(); err != nil || projected.Safe != nil || n.Halted() {
		t.Fatalf("unmatched Safe must be withheld: %+v, %v", projected, err)
	}
	mismatching := protocol.OutboxCheckpoint{Present: true, Count: 1}
	view.Safe, view.SafeOutbox = &heads[1], &mismatching
	write()
	if projected, err := n.SettlementView(); err != nil || projected.Safe != nil || n.Halted() {
		t.Fatalf("unmatched Safe Outbox must be withheld: %+v, %v", projected, err)
	}
	view.Finalized = &wrong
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
	if err != nil || fromSnapshot.Safe != nil || fromSnapshot.Finalized == nil || *fromSnapshot.Finalized != base.Head {
		t.Fatalf("snapshot must only establish its own finalized anchor: %+v, %v", fromSnapshot, err)
	}
	other := common.Hash{4}
	view := protocol.SettlementView{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: base.Trust.Route.Instance, CanonicalView: common.Hash{1}, SafeView: common.Hash{2}, Finalized: &tip, FinalizedID: common.Hash{5}, FinalizedRecords: []protocol.FinalizedRange{{ID: other, Head: base.Head}}}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.PublishSettlement(view); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
		t.Fatalf("conflicting finalized identity at base: %v", err)
	}
	evidence, err := storage.ReadConflictEvidence(n.cl)
	if err != nil || !bytes.Equal(evidence, raw) {
		t.Fatalf("expected original conflicting view as evidence: %v", err)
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
	v := protocol.SettlementView{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: common.Hash{2}, CanonicalView: common.Hash{3}, SafeView: common.Hash{4}, Finalized: &h, FinalizedID: id}
	for _, tc := range []struct {
		name      string
		records   []protocol.FinalizedRange
		wantError string
		halt      bool
	}{
		{"canonical absence", []protocol.FinalizedRange{{Head: h, ID: id, Outbox: &protocol.OutboxCheckpoint{}}}, "", false},
		{"missing record", nil, "missing finalized Outbox record", false},
		{"missing opening", []protocol.FinalizedRange{{Head: h, ID: id}}, "missing finalized Outbox checkpoint", false},
		{"conflicting checkpoint", []protocol.FinalizedRange{{Head: h, ID: id, Outbox: &protocol.OutboxCheckpoint{Present: true, Identity: n.outboxDomain, Root: common.Hash{7}, Count: 1}}}, "", true},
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
	forged := protocol.SettlementView{
		Network: n.image.NetworkInstanceID(), Genesis: h.BlockID, Instance: common.Hash{2},
		Finalized: &h, FinalizedID: common.Hash{3}, SafeView: common.Hash{4}, CanonicalView: common.Hash{5},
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
