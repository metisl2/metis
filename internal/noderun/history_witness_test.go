package noderun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/internal/testsettlement"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestArchiveMaintenanceQueue(t *testing.T) {
	s := serviceAtGenesis(t, testGenesis, "")
	for _, tc := range []struct {
		name string
		run  func(context.Context, bool) (bool, error)
	}{
		{"signatures", s.maintainSignatures},
		{"history", s.maintainHistoryWitness},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := func(ctx context.Context, manual bool) <-chan error {
				ready, done := make(chan struct{}), make(chan error, 1)
				go func() {
					close(ready)
					changed, err := tc.run(ctx, manual)
					if changed {
						err = errors.New("maintenance changed an empty chain")
					}
					done <- err
				}()
				<-ready
				return done
			}
			s.signatureMaintenance.Lock()
			ctx, cancel := context.WithCancel(t.Context())
			canceled := start(ctx, false)
			automatic := start(t.Context(), false)
			select {
			case err := <-start(t.Context(), true):
				if !errors.Is(err, errPruneBusy) {
					t.Errorf("manual maintenance during contention: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Error("manual maintenance waited for the other pass")
			}
			cancel()
			s.signatureMaintenance.Unlock()
			if err := <-canceled; !errors.Is(err, context.Canceled) {
				t.Errorf("canceled waiter returned %v, want context.Canceled", err)
			}
			if err := <-automatic; err != nil {
				t.Errorf("automatic maintenance did not wait its turn: %v", err)
			}
			if changed, err := tc.run(t.Context(), true); err != nil || changed {
				t.Fatal("manual maintenance after the queue drained", err)
			}
		})
	}
}

func historyWitnessFacts(t *testing.T, fixture string, batches []publication.Settlement) protocol.SettlementFacts {
	t.Helper()
	instance, facts := testsettlement.ArchiveFacts(t, fixture, batches)
	genesis := batches[0].Batches[0].Manifest
	tail := &batches[len(batches)-1]
	return protocol.SettlementFacts{
		Network: genesis.NetworkInstanceID, Genesis: genesis.ParentBlockID, Instance: instance,
		Finalized: &tail.Accepted.BlockAnchor, FinalizedID: tail.AcceptedID, FinalizedRecords: facts,
	}
}

// The fixture is read-only. Every node, archive mount and journal used by
// retention tests lives under its own test directory.
func historyWitnessService(t *testing.T, fixture string, through uint64) (*service, []publication.Settlement) {
	t.Helper()
	ctx := t.Context()
	s := serviceAtGenesis(t, filepath.Join(fixture, "source"), "")
	s.retention.Mode = HistoryFull
	s.retention.SettlementRoute = filepath.Join(fixture, "route.json")
	s.retention.FinalityEvidence = filepath.Join(fixture, "accepted-finality")
	if err := s.bootstrap(ctx, filepath.Join(fixture, "history"), through); err != nil {
		t.Fatal(err)
	}
	tail, err := jsonfile.Read[publication.Settlement](filepath.Join(fixture, "next.verified-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	batches, err := publication.VerifyFinalized(ctx, s.image, s.retention.SettlementRoute, filepath.Join(fixture, "publication-evidence-next"), tail.Accepted.H, tail.AcceptedID, publication.ExactEndpoint)
	if err != nil || len(batches) != 2 || batches[0].Accepted.H != 2 || batches[1].Accepted.H != 5 {
		t.Fatal("expected finalized H2 and H5", err)
	}
	covered := batches
	if through < tail.Accepted.H {
		covered = batches[:1]
	}
	if err := s.node.PublishSettlement(historyWitnessFacts(t, fixture, covered)); err != nil {
		t.Fatal(err)
	}
	s.retention.SignatureArchives = testsettlement.ArchivePair(t, fixture, batches)
	return s, batches
}

func TestHistoryWitnessPolicy(t *testing.T) {
	t.Parallel()
	r := func(h uint64) protocol.FinalizedRange {
		return protocol.FinalizedRange{Head: protocol.BlockAnchor{H: h}, ID: common.BigToHash(new(big.Int).SetUint64(h)), BatchCommitment: common.Hash{5}}
	}
	a, b := r(102), r(105)
	facts := []protocol.FinalizedRange{b, a}
	p := node.HistoryProgress{Through: 102, AcceptedID: a.ID, BatchCommitment: a.BatchCommitment}
	empty := node.HistoryProgress{}
	for _, tc := range []struct {
		head, window uint64
		prior        node.HistoryProgress
		audit        bool
		want         uint64
	}{
		{105, 3, empty, false, 102}, {105, 4, empty, false, 0},
		{105, 0, empty, true, 0}, {105, 200, empty, false, 0},
		{104, 1, p, false, 0}, {105, 1, p, false, 0},
		{106, 1, p, false, 105}, {106, 2, p, false, 0},
		{106, 0, p, false, 0}, {106, 0, p, true, 102},
		{106, 2, p, true, 102}, {108, 3, p, true, 105},
	} {
		got, err := historyWitnessTarget(facts, tc.prior, 101, tc.head, tc.window, tc.audit)
		if err != nil || got.Head.H != tc.want {
			t.Errorf("head %d, window %d, previous %d, audit %t: got %d, want %d (%v)", tc.head, tc.window, tc.prior.Through, tc.audit, got.Head.H, tc.want, err)
		}
	}
	if got, err := historyWitnessTarget([]protocol.FinalizedRange{r(103)}, empty, 101, 105, 3, false); err != nil || got.Head.H != 0 {
		t.Fatal("split the Accepted range at H102", err)
	}
	p.AcceptedID[0] ^= 1
	if _, err := historyWitnessTarget(facts, p, 101, 108, 1, true); err == nil {
		t.Fatal("advanced past a receipt for a different Accepted record")
	}
	if got, err := historyWitnessTarget(facts, empty, 103, 106, 1, false); err != nil || got.Head.H != 105 {
		t.Fatal("lost authenticated import boundary", err)
	}
}

func TestHistoryAuditIdentity(t *testing.T) {
	t.Parallel()
	s := &service{role: GatewayRole, archives: []peer.ID{"east", "west"}}
	s.retention.SignatureArchives = []da.RecoveryArchive{{FailureDomain: "east"}, {FailureDomain: "west"}}
	domains := [2]string{"west", "east"}
	peers := node.HistoryProgress{Domains: domains, Archives: [2]node.VerifiedArchive{{Peer: "west"}, {Peer: "east"}}}
	mounts := node.HistoryProgress{Domains: domains, Archives: [2]node.VerifiedArchive{{NativeDomain: "west"}, {NativeDomain: "east"}}}
	if !s.hasHistoryArchives(peers) || s.hasHistoryArchives(mounts) {
		t.Fatal("reordered Gateway peers and mounted identities are distinct")
	}
	s.retention.SignatureArchives[0].FailureDomain = "new-east"
	if s.hasHistoryArchives(peers) {
		t.Fatal("unchanged Gateway peers masked a changed DA domain")
	}
	s.retention.SignatureArchives[0].FailureDomain = "east"
	s.archives[1] = "new-west"
	if s.hasHistoryArchives(peers) {
		t.Fatal("Gateway advertised verified coverage for an unverified peer")
	}
	s.role = SequencerRole
	if !s.hasHistoryArchives(mounts) || s.hasHistoryArchives(peers) {
		t.Fatal("swapped native mounts must not authorize direct peers")
	}
	s.retention.SignatureArchives[0].FailureDomain = "new-east"
	if s.hasHistoryArchives(mounts) {
		t.Fatal("one stale peer must block the audit of the old identity pair")
	}
}

func openWitnessValidator(t *testing.T, s *service) {
	t.Helper()
	s.role, s.signerJournal = ValidatorRole, t.TempDir()
	key := auctionFixtureKey(t, 1)
	var err error
	s.signer, err = testkeys.Open(s.signerJournal, key.Private, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.signer.Close() })
}

func TestNativeHistoryArchives(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	src := t.TempDir()
	testarchive.Extract(t, testVectors+"/source-history.tar.gz", src)
	s := serviceAtGenesis(t, src, "")
	if err := s.bootstrap(ctx, src, 5); err != nil {
		t.Fatal(err)
	}
	s.retention.Mode, s.retention.HistoryWitness = HistoryArchive, 1
	if changed, err := s.maintainHistoryWitness(ctx, true); changed || err != nil {
		t.Fatal("Archive must retain native materials", err)
	}
	s.retention.Mode, s.retention.HistoryWitness = HistoryFull, 0
	if changed, err := s.maintainHistoryWitness(ctx, true); changed || err != nil {
		t.Fatal("disabled History maintenance changed the store", err)
	}
	s.retention.HistoryWitness = 1
	for _, route := range []string{"", "route.json"} {
		s.retention.SettlementRoute = route
		if changed, err := s.maintainHistoryWitness(ctx, false); changed || !errors.Is(err, errMaintenanceWaiting) {
			t.Fatal("missing recovery sources were not reported", err)
		}
	}
	openWitnessValidator(t, s)
	view := s.node.History()
	load := func(name string) []byte {
		t.Helper()
		v, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	write := func(dir, name string, raw []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// H2, H3 and H4 all propose A -> B. Every Archive bundle must carry
	// a proof, including the NORMAL that publishes it after two CL-only retries.
	a, b := load("1.history.json"), load("2.history.json")
	pair := []da.RecoveryArchive{{Root: t.TempDir(), FailureDomain: "east"}, {Root: t.TempDir(), FailureDomain: "west"}}
	s.retention.SignatureArchives = pair
	dirs := [2]string{}
	for i, m := range pair {
		dirs[i] = filepath.Join(m.Root, "native")
		if err := os.CopyFS(dirs[i], os.DirFS(src)); err != nil {
			t.Fatal(err)
		}
	}
	alternate := load("1.alternate.history.json")
	if bytes.Equal(a, alternate) {
		t.Fatal("missing alternate witness")
	}
	write(dirs[1], "1.history.json", alternate)
	want := s.node.CurrentArchiveCursor()
	archives, err := s.verifyHistoryArchives(ctx, view, 5, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, archive := range archives {
		if archive.NativeDomain != pair[i].FailureDomain || archive.Peer != "" {
			t.Fatalf("archive %d has domain %q and peer %q, want native mount %q", i, archive.NativeDomain, archive.Peer, pair[i].FailureDomain)
		}
		// Only the replay cursor carries tentative finality evidence.
		got := archive.Cursor
		if got.Head != want.Head || !reflect.DeepEqual(got.Published, want.Published) ||
			got.Applied != want.Applied || got.OriginStorageRoot != want.OriginStorageRoot {
			t.Fatalf("native archive %s reached %+v, want %+v", archive.NativeDomain, got, want)
		}
	}
	info, err := os.Stat(dirs[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.replayNativeMount(ctx, view, pair[0].Root, info, 1, nil); err == nil {
		t.Fatal("counted one native directory twice")
	}
	for _, tc := range []struct {
		name, file string
		bad        []byte
	}{
		{"missing CL-only UPDATE", "2.history.json", nil},
		{"missing repeated CL-only UPDATE", "3.history.json", nil},
		{"missing repeated NORMAL UPDATE", "4.history.json", nil},
		{"wrong parent", "2.history.json", a},
		{"extra INHERIT evidence", "5.history.json", b},
		{"different signed representation", "1.ssz", load("2.ssz")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dirs[0], tc.file)
			if tc.bad == nil {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				write(dirs[0], tc.file, tc.bad)
			}
			if _, err := s.verifyHistoryArchives(ctx, view, 5, nil); err == nil {
				t.Fatal("incomplete native Archive passed")
			}
			if tc.file == "5.history.json" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				write(dirs[0], tc.file, load(tc.file))
			}
		})
	}
	if _, err := s.verifyHistoryArchives(ctx, view, 5, nil); err != nil {
		t.Fatal("restored archive failed", err)
	}
}

func validatorWithHistory(t *testing.T, fixture string) (*service, []publication.Settlement) {
	t.Helper()
	if fixture == "" {
		t.Skip("requires archived two-range settlement fixture")
	}
	s, ranges := historyWitnessService(t, fixture, 5)
	openWitnessValidator(t, s)
	for _, a := range s.retention.SignatureArchives {
		if err := os.CopyFS(filepath.Join(a.Root, "native"), os.DirFS(filepath.Join(fixture, "history"))); err != nil {
			t.Fatal(err)
		}
	}
	s.retention.SignatureHistory, s.retention.Witness, s.retention.HistoryWitness = 1000, 2000, 3
	return s, ranges
}

func TestValidatorHistoryWitness(t *testing.T) {
	ctx := t.Context()
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	s, _ := validatorWithHistory(t, fixture)
	pair := s.retention.SignatureArchives
	missing := filepath.Join(pair[1].Root, "native", "2.history.json")
	if err := os.Rename(missing, missing+".saved"); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.maintainHistoryWitness(ctx, true); changed || err == nil || !strings.Contains(err.Error(), "native Archive b") {
		t.Fatal("missing one native Archive incorrectly permitted History GC", err)
	}
	if p, err := s.node.HistoryProgress(); err != nil || p.Through != 0 || s.node.Halted() {
		t.Fatal("advanced during missing native coverage", p, err)
	}
	if err := os.Rename(missing+".saved", missing); err != nil {
		t.Fatal(err)
	}
	local, err := s.node.ExportSignedReplay(1)
	if err != nil || len(local.Source) == 0 {
		t.Fatal("failed attempt affected native record", err)
	}
	if changed, err := s.maintainHistoryWitness(ctx, true); !changed || err != nil {
		t.Fatal("independent History release", err)
	}
	p, err := s.node.HistoryProgress()
	if err != nil || p.Through != 2 || p.Released != 1 || p.Preserved || p.Window != 3 || p.Bytes != uint64(len(local.Source)) {
		t.Fatal("unexpected release", p, err)
	}
	for i, a := range pair {
		if p.Domains[i] != a.FailureDomain || p.Archives[i].NativeDomain != a.FailureDomain || p.Archives[i].Peer != "" || p.Archives[i].Cursor.Head.H != 2 {
			t.Fatal("wrong native source receipt", p)
		}
	}
	if sig, err := s.node.SignatureProgress(); err != nil || sig.Through != 0 || s.signer.RetiredThrough() != 0 {
		t.Fatal("History GC retired signatures", sig, err)
	}
	if w, err := s.node.WitnessPruneProgress(); err != nil || w.Through != 0 {
		t.Fatal("History GC retired execution witnesses", w, err)
	}
	if _, err := s.node.ExportSignedReplay(1); !errors.Is(err, storage.ErrPublishedSourceMissing) {
		t.Fatal("Source advertised after release", err)
	}
	checkValidatorPublication(t, s, local)
	checkHistoryAudit(t, s, p)
}

func checkValidatorPublication(t *testing.T, s *service, local storage.SignedReplay) {
	t.Helper()
	ctx := t.Context()
	pair := s.retention.SignatureArchives
	dir := func(i int) string { return filepath.Join(pair[i].Root, "native") }
	if err := os.Remove(filepath.Join(dir(0), "1.history.json")); err != nil {
		t.Fatal(err)
	}
	alternate, err := os.ReadFile(filepath.Join(dir(1), "1.alternate.history.json"))
	if err != nil || bytes.Equal(alternate, local.Source) {
		t.Fatal("missing alternate proof", err)
	}
	proof := filepath.Join(dir(1), "1.history.json")
	if err := os.WriteFile(proof, alternate, 0600); err != nil {
		t.Fatal(err)
	}
	msg, err := s.historyPublication(ctx, 1)
	if err != nil || !bytes.Equal(msg.Replay.Record, local.Record) || !bytes.Equal(msg.Replay.Source, alternate) {
		t.Fatal("failed to recover an equivalent archived proof with the retained signed record", err)
	}
	if ok, err := s.node.HasNativeSource(1); err != nil || ok {
		t.Fatal("one-shot publication changed local coverage", err)
	}
	reject := func() {
		t.Helper()
		if _, err := s.historyPublication(ctx, 1); !errors.Is(err, storage.ErrPublishedSourceMissing) {
			t.Fatal("Validator served unavailable or unauthorized proof", err)
		}
	}
	pair[1].FailureDomain = "unverified"
	reject()
	pair[1].FailureDomain = "b"
	record := filepath.Join(dir(1), "1.ssz")
	if err := os.WriteFile(record, []byte("wrong Validator"), 0600); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.WriteFile(record, local.Record, 0600); err != nil {
		t.Fatal(err)
	}
	wrong, err := os.ReadFile(filepath.Join(dir(1), "2.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(proof, wrong, 0600); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.WriteFile(proof, alternate, 0600); err != nil {
		t.Fatal(err)
	}
}

func checkHistoryAudit(t *testing.T, s *service, prior node.HistoryProgress) {
	t.Helper()
	ctx := t.Context()
	s.retention.HistoryWitness = 0
	for _, mode := range []string{HistoryFull, HistoryArchive} {
		s.retention.Mode = mode
		if changed, err := s.maintainHistoryWitness(ctx, true); changed || err == nil || !strings.Contains(err.Error(), "native Archive a") {
			t.Fatal("missing dependency hidden after disabling GC", mode, err)
		}
	}
	restore := filepath.Join(s.retention.SignatureArchives[0].Root, "native", "1.history.json")
	raw, err := os.ReadFile(filepath.Join(s.retention.SignatureArchives[1].Root, "native", "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(restore, raw, 0600); err != nil {
		t.Fatal(err)
	}
	pair := s.retention.SignatureArchives
	slices.Reverse(pair)
	if changed, err := s.maintainHistoryWitness(ctx, true); changed || err != nil {
		t.Fatal("reordered archive audit recovery", err)
	}
	if _, err := s.historyPublication(ctx, 1); err != nil {
		t.Fatal("reordered mounts lost verified coverage", err)
	}
	pair[0].FailureDomain, pair[1].FailureDomain = "new-east", "new-west"
	if _, err := s.historyPublication(ctx, 1); !errors.Is(err, storage.ErrPublishedSourceMissing) {
		t.Fatal("substituted unverified native domains", err)
	}
	if changed, err := s.maintainHistoryWitness(ctx, true); changed || !errors.Is(err, errMaintenanceWaiting) {
		t.Fatal("archive audit advertised unavailable native service", err)
	}
	if got, err := s.node.HistoryProgress(); err != nil || !reflect.DeepEqual(got, prior) {
		t.Fatal("audit changed committed History", got, err)
	}
}

func nativeHistoryApproval(t *testing.T, original string) string {
	t.Helper()
	approval, err := jsonfile.Read[map[string]json.RawMessage](original)
	if err != nil {
		t.Fatal(err)
	}
	approval["RequireNative"] = json.RawMessage("true")
	raw, err := json.Marshal(approval)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "approval.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNativeOnlyHistoryWitness(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	s, _ := validatorWithHistory(t, fixture)
	// Both settlements use the same development program. Change its local
	// approval for one pass to exercise the cursor with the snapshot fixture.
	original := os.Getenv("METIS_RECOVERY_APPROVAL")
	receipt := preserveFirstRange(t, s, fixture, nativeHistoryApproval(t, original))
	t.Setenv("METIS_RECOVERY_APPROVAL", original)
	for _, a := range s.retention.SignatureArchives {
		if err := os.Rename(filepath.Join(a.Root, "history"), filepath.Join(a.Root, "withheld")); err != nil {
			t.Fatal(err)
		}
	}
	produceRotationTail(t, s.node, func(uint64, []byte) {})
	checkRetainedHistory(t, s, fixture, receipt)
}

func TestHistoricalProgramRetention(t *testing.T) {
	fixture := os.Getenv("METIS_HISTORY_PROGRAMS")
	s, ranges := validatorWithHistory(t, fixture)
	first, next := ranges[0], ranges[1]
	if first.Accepted.ProofConfigHash == next.Accepted.ProofConfigHash || !first.NativeOnly() || next.NativeOnly() || !publication.KnownHistoryPrograms(ranges) {
		t.Fatal("expected two finalized programs with different History obligations")
	}
	if evidence, err := first.Recovery(); err != nil || evidence != nil {
		t.Fatal("retired program must retain native History", err)
	}
	if evidence, err := next.Recovery(); err != nil || evidence == nil {
		t.Fatal("successor program did not authorize DA replay", err)
	}
	t.Logf("H2 native %s, H5 DA %s", first.Accepted.ProofConfigHash, next.Accepted.ProofConfigHash)
	// Keep the deployment approval and the H1-H2 witnesses unchanged.
	receipt := preserveFirstRange(t, s, fixture, os.Getenv("METIS_RECOVERY_APPROVAL"))
	for _, a := range s.retention.SignatureArchives {
		for _, file := range []string{"3.history.json", "4.history.json"} {
			if err := os.Remove(filepath.Join(a.Root, "history", file)); err != nil {
				t.Fatal(err)
			}
		}
	}
	produceRotationTail(t, s.node, func(uint64, []byte) {})
	t.Run("earlier approval withdrawn", func(t *testing.T) {
		ctx := t.Context()
		view := s.node.History()
		targets := view.FinalizedCandidates(first.Accepted.H)
		if len(targets) != 1 || targets[0].ID != next.AcceptedID {
			t.Fatal("expected H5 after H2")
		}
		recovered, err := recoveryarchive.VerifyPair(ctx, s.image, s.retention.SettlementRoute, s.retention.SignatureArchives, targets[0], view)
		if err != nil {
			t.Fatal(err)
		}
		archives, err := s.verifyHistoryArchives(ctx, view, next.Accepted.H, recovered.Anchors)
		if err != nil {
			t.Fatal(err)
		}
		commit, err := s.node.PrepareHistoryPrune(ctx, recovered, archives, s.retention.HistoryWitness)
		if err != nil {
			t.Fatal(err)
		}
		// Keep H5 approved, but withdraw H2 after staging the proof pages.
		t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(fixture, "recovery-approval.json"))
		if err := commit(); err == nil || !strings.Contains(err.Error(), "approval changed at H2") {
			t.Fatal("expected withdrawal of the H2 native program to block H5", err)
		}
		if p, err := view.HistoryProgress(); err != nil || p.Through != 2 || !p.Preserved {
			t.Fatal("withdrawn approval changed History progress", p, err)
		}
		for _, h := range []uint64{3, 4} {
			if ok, err := s.node.HasNativeSource(h); err != nil || !ok {
				t.Fatal("withdrawn approval lost native History at", h, err)
			}
		}
	})
	checkRetainedHistory(t, s, fixture, receipt)
}

func preserveFirstRange(t *testing.T, s *service, fixture, path string) *node.HistoryArchiveReceipt {
	t.Helper()
	ctx := t.Context()
	for _, a := range s.retention.SignatureArchives {
		if err := os.CopyFS(filepath.Join(a.Root, "history"), os.DirFS(filepath.Join(fixture, "history"))); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("METIS_RECOVERY_APPROVAL", "")
	if changed, err := s.maintainHistoryWitness(ctx, true); changed || err == nil || !strings.Contains(err.Error(), "unrecognized History proof configuration") {
		t.Fatal("unrecognized proof program advanced the cursor", err)
	}
	t.Setenv("METIS_RECOVERY_APPROVAL", path)
	history := filepath.Join(s.retention.SignatureArchives[1].Root, "history", "2.history.json")
	if err := os.Rename(history, history+".saved"); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.maintainHistoryWitness(ctx, true); changed || err == nil {
		t.Fatal("missing old proof permitted History GC", err)
	}
	if p, err := s.node.HistoryProgress(); err != nil || p.Through != 0 || s.node.Halted() {
		t.Fatal("failed old audit moved progress", p, err)
	}
	if err := os.Rename(history+".saved", history); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.maintainHistoryWitness(ctx, true); !changed || err != nil {
		t.Fatal("verified old range did not advance", err)
	}
	p, err := s.node.HistoryProgress()
	if err != nil || p.Through != 2 || !p.Preserved || p.Released != 0 || p.Bytes != 0 {
		t.Fatal("old policy permission or counters", p, err)
	}
	receipt, err := s.node.HistoryArchiveReceipt(p.BatchCommitment)
	if err != nil || receipt == nil || !receipt.Preserved || receipt.Released != 0 || receipt.StartHeight != 1 || receipt.EndHeight != 2 {
		t.Fatal("missing retained old interval", receipt, err)
	}
	for _, h := range []uint64{1, 2, 3, 4} {
		if ok, err := s.node.HasNativeSource(h); err != nil || !ok {
			t.Fatal("old program lost native proof at", h, err)
		}
	}
	return receipt
}

func checkRetainedHistory(t *testing.T, s *service, fixture string, receipt *node.HistoryArchiveReceipt) {
	t.Helper()
	ctx := t.Context()
	if changed, err := s.maintainHistoryWitness(ctx, true); !changed || err != nil {
		t.Fatal("preserved history blocked a subsequent eligible settlement", err)
	}
	head := s.node.Head()
	if err := s.node.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := serviceAtDataDir(t, s.dataDir, filepath.Join(fixture, "source"), HistoryFull)
	next, err := reopened.node.HistoryProgress()
	if err != nil || reopened.node.Head() != head || next.Through != 5 || next.Preserved ||
		next.Released != 0 || next.Bytes != 0 || next.Retained != 1 {
		t.Fatal("H5 must unlink its retries but retain the physical proof still held by H2", next, err)
	}
	old, err := reopened.node.HistoryArchiveReceipt(receipt.BatchCommitment)
	if err != nil || !reflect.DeepEqual(old, receipt) {
		t.Fatal("later recovery changed the native-only receipt", old, err)
	}
	for _, h := range []uint64{1, 2, 3, 4} {
		if ok, err := reopened.node.HasNativeSource(h); err != nil || ok != (h <= 2) {
			t.Fatal("wrong native proof ownership after H5", h, ok, err)
		}
	}
}
