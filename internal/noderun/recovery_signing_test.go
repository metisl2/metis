package noderun

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/internal/testsettlement"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Restore the H2 CL-only boundary using only a verified publication prefix
// and one mount's own carrier. The H5 finality proof also covers H1-H2.
func restoreFirstSettlement(t *testing.T, fixture string) (*service, []publication.Settlement, []da.RecoveryArchive) {
	t.Helper()
	ctx := t.Context()
	source := filepath.Join(fixture, "source")
	s := serviceAtGenesis(t, source, "")
	tail, err := jsonfile.Read[publication.Settlement](filepath.Join(fixture, "next.verified-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	batches, err := publication.VerifyFinalized(ctx, s.image, filepath.Join(fixture, "route.json"), filepath.Join(fixture, "publication-evidence-next"), tail.Accepted.H, tail.AcceptedID, publication.ExactEndpoint)
	if err != nil || len(batches) != 2 || batches[0].Accepted.H != 2 || batches[1].Accepted.H != 5 {
		t.Fatal("expected accepted endpoints H2 and H5", err)
	}
	pair := testsettlement.ArchivePair(t, fixture, batches)
	evidence, err := recoveryarchive.RestoreSettlement(ctx, s.image, pair[0].Root, s.node, batches[0])
	if err != nil || evidence == nil || evidence.Target() != tail.AcceptedID {
		t.Fatal("missing independently verified H2 prefix", err)
	}
	return s, batches, pair
}

// Replay both intervals on one uninterrupted mount. A restart in between
// would legitimately require a second authentication of the installed proof.
func TestRecoveredPublicationPrefix(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires the archived two-range settlement fixture")
	}
	s, ranges, pair := restoreFirstSettlement(t, fixture)
	first, err := ranges[0].Recovery()
	if err != nil {
		t.Fatal(err)
	}
	second, err := recoveryarchive.RestoreSettlement(t.Context(), s.image, pair[0].Root, s.node, ranges[1])
	if err != nil || !first.SameProof(second) || second.Target() != ranges[1].AcceptedID {
		t.Fatal("lost the common authenticated prefix", err)
	}
	head := s.node.Head()
	box, err := s.node.InstalledOutbox(head)
	if err != nil || head.Anchor(box) != ranges[1].Accepted.StateAnchor {
		t.Fatal("wrong terminal state or Outbox", err)
	}
}

func recoveredSigningPrefix(t *testing.T, fixture string) (*service, []publication.Settlement, []da.RecoveryArchive) {
	t.Helper()
	s, batches, pair := restoreFirstSettlement(t, fixture)
	source := filepath.Join(fixture, "source")
	before, sourceStatus := s.node.Head(), s.node.SourceStatus()
	if err := s.node.Close(); err != nil {
		t.Fatal(err)
	}
	s = serviceAtDataDir(t, s.dataDir, source, "")
	if s.node.Head() != before || s.node.SourceStatus() != sourceStatus || before.BlockAnchor() != batches[0].Accepted.BlockAnchor {
		t.Fatal("H2 restart changed the recovered prefix")
	}
	r, err := s.node.Records().InstalledPublicReplay(2)
	if err != nil || r.Body().BuildContext().PublicationPlan == sourceStatus.Published || protocol.CommitResult(r.Header().Kind) == protocol.Normal {
		t.Fatal("missing CL-only UPDATE", err)
	}
	raw, err := s.node.SourceInput(r.Body().BuildContext().PublicationPlan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.image.PublishedAnchor(raw, r.Body().BuildContext().PublicationPlan); err != nil {
		t.Fatal("lost the unpublished candidate", err)
	}
	return s, batches, pair
}

// A retained Validator duty must distinguish a native installation from the
// same Accepted H2 reconstructed without either signed records or History.
func TestRecoveredSigningHistory(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires the archived two-range settlement fixture")
	}
	ctx := t.Context()
	s, batches, pair := recoveredSigningPrefix(t, fixture)
	source := filepath.Join(fixture, "source")
	history := filepath.Join(fixture, "history")
	native := serviceAtGenesis(t, source, "")
	if err := native.bootstrap(ctx, history, 2); err != nil || native.node.Head() != s.node.Head() {
		t.Fatal("native H2 control", err)
	}
	// After a proof-backed restart the same peer headers and records must
	// still match. Receiving them does not confer signing eligibility.
	for h := uint64(1); h <= 2; h++ {
		header, err := native.node.Records().SignedHeaderAt(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.node.CheckInstalledHeader(header); err != nil {
			t.Fatalf("matching peer header rejected at H%d: %v", h, err)
		}
		raw, err := native.node.Records().InstalledRecord(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.node.Import(ctx, raw); err != nil {
			t.Fatalf("matching peer record rejected at H%d: %v", h, err)
		}
	}
	r, err := native.node.Records().InstalledPublicReplay(2)
	if err != nil {
		t.Fatal(err)
	}
	build, ok := r.Body().Auction()
	if !ok {
		t.Fatal("expected an auction")
	}
	plan, err := native.node.PublicPlan(build.Open.PublicationPlan)
	if err != nil {
		t.Fatal(err)
	}
	key := auctionFixtureKey(t, 1)
	journal := t.TempDir()
	v, err := testkeys.Open(journal, key.Private, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.SignOpen(ctx, &build.Open, plan); err != nil {
		t.Fatal(err)
	}
	if err := native.node.CheckSigningHistory(v); err != nil {
		t.Fatal("original native duty did not reconcile", err)
	}
	if err := s.node.CheckSigningHistory(v); err == nil || !strings.Contains(err.Error(), "missing authenticated online history") || s.node.Halted() {
		t.Fatal("a cached journal watermark vouched for an offline store", err)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	checkOffline := func(n *node.Node) {
		t.Helper()
		v, err := testkeys.Open(journal, key.Private, l1source.ArchivedFacts{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = v.Close() }()
		if err := n.CheckSigningHistory(v); err == nil || !strings.Contains(err.Error(), "missing authenticated online history") || n.Halted() {
			t.Fatal("offline prefix passed signer reconciliation or caused a halt", err)
		}
	}
	checkOffline(s.node)
	if err := native.bootstrap(ctx, history, 5); err != nil {
		t.Fatal(err)
	}
	if err := s.bootstrap(ctx, history, 5); err != nil || s.node.Head() != native.node.Head() || s.node.SourceStatus() != native.node.SourceStatus() {
		t.Fatal("native suffix failed after H2 recovery", err)
	}
	bundle, err := s.node.ExportBundle(3)
	if err != nil || len(bundle.Source) == 0 {
		t.Fatal("missing native H3 proof for the repeated candidate", err)
	}
	instance, facts := testsettlement.ArchiveFacts(t, fixture, batches)
	route := filepath.Join(fixture, "route.json")
	openings := filepath.Join(fixture, "accepted-finality")
	for i, f := range facts {
		got, err := l1sync.NativeAccepted(route, openings, s.image, f.ID, f.RegisteredID)
		if err != nil || got.Record() != batches[i].Accepted {
			t.Fatalf("unverified Accepted endpoint H%d: %v", f.Head.H, err)
		}
	}
	// The later registration independently opens H2 as well. Its inclusion
	// in the shared DA evidence must not replace the earlier registration.
	shared, err := l1sync.NativeAccepted(route, openings, s.image, facts[0].ID, facts[1].RegisteredID)
	if err != nil || shared.Record() != batches[0].Accepted {
		t.Fatal("shared H5 registration did not open the same H2", err)
	}
	settlement := protocol.SettlementFacts{
		Network: s.image.NetworkInstanceID(), Genesis: s.image.Commitments.GenesisBlockID,
		Instance: instance, Finalized: &facts[1].Head, FinalizedID: facts[1].ID, FinalizedRecords: facts,
	}
	if err := s.node.PublishSettlement(settlement); err != nil {
		t.Fatal(err)
	}
	s.retention.SignatureArchives, s.retention.SettlementRoute = pair, route
	for i, f := range facts {
		s.retention.SignatureHistory = 5 - f.Head.H
		if changed, err := s.maintainSignatures(ctx, true); err != nil || !changed {
			t.Fatalf("automatic attachment and release H%d: %v", f.Head.H, err)
		}
		progress, err := s.node.SignatureProgress()
		if err != nil || progress.Through != f.Head.H || progress.AcceptedID != f.ID || progress.RemovedSidecars != f.Head.H-2 {
			t.Fatalf("offline Sidecars counted as released at H%d: %+v, %v", f.Head.H, progress, err)
		}
		receipt, err := s.node.History().SignatureArchiveReceipt(batches[i].Accepted.BatchCommitment)
		if err != nil || receipt == nil || receipt.AcceptedID != f.ID || receipt.EndHeight != f.Head.H {
			t.Fatalf("missing archive receipt H%d: %v", f.Head.H, err)
		}
		checkOffline(s.node)
	}
	// A retired journal no longer contains individual duties through H5.
	// Reconcile that journal on exactly the same chain with different local
	// authorization for H1-H2. Both stores have the H5 finalized certificate.
	if err := native.node.PublishSettlement(settlement); err != nil {
		t.Fatal(err)
	}
	native.signerJournal = journal
	native.signer, err = testkeys.Open(journal, key.Private, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	native.retention.SignatureArchives, native.retention.SettlementRoute = pair, route
	native.retention.SignatureHistory = 0
	for _, f := range facts {
		if changed, err := native.maintainSignatures(ctx, true); err != nil || !changed || native.signer.RetiredThrough() != f.Head.H {
			t.Fatalf("native signer retirement H%d: %v", f.Head.H, err)
		}
	}
	if err := errors.Join(native.node.CheckSigningHistory(native.signer), native.signer.Close()); err != nil {
		t.Fatal("native retired signer did not reconcile", err)
	}
	checkOffline(s.node)
	if err := s.node.Close(); err != nil {
		t.Fatal(err)
	}
	for _, a := range pair {
		if err := os.Rename(a.Root, filepath.Join(t.TempDir(), "unmounted")); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := node.OpenNodeContext(ctx, s.dataDir, s.image)
	if err != nil {
		t.Fatal(err)
	}
	// The restarted verifier must have its authenticated Finalized view
	// before the journal retirement can be checked against local history.
	if err := reopened.PublishSettlement(settlement); err != nil {
		t.Fatal(err)
	}
	checkOffline(reopened)
	if reopened.Head() != native.node.Head() || reopened.SourceStatus() != native.node.SourceStatus() {
		t.Fatal("pruning changed H5 on restart")
	}
	for h := uint64(1); h <= 5; h++ {
		want, err := native.node.Records().InstalledNativeReplay(h)
		if err != nil {
			t.Fatal(err)
		}
		got, err := reopened.Records().InstalledNativeReplay(h)
		if err != nil || !got.Equal(want) {
			t.Fatalf("changed input H%d: %v", h, err)
		}
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	checkRecoveredSigningRows(t, s, facts, bundle.Source)
}

// Exercise offline corruption in disposable, closed databases. H2 and H3
// refer to the same physical proof. Only H3 acquired it natively.
func checkRecoveredSigningRows(t *testing.T, s *service, facts []protocol.FinalizedRange, native []byte) {
	t.Helper()
	genesis := filepath.Join(s.dataDir, "genesis")
	db, err := pebble.New(filepath.Join(genesis, "cl"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	for h := uint64(1); h <= 5; h++ {
		online, err := db.Has(storage.FinalizedReplayKey(h))
		if err != nil || online != (h > 2) {
			t.Fatal("wrong online authority", h, err)
		}
		offline, err := db.Has(storage.AuthenticatedReplayKey(h))
		if err != nil || offline != (h <= 2) {
			t.Fatal("wrong offline authority", h, err)
		}
		raw, err := storage.ReadArchiveSource(db, h)
		if err != nil || (len(raw) > 0) != (h == 3 || h == 4) || h == 3 && !bytes.Equal(raw, native) {
			t.Fatal("signature reclamation altered native History", h, err)
		}
	}
	proof := append([]byte("history-evidence/"), facts[1].ID[:]...)
	pages := db.NewIterator([]byte("history-evidence-part/"), nil)
	if !pages.Next() {
		t.Fatal("missing publication pages", pages.Error())
	}
	page := bytes.Clone(pages.Key())
	pages.Release()
	var firstLink, firstInput, secondInputKey, locator []byte
	for h := uint64(1); h <= 2; h++ {
		ref, err := db.Get(binary.BigEndian.AppendUint64([]byte("history-replay/"), h))
		row, readErr := storage.LoadPublicReplay(db, h)
		hash := common.Hash(row.RecordHash())
		if err != nil || readErr != nil || len(ref) != 3*common.HashLength || common.Hash(ref[:32]) != facts[0].ID || common.Hash(ref[32:64]) != hash || common.Hash(ref[64:]) != facts[1].ID {
			t.Fatal("wrong recovery interval or proof target", h, err)
		}
		inputKey := storage.SourceInputKey(row.Body().BuildContext().PublicationPlan)
		if h == 1 {
			firstLink = ref
			firstInput, err = db.Get(inputKey)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			secondInputKey = inputKey
			raw, err := db.Get(inputKey)
			if err != nil {
				t.Fatal(err)
			}
			b, err := s.image.PublishedAnchor(raw, row.Body().BuildContext().PublicationPlan)
			if err != nil {
				t.Fatal(err)
			}
			locator = binary.BigEndian.AppendUint64([]byte("l1-replay-endpoint/"), b.BeaconSlot)
			first, err := db.Get(locator)
			if err != nil || len(first) != 8 || binary.BigEndian.Uint64(first) != h {
				t.Fatal("a later native retry hid the recovered endpoint", err)
			}
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	link := binary.BigEndian.AppendUint64([]byte("history-replay/"), 2)
	for _, tc := range []struct {
		name, stage  string
		key, invalid []byte
	}{
		{"missing proof", "restore height 1", proof, nil},
		{"corrupt proof", "restore height 1", proof, []byte("{")},
		{"missing shared page", "restore height 1", page, nil},
		{"substituted shared page", "publication evidence page checksum mismatch", page, []byte("{}")},
		{"missing H2 link", "restore height 2", link, nil},
		{"H1 link at H2", "restore height 2", link, firstLink},
		{"wrong CL-only preimage", "restore height 2", secondInputKey, firstInput},
		{"missing CL-only locator", "restore height 2", locator, nil},
		{"unrelated earlier endpoint", "restore height 2", locator, binary.BigEndian.AppendUint64(nil, 1)},
		{"later retry locator", "restore height 2", locator, binary.BigEndian.AppendUint64(nil, 3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.CopyFS(filepath.Join(dir, "genesis"), os.DirFS(genesis)); err != nil {
				t.Fatal(err)
			}
			db, err := pebble.New(filepath.Join(dir, "genesis", "cl"), 16, 16, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if tc.invalid == nil {
				err = db.Delete(tc.key)
			} else {
				err = db.Put(tc.key, tc.invalid)
			}
			if err = errors.Join(err, db.Close()); err != nil {
				t.Fatal(err)
			}
			if n, err := node.OpenNodeContext(t.Context(), dir, s.image); err == nil {
				_ = n.Close()
				t.Fatal("reopened with missing recovery authority")
			} else if !strings.Contains(err.Error(), tc.stage) {
				t.Fatalf("expected %q, got %v", tc.stage, err)
			}
		})
	}
}

// Native UPDATE evidence can fill a History gap, but cannot authenticate an
// unsigned Accepted interval. Check both native policies and a repaired store.
func TestOfflineReplayNeedsFinality(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires the archived two-range settlement fixture")
	}
	s, ranges, pair := recoveredSigningPrefix(t, fixture)
	history := filepath.Join(fixture, "history")
	if err := os.CopyFS(filepath.Join(pair[0].Root, "history"), os.DirFS(history)); err != nil {
		t.Fatal(err)
	}
	for _, policy := range []string{"unknown", "native", "repaired"} {
		t.Run(policy, func(t *testing.T) {
			ctx := t.Context()
			target := ranges[1].AcceptedID
			store := s
			if policy == "repaired" {
				for _, h := range []uint64{1, 2} {
					src, err := jsonfile.Read[l1source.History](filepath.Join(history, fmt.Sprintf("%d.history.json", h)))
					if err != nil {
						t.Fatal(err)
					}
					if err := store.node.RestoreHistoryCoverage(h, &src); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				path := ""
				if policy == "native" {
					path = nativeHistoryApproval(t, os.Getenv("METIS_RECOVERY_APPROVAL"))
				}
				t.Setenv("METIS_RECOVERY_APPROVAL", path)
				pubs, err := publication.VerifyFinalized(ctx, s.image, filepath.Join(fixture, "route.json"), filepath.Join(fixture, "publication-evidence-next"), 5, target, publication.ExactEndpoint)
				if err != nil || len(pubs) != 2 || pubs[0].NativeOnly() != (policy == "native") {
					t.Fatal("wrong native policy", err)
				}
				store = serviceAtGenesis(t, filepath.Join(fixture, "source"), "")
				evidence, err := recoveryarchive.RestoreSettlement(ctx, store.image, pair[0].Root, store.node, pubs[0])
				if err != nil || evidence != nil {
					t.Fatal("native replay granted History substitution", err)
				}
			}
			if err := store.node.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := node.OpenNodeContext(ctx, store.dataDir, store.image)
			if err != nil {
				t.Fatal(err)
			}
			if reopened.Head().BlockAnchor() != ranges[0].Accepted.BlockAnchor {
				t.Fatal("changed H2 after restart")
			}
			if err := reopened.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := pebble.New(filepath.Join(store.dataDir, "genesis", "cl"), 16, 16, "", false)
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range []uint64{1, 2} {
				if raw, err := storage.ReadArchiveSource(db, h); err != nil || len(raw) == 0 {
					t.Fatal("missing native History", h, err)
				}
				if err := db.Delete(binary.BigEndian.AppendUint64([]byte("history-replay/"), h)); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Delete(append([]byte("history-evidence/"), target[:]...)); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if n, err := node.OpenNodeContext(ctx, store.dataDir, store.image); err == nil {
				_ = n.Close()
				t.Fatal("unsigned interval reopened after loss of all settlement associations")
			} else if !strings.Contains(err.Error(), "restore height 1: unsigned replay missing finalized publication") {
				t.Fatal(err)
			}
		})
	}
}
