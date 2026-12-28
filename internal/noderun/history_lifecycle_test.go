package noderun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

// All services, mounts and journals are isolated copies. The fixture is
// read-only and contains the native G -> A, A -> B proofs and two Accepted IDs.
func TestFinalizedHistoryLifecycle(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires the archived two-range UPDATE settlement fixture")
	}
	t.Run("Gateway", func(t *testing.T) { checkGatewayHistoryLifecycle(t, fixture) })
	t.Run("Validator", func(t *testing.T) { checkValidatorHistoryLifecycle(t, fixture) })
	t.Run("Sequencer", func(t *testing.T) { checkSequencerHistoryLifecycle(t, fixture) })
	t.Run("SnapshotExport", func(t *testing.T) {
		s, _ := historyWitnessService(t, fixture, 3)
		s.retention.Mode = HistoryArchive
		view, err := s.node.History().SettlementView()
		if err != nil {
			t.Fatal(err)
		}
		target := view.FinalizedRecords[0]
		path := s.recoverySnapshotPath(target.ID, target.RegisteredID)
		// Hold the same exclusive generation as a retiring signature batch.
		synctest.Test(t, func(t *testing.T) {
			if err := s.stateGeneration.Acquire(t.Context(), stateWriterWeight); err != nil {
				t.Fatal(err)
			}
			defer s.stateGeneration.Release(stateWriterWeight)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- s.maintainRecoverySnapshots(ctx) }()
			synctest.Wait()
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatal("snapshot read crossed an exclusive retention commit", err)
			}
		})
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("canceled snapshot became available", err)
		}
		if err := s.maintainRecoverySnapshots(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal("snapshot retry failed", err)
		}
	})
	t.Run("SignatureExport", func(t *testing.T) {
		s, _ := historyWitnessService(t, fixture, 3)
		s.role, s.retention.SignatureHistory = GatewayRole, 1
		s.handlers(t.Context(), true)
		archive, err := da.OpenArchive(t.TempDir(), false)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = archive.Close() }()
		view := s.node.History()
		load := func(_ context.Context, h uint64) ([]byte, error) { return s.node.Records().InstalledRecord(h) }
		policy := da.CollectionPolicy{
			Opening: view.PublishedOpening, Anchor: view.PublicationAnchor,
			Through: 2, MaxWait: time.Minute, InstalledHead: func(_ context.Context, h uint64) (protocol.Head, error) { return view.Records().InstalledHeadAt(h) }, ReadInstalled: load,
		}
		collect := func(id byte) (da.Prepared, error) {
			return archive.Collect(t.Context(), view.Records().GenesisHead(), da.SettlementTarget{Instance: common.Hash{id}}, s.image.Schedule, policy, load)
		}
		old, err := collect(1)
		if err != nil || old.Manifest.EndHeight != 2 {
			t.Fatal("freeze before signature retirement", err)
		}
		reclaimDuringNativeExport(t, s, s.node.History(), func(ctx context.Context) (bool, error) {
			return s.maintainSignatures(ctx, true)
		})
		if _, err := s.node.Records().InstalledRecord(2); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
			t.Fatal("signature remained after the export completed", err)
		}
		for query, status := range map[string]int{"": http.StatusGone, "?form=header": http.StatusOK} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/committed/2"+query, nil)
			req.SetPathValue("height", "2")
			out := httptest.NewRecorder()
			s.committed(out, req)
			if out.Code != status {
				t.Errorf("retired H2%s: got HTTP %d, want %d", query, out.Code, status)
			}
		}
		if raw, err := archive.PreparedInput(old.ID, 2, da.SignatureInput); err != nil || len(raw) == 0 {
			t.Fatal("missing independent Prepared signature", err)
		}
		if got, err := collect(2); err != nil || !reflect.DeepEqual(got, old) {
			t.Fatal("second target could not acquire the complete frozen batch", err)
		}
	})
	t.Run("WitnessExport", func(t *testing.T) {
		s, _ := historyWitnessService(t, fixture, 3)
		openWitnessValidator(t, s)
		reclaimDuringNativeExport(t, s, s.node.History(), func(ctx context.Context) (bool, error) {
			head, err := s.pruneWitnesses(ctx, 1, 2)
			return head.H == 2, err
		})
		if ok, err := s.node.Records().HasWitness(2); ok || err != nil {
			t.Fatal("execution Witness remained after the export completed", err)
		}
	})
}

func checkGatewayHistoryLifecycle(t *testing.T, fixture string) {
	ctx := t.Context()
	source := filepath.Join(fixture, "source")
	s, batches := historyWitnessService(t, fixture, 5)
	observed := historyWitnessFacts(t, fixture, batches)
	archives := [2]*service{}
	for i := range archives {
		archive := serviceAtGenesis(t, source, HistoryArchive)
		archive.retention.SettlementRoute = s.retention.SettlementRoute
		archive.retention.FinalityEvidence = s.retention.FinalityEvidence
		if err := archive.bootstrap(ctx, filepath.Join(fixture, "history"), 5); err != nil {
			t.Fatal(err)
		}
		if err := archive.node.PublishSettlement(observed); err != nil {
			t.Fatal(err)
		}
		if err := archive.maintainRecoverySnapshots(ctx); err != nil {
			t.Fatal(err)
		}
		archive.handlers(ctx, true)
		archives[i] = archive
	}
	control := archives[0].node.History()
	if control.Head() != s.node.Head() {
		t.Fatal("native archive differs from installed tip")
	}
	manifests := da.SettledManifests{batches[0].Batches[0].Manifest, batches[1].Batches[0].Manifest}
	attach := func() {
		t.Helper()
		s.role = GatewayRole
		for _, archive := range archives {
			if err := s.host.Connect(ctx, peer.AddrInfo{ID: archive.host.ID(), Addrs: archive.host.Addrs()}); err != nil {
				t.Fatal(err)
			}
			s.archives = append(s.archives, archive.host.ID())
		}
		s.handlers(ctx, true)
		s.servePublicKeys(ctx, true)
	}
	restart := func(through, signatures, witness uint64) {
		t.Helper()
		tip, status, state := s.node.Head(), s.node.SourceStatus(), s.node.StateAnchor()
		p, err := s.node.History().HistoryProgress()
		if err != nil || p.Through != through {
			t.Fatalf("expected H%d History watermark: %+v, %v", through, p, err)
		}
		checkManifests := func() {
			t.Helper()
			for i, fact := range observed.FinalizedRecords {
				if fact.Head.H > through {
					break
				}
				want, err := manifests[i : i+1].ABIEncode()
				if err != nil {
					t.Fatal(err)
				}
				got, err := s.node.History().FinalizedManifest(fact.BatchCommitment)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatal("missing finalized manifest after History retirement", fact.Head.H, err)
				}
			}
		}
		checkManifests()
		if through > 0 {
			var index uint64
			if through == 5 {
				index = 1
			}
			fact := observed.FinalizedRecords[index]
			if p.AcceptedID != fact.ID || p.BatchCommitment != fact.BatchCommitment || p.Window != s.retention.HistoryWitness ||
				p.Domains != [2]string{"a", "b"} {
				t.Fatal("wrong History receipt", p)
			}
			receipt, err := s.node.History().HistoryArchiveReceipt(fact.BatchCommitment)
			if err != nil || receipt == nil || receipt.StartHeight != batches[index].Batches[0].Manifest.StartHeight ||
				receipt.EndHeight != through || receipt.AcceptedID != fact.ID || receipt.Window != p.Window ||
				receipt.Preserved || receipt.Domains != p.Domains || !reflect.DeepEqual(receipt.Archives, p.Archives) {
				t.Fatal("missing or inconsistent History archive receipt", receipt, err)
			}
			bundle, err := control.ExportBundle(1 + index)
			if err != nil || receipt.Released != 1 || receipt.Retained != p.Retained || receipt.Bytes != uint64(len(bundle.Source)) {
				t.Fatal("receipt does not measure this interval's released proof", receipt, err)
			}
			for i, a := range p.Archives {
				if a.Peer != s.archives[i] || a.Cursor.Head.BlockAnchor() != fact.Head {
					t.Fatal("wrong native recovery archive cursor", a)
				}
			}
		}
		sig, err := s.node.SignatureProgress()
		if err != nil || sig.Through != signatures || sig.RemovedSidecars != signatures {
			t.Fatal("unexpected signature progress", sig, err)
		}
		w, err := s.node.WitnessPruneProgress()
		if err != nil || w.Through != witness {
			t.Fatal("unexpected execution Witness progress", w, err)
		}
		report := readLocalStatus(t, s)
		if report.Ranges.HistoryPrunedThrough != through || report.Ranges.SignaturePrunedThrough != signatures ||
			report.Ranges.WitnessPrunedThrough != witness || report.Retention.HistoryWitness != s.retention.HistoryWitness ||
			report.HistoryDiskDelta != s.lastHistoryDiskDelta {
			t.Fatal("wrong maintenance status", report.Ranges)
		}
		if through != 0 {
			if !reflect.DeepEqual(report.HistoryWitness, &p) {
				t.Fatal("status omitted the History receipt")
			}
			t.Logf("H%d History compaction delta %d bytes", through, report.HistoryDiskDelta)
		}
		if err := errors.Join(s.host.Close(), s.node.Close()); err != nil {
			t.Fatal(err)
		}
		checkRetainedHistoryRows(t, s.dataDir, control, p, signatures, witness)
		// No archive, external evidence directory or observed settlement
		// is available to the database's restart verifier.
		previous := s
		s = serviceAtDataDir(t, previous.dataDir, source, "")
		if s.node.Halted() || s.node.Head() != tip || s.node.SourceStatus() != status || s.node.StateAnchor() != state {
			t.Fatalf("restart changed installed history through H%d", through)
		}
		if got, err := s.node.History().HistoryProgress(); err != nil || !reflect.DeepEqual(got, p) {
			t.Fatalf("restart replaced History progress: %+v, %v", got, err)
		}
		checkManifests()
		if missing, err := s.node.History().CompareRecovered(ctx, control, manifests); err != nil || len(missing) != 0 {
			t.Fatal("different replay, fees, roots, Outbox or Anchor inputs", err)
		}
		s.retention = previous.retention
		if err := s.node.PublishSettlement(observed); err != nil {
			t.Fatal(err)
		}
		attach()
	}
	s.retention.HistoryWitness = 3
	restart(0, 0, 0)
	first := batches[0].Batches[0]
	// A previous successful archive verification never excuses a lost Blob.
	for _, mount := range s.retention.SignatureArchives {
		file := filepath.Join(mount.Root, dastore.BlobKey(first.Manifest.NetworkInstanceID, first.BatchID, 0))
		if err := os.Rename(file, file+".held"); err != nil {
			t.Fatal(err)
		}
		if changed, err := s.maintainHistoryWitness(ctx, true); changed || err == nil {
			t.Fatal("missing DA carrier released local History", err)
		}
		if err := os.Rename(file+".held", file); err != nil {
			t.Fatal(err)
		}
	}
	var withheld atomic.Bool
	archives[1].host.ServeHistory(func(h uint64) (storage.ReplayBundle, error) {
		bundle, err := archives[1].node.ExportBundle(h)
		if h == 2 && len(bundle.Source) > 0 {
			withheld.Store(true)
			bundle.Source = nil
		}
		return bundle, err
	})
	if changed, err := s.maintainHistoryWitness(ctx, true); changed || err == nil || !withheld.Load() {
		t.Fatalf("missing H2 native proof: changed %v, withheld %v, %v", changed, withheld.Load(), err)
	}
	archives[1].serveArchiveHistory()
	restart(0, 0, 0)
	// Populate the Gateway cache before reclaiming only the source.
	if _, err := s.history.Object(2); err != nil {
		t.Fatal(err)
	}
	reclaimDuringNativeExport(t, s, control, func(ctx context.Context) (bool, error) {
		return s.maintainHistoryWitness(ctx, true)
	})
	s.retention.FinalityEvidence = ""
	checkPrunedGateway(t, s, archives, source, historyWitnessFacts(t, fixture, batches[:1]))
	s.retention.FinalityEvidence = filepath.Join(fixture, "accepted-finality")
	restart(2, 0, 0)
	checkCalls := func(h uint64) {
		t.Helper()
		if ok, err := s.node.HasNativeSource(h); err != nil || ok {
			t.Fatalf("expected released UPDATE at H%d: %v", h, err)
		}
		want, err := archives[0].node.InstalledView().SystemCalls(ctx, h)
		if err != nil || want == nil || len(want.Calls) == 0 {
			t.Fatalf("missing signed system calls at H%d: %v", h, err)
		}
		if got, err := s.node.InstalledView().SystemCalls(ctx, h); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("system calls after History retirement differ at H%d: %v", h, err)
		}
	}
	checkCalls(1)
	if _, err := s.pruneWitnesses(ctx, 1, 2); err != nil {
		t.Fatal(err)
	}
	s.retention.SignatureHistory = 3
	if changed, err := s.maintainSignatures(ctx, true); !changed || err != nil {
		t.Fatal("signed retirement after History", err)
	}
	rotate := func(h uint64) {
		t.Helper()
		before := s.node.Head()
		s.retention.CLState, s.retention.State = 1, 1
		if err := s.maintainState(ctx); err != nil || s.node.StateAnchor().H != h || s.node.Head() != before {
			t.Fatalf("rotate after History release to H%d from H%d: %v", h, before.H, err)
		}
		s.retention.CLState, s.retention.State = 0, 0
		restart(h, h, h)
	}
	rotate(2)
	for height, status := range map[string]int{"1": http.StatusGone, "2": http.StatusOK} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/committed/"+height+"?form=opening", nil)
		req.SetPathValue("height", height)
		out := httptest.NewRecorder()
		s.committed(out, req)
		if out.Code != status {
			t.Errorf("Published opening H%s after rotation: got HTTP %d, want %d", height, out.Code, status)
		}
	}
	// Only the independent native archives supply new records. Keep the
	// H5 read view pinned as the comparison point for historical queries.
	produceRotationTail(t, archives[0].node, func(_ uint64, raw []byte) {
		if err := archives[1].withWriter(func(w chainWriter) error {
			_, err := w.apply(func() error { return archives[1].node.Import(ctx, raw) })
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
	fetchNativeSuccessor(t, s, archives[0])
	s.retention.HistoryWitness, s.retention.Witness, s.retention.SignatureHistory = 1, 1, 1
	simultaneousHistoryWake(t, s, 5)
	checkCalls(4)
	rotate(5)
	checkPrunedCoverage(t, s, archives[0])
	for s.node.Head().H < 8 {
		fetchNativeSuccessor(t, s, archives[1])
	}
	// The attested Observation belongs to the native proof. Restarting
	// from a local checkpoint must never manufacture it from AnchorSSZ.
	got, want := s.node.CurrentArchiveCursor(), archives[0].node.CurrentArchiveCursor()
	if got.Published.Observation != (common.Hash{}) || want.Published.Observation == (common.Hash{}) {
		t.Fatal("wrong native observation after checkpoint recovery", got.Published.Observation, want.Published.Observation)
	}
	want.Published.Observation = common.Hash{}
	if !reflect.DeepEqual(got, want) || s.node.SourceStatus() != archives[0].node.SourceStatus() {
		t.Fatalf("native synchronization changed the source or roots after two rotations: got %+v, want %+v", got, want)
	}
	t.Log("rotated H2 and H5, restored missing external snapshot proofs, synchronized H8")
}

// Stop an actual admin request at ExportArchive's first cancellation check,
// after it has selected a generation and before it reads any physical row.
type pausedArchiveRead struct {
	context.Context
	pause func()
}

func (r pausedArchiveRead) Err() error {
	r.pause()
	return r.Context.Err()
}

func reclaimDuringNativeExport(t *testing.T, s *service, control *node.History, reclaim func(context.Context) (bool, error)) {
	t.Helper()
	want, err := control.ExportArchive(t.Context(), 2)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	started, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	read := pausedArchiveRead{ctx, sync.OnceFunc(func() {
		close(started)
		select {
		case <-resume:
		case <-ctx.Done():
		}
	})}
	req := httptest.NewRequestWithContext(read, http.MethodGet, "/archive/2", nil)
	req.SetPathValue("height", "2")
	out := httptest.NewRecorder()
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	workers.Go(func() { s.exportArchive(out, req) })
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if s.stateGeneration.TryAcquire(stateWriterWeight) {
		s.stateGeneration.Release(stateWriterWeight)
		t.Fatal("native archive export does not protect its reader")
	}
	var changed bool
	workers.Go(func() {
		changed, err = reclaim(ctx)
		close(done)
	})
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	// Existing reader still owns one unit. Failure to acquire a second
	// unit demonstrates that the maintenance writer reached the barrier.
	for s.stateGeneration.TryAcquire(1) {
		s.stateGeneration.Release(1)
		select {
		case <-done:
			close(resume)
			workers.Wait()
			t.Fatalf("maintenance overtook export, changed %v, err %v, HTTP %d", changed, err, out.Code)
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(resume)
	workers.Wait()
	if !changed || err != nil {
		t.Fatal("release H1-H2", err)
	}
	var got node.Archive
	if err := json.Unmarshal(out.Body.Bytes(), &got); err != nil || out.Code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Fatal("in-flight export changed while reclaiming H2", out.Code, err)
	}
	out = httptest.NewRecorder()
	s.exportArchive(out, req)
	if out.Code != http.StatusNotFound {
		t.Fatal("new archive read still found reclaimed H2", out.Code)
	}
}

func checkRetainedHistoryRows(t *testing.T, dir string, control *node.History, p node.HistoryProgress, signatures, witness uint64) {
	t.Helper()
	db, err := pebble.New(filepath.Join(dir, "genesis", "cl"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	has := func(key []byte, want bool) {
		t.Helper()
		if got, err := db.Has(key); err != nil || got != want {
			t.Fatalf("physical row %x: got %v, want %v, %v", key, got, want, err)
		}
	}
	var released, retained, logical uint64
	for h := uint64(1); h <= 5; h++ {
		r, err := control.Records().InstalledNativeReplay(h)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := r.Public().MarshalSSZ()
		if err != nil {
			t.Fatal(err)
		}
		if got, err := db.Get(storage.ReplayKey(h)); err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("changed Replay H%d: %v", h, err)
		}
		if h == 3 || h == 5 {
			original, err := db.Get(storage.InvalidCandidateKey(h))
			if err != nil || !r.EqualOriginal(original) {
				t.Fatalf("changed native candidate H%d: %v", h, err)
			}
			has(storage.MissingCandidateKey(h), false)
		}
		has(storage.SignatureSidecarKey(h), h > signatures)
		has(storage.WitnessKey(h), h > witness)
		has(storage.ArchiveSourceKey(h), h <= 4 && h > p.Through)
		if h > 4 {
			continue
		}
		parent, err := control.PublicationRoot(r.Public().Body().BuildContext().Parent)
		if err != nil {
			t.Fatal(err)
		}
		plan := r.Public().Body().BuildContext().PublicationPlan
		if plan == parent {
			t.Fatal("expected UPDATE", h)
		}
		input, err := db.Get(storage.SourceInputKey(plan))
		if err != nil || len(input) != 252 {
			t.Fatal("missing installed Anchor", h, err)
		}
		bundle, err := control.ExportBundle(h)
		if err != nil || len(bundle.Source) == 0 {
			t.Fatal("native archive failed to retain source", h, err)
		}
		key := storage.ReplaySourceKey(parent, plan)
		has(storage.SourceWitnessKey(parent, plan), false)
		has(key, p.Through == 0 || p.Through == 2 && h > 1)
		if h > p.Through {
			ref, raw, err := storage.ReadReferencedSource(db, h)
			if err != nil || !bytes.Equal(ref, key) || !bytes.Equal(raw, bundle.Source) {
				t.Fatal("changed source", h, err)
			}
		} else if h == 1 || h == 4 {
			released++
			logical += uint64(len(bundle.Source))
		} else if h == 2 && p.Through == 2 {
			retained++
		}
	}
	if p.Released != released || p.Retained != retained || p.Bytes != logical || p.Preserved || len(p.Deferred) != 0 {
		t.Fatalf("logical release differs from physical objects: %+v, expected released %d retained %d bytes %d", p, released, retained, logical)
	}
	t.Logf("H%d: released %d objects, %d bytes; retained shared %d; signatures H%d, witnesses H%d", p.Through, released, logical, retained, signatures, witness)
}

func simultaneousHistoryWake(t *testing.T, s *service, through uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	s.signatureWake, s.historyWake = make(chan struct{}, 1), make(chan struct{}, 1)
	var workers sync.WaitGroup
	workers.Go(func() { s.maintainSignatureHistory(ctx) })
	workers.Go(func() { s.maintainHistory(ctx) })
	defer func() { cancel(); workers.Wait() }()
	s.signalHistory()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var last [3]uint64
	var previous historyProgress
	for {
		view := s.node.History()
		p, ep := view.HistoryProgress()
		a, ea := view.SignatureProgress()
		w, ew := view.WitnessPruneProgress()
		if err := errors.Join(ep, ea, ew); err != nil {
			t.Fatal(err)
		}
		s.statusMu.RLock()
		status := s.historyStatus
		s.statusMu.RUnlock()
		if progress := [3]uint64{p.Through, a.Through, w.Through}; progress != last || status != previous {
			t.Logf("automatic History H%d, signatures H%d, execution Witness H%d, waiting %+v", p.Through, a.Through, w.Through, status)
			last, previous = progress, status
		}
		if p.Through == through && a.Through == through && w.Through == through {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("one wake at H%d advanced History to H%d, signatures to H%d, Witness to H%d: %+v", view.Head().H, p.Through, a.Through, w.Through, status)
		case <-tick.C:
		}
	}
}

func checkPrunedGateway(t *testing.T, s *service, archives [2]*service, source string, finalized protocol.SettlementFacts) {
	t.Helper()
	ctx := t.Context()
	if p, err := s.node.WitnessPruneProgress(); err != nil || p.Through != 0 || p.Archives != [2]node.VerifiedArchive{} {
		t.Fatal("History release advanced Witness coverage", p, err)
	}
	if p, err := s.node.SignatureProgress(); err != nil || p.Through != 0 {
		t.Fatal("History release advanced signature coverage", p, err)
	}
	if _, err := s.history.Object(2); err == nil {
		t.Fatal("Gateway served a stale cached H2 bundle")
	}
	if !slices.Equal(s.verifiedWitnessArchives(2), s.archives) || len(s.verifiedWitnessArchives(3)) != 0 {
		t.Fatal("Gateway relay does not match its independently verified History gap")
	}
	client := serviceAtGenesis(t, source, HistoryFull)
	client.handlers(ctx, false)
	accept := func(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult {
		return pubsub.ValidationAccept
	}
	mesh, err := client.host.JoinPublic(ctx, nil, accept, accept, accept)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mesh.Routing.Close() }()
	relay := s.host.ID()
	if err := client.host.Connect(ctx, peer.AddrInfo{ID: relay, Addrs: s.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	for h := uint64(1); h <= 2; h++ {
		if _, err := client.host.FetchSignedReplay(ctx, relay, h); err == nil {
			t.Fatal("exported a signed UPDATE without History", h)
		}
		if _, err := client.host.FetchBundle(ctx, relay, h); err == nil {
			t.Fatal("exported a bundle without History", h)
		}
		page, err := client.host.HistoryAvailability(ctx, relay, p2p.AvailabilityRequest{Height: h})
		if err != nil || !page.HasRawSignatures {
			t.Fatal("independent signature preimages lost", h, err)
		}
		record, err := client.host.FetchReplayRecord(ctx, relay, page.Record)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.node.ExportArchive(ctx, h); !errors.Is(err, storage.ErrPublishedSourceMissing) {
			t.Fatal("missing History succeeded as native archive", err)
		}
		if _, err := s.node.TransitionWitness(ctx, new(record.Public())); !errors.Is(err, storage.ErrPublishedSourceMissing) {
			t.Fatal("missing History succeeded as prover input", err)
		}
		raw, err := s.node.Records().InstalledRecord(h)
		if err != nil {
			t.Fatal(err)
		}
		signed, err := protocol.DecodeRecord(raw)
		if err != nil || len(signed.SignerKeys) == 0 {
			t.Fatal("lost independent signer identities", err)
		}
		key := signed.SignerKeys[0]
		ref := key.Record(protocol.NetworkInstanceID(record.Public().Header().NetworkInstanceID))
		keys, err := client.host.FetchPublicKeys(ctx, relay, []protocol.KeyRecord{ref})
		if err != nil || len(keys) != 1 || !bytes.Equal(keys[0].PublicKey, key.PublicKey) {
			t.Fatal("public key unavailable", h, err)
		}
	}
	// The first archive can return a syntactically complete Witness while
	// omitting the corresponding Source. The same Gateway can try its peer.
	var tried atomic.Bool
	archives[0].host.ServeHistory(func(h uint64) (storage.ReplayBundle, error) {
		b, err := archives[0].node.ExportBundle(h)
		if h == 2 {
			tried.Store(true)
			b.Source = nil
		}
		return b, err
	})
	defer archives[0].serveArchiveHistory()
	// A fresh observer has only an independently verified Accepted fact.
	// Neither peer has a mounted manifest directory or another fallback.
	observer := serviceAtGenesis(t, source, HistoryFull)
	observer.role = ObserverRole
	if err := observer.node.PublishSettlement(finalized); err != nil {
		t.Fatal(err)
	}
	if err := observer.host.Connect(ctx, peer.AddrInfo{ID: relay, Addrs: s.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	if err := observer.pullFinalized(ctx, relay); err != nil || observer.node.Head().BlockAnchor() != *finalized.Finalized || !tried.Load() {
		t.Fatalf("single Gateway finalized pull without a local manifest reached H%d, first Archive tried %v: %v", observer.node.Head().H, tried.Load(), err)
	}
	for h := uint64(1); h <= 2; h++ {
		if has, err := observer.node.HasNativeSource(h); err != nil || !has {
			t.Fatal("finalized pull omitted the original UPDATE", h, err)
		}
	}
	tried.Store(false)
	for h := uint64(1); h <= 5; h++ {
		var bundle storage.ReplayBundle
		var err error
		switch h {
		case 1:
			bundle, err = client.host.FetchRelayedBundle(ctx, relay, h, false)
		case 2:
			peers := p2p.EvidenceSources{Records: []peer.ID{relay}, Relays: []peer.ID{relay}}
			cursor := client.node.CurrentArchiveCursor()
			input, e := client.fetchEvidenceHeight(ctx, peers, h, client.node.History(), &cursor)
			if e != nil || !tried.Load() || len(input.Source) == 0 {
				t.Fatal("incomplete first Archive blocked second", e)
			}
			bundle, err = client.host.FetchRelayedBundle(ctx, relay, h, false)
			if err != nil || len(bundle.Record) == 0 || !bytes.Equal(bundle.Witness, input.Witness) {
				t.Fatal("missing relayed signature or Witness", err)
			}
			bundle.Source = input.Source
		default:
			bundle, err = client.host.FetchBundle(ctx, relay, h)
		}
		if err != nil {
			t.Fatalf("native gateway H%d: %v", h, err)
		}
		if h == 3 {
			missing := bundle
			missing.Source = nil
			if _, err := client.node.ReplayBundle(ctx, missing, nil, nil); err == nil || client.node.Head().H != 2 || client.node.Halted() {
				t.Fatal("the same CL-only candidate bypassed H3 native authentication", err)
			}
		}
		if h == 5 {
			raw, e := client.host.FetchSignedReplay(ctx, relay, h)
			if e != nil || len(raw.Source) != 0 || len(bundle.Source) != 0 || !bytes.Equal(raw.Record, bundle.Record) {
				t.Fatal("INHERIT serving changed", e)
			}
		}
		if _, err := client.node.ReplayBundle(ctx, bundle, nil, nil); err != nil {
			t.Fatal("Gateway successor", h, err)
		}
	}
	if client.node.Head() != s.node.Head() {
		t.Fatal("Gateway recovery diverged")
	}
}

func checkPrunedCoverage(t *testing.T, s, archive *service) {
	t.Helper()
	ctx := t.Context()
	trust, ok := s.node.StateCheckpointTrust()
	if !ok || s.node.StateAnchor().H != 5 {
		t.Fatal("missing H5 checkpoint")
	}
	original, err := jsonfile.Read[chainsnapshot.Snapshot](archive.recoverySnapshotPath(trust.AcceptedID, trust.RegisteredID))
	if err != nil {
		t.Fatal(err)
	}
	export := func() (*chainsnapshot.Snapshot, error) {
		return s.node.ExportSnapshot(ctx, trust, original.Registration, original.Evidence, nil)
	}
	load := func(h uint64) l1source.History {
		t.Helper()
		b, err := s.host.FetchBundle(ctx, archive.host.ID(), h)
		if err != nil {
			t.Fatal(err)
		}
		var proof l1source.History
		if err := json.Unmarshal(b.Source, &proof); err != nil {
			t.Fatal(err)
		}
		return proof
	}
	first, second := load(1), load(4)
	a, err := first.Successor(s.image.SourceAuthority(), s.image.Anchor())
	if err != nil {
		t.Fatal(err)
	}
	b, err := second.Successor(s.image.SourceAuthority(), a)
	if err != nil || len(second.Beacon) == 0 || len(second.Execution) == 0 {
		t.Fatal("no intermediate facts", err)
	}
	for _, endpoint := range []l1source.Anchor{a, b} {
		if known, err := s.node.PublishedL1Coverage(endpoint); !known || err != nil {
			t.Fatal("lost known endpoint", err)
		}
		endpoint.Finality[0] ^= 1
		if _, err := s.node.PublishedL1Coverage(endpoint); !errors.Is(err, l1source.ErrFinalityConflict) {
			t.Fatal("lost same-slot conflict", err)
		}
	}
	beacon := second.Beacon[len(second.Beacon)/2]
	el := second.Execution[len(second.Execution)/2]
	middle := l1source.Anchor{BeaconSlot: beacon.Slot, Finality: beacon.Hash(), Number: el.Number.Uint64(), Execution: el.Hash()}
	bad := middle
	bad.Execution[0] ^= 1
	for _, obs := range []l1source.Anchor{middle, bad} {
		if known, err := s.node.PublishedL1Coverage(obs); known || err != nil || s.node.Halted() {
			t.Fatal("coverage gap implied ancestry or conflict", err)
		}
	}
	if err := s.node.RestoreHistoryCoverage(4, &first); err == nil || s.node.Halted() {
		t.Fatal("wrong parent restored old coverage", err)
	}
	if err := s.node.StageHistory(&first); !errors.Is(err, l1source.ErrNotSuccessor) || s.node.Halted() {
		t.Fatal("the authenticated earlier endpoint caused a halt", err)
	}
	t.Logf("published slots %d and %d remain known, intermediate slot %d waits for ancestry", a.BeaconSlot, b.BeaconSlot, middle.BeaconSlot)
	for _, step := range []struct {
		h     uint64
		proof *l1source.History
	}{{1, &first}, {4, &second}} {
		if snap, err := export(); err == nil || snap != nil || !strings.Contains(err.Error(), "snapshot missing native History") {
			t.Fatal("incomplete external export", err)
		}
		if err := s.node.RestoreHistoryCoverage(step.h, step.proof); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.node.PublishedL1Coverage(middle); !ok || err != nil {
		t.Fatal("verified ancestry did not repair the gap", err)
	}
	if _, err := s.node.PublishedL1Coverage(bad); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("lost repaired ancestry conflict", err)
	}
	if ok, err := s.node.HasNativeSource(2); ok || err != nil {
		t.Fatal("H4 repair authorized another height", err)
	}
	external, err := export()
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(external)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("re-export differs from independent archive", err)
	}
	dir := t.TempDir()
	if err := node.InstallSnapshot(dir, s.image, external, trust); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNodeContext(ctx, dir, s.image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	next, err := s.host.FetchBundle(ctx, archive.host.ID(), 6)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.ReplayBundle(ctx, next, nil, nil); err != nil || n.Head() != s.node.Head() {
		t.Fatal("re-import and H6 continuation", err)
	}
}

func mountNativeHistory(t *testing.T, fixture string, s *service) string {
	t.Helper()
	native := filepath.Join(fixture, "history")
	for _, mount := range s.retention.SignatureArchives {
		if err := os.CopyFS(filepath.Join(mount.Root, "native"), os.DirFS(native)); err != nil {
			t.Fatal(err)
		}
	}
	return native
}

func checkValidatorHistoryLifecycle(t *testing.T, fixture string) {
	ctx := t.Context()
	source := filepath.Join(fixture, "source")
	s, batches := historyWitnessService(t, fixture, 3)
	observed := historyWitnessFacts(t, fixture, batches[:1])
	native := mountNativeHistory(t, fixture, s)
	// The original Validator authorized the H2 UPDATE, despite its CL-only
	// result. Bind its durable journal to the actual H1 parent and Plan.
	s.role = ValidatorRole
	r, err := s.node.Records().InstalledPublicReplay(2)
	if err != nil {
		t.Fatal(err)
	}
	auction, ok := r.Body().Auction()
	if !ok {
		t.Fatal("missing H2 auction")
	}
	parent, err := s.node.InstalledPublication(1)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.node.SourceInput(parent.AnchorRoot)
	if err != nil {
		t.Fatal(err)
	}
	q, err := s.node.SourceInput(r.Body().BuildContext().PublicationPlan)
	if err != nil {
		t.Fatal(err)
	}
	journal := t.TempDir()
	sourceFacts := l1source.ArchivedFacts{}
	key := auctionFixtureKey(t, 1)
	s.signerJournal = journal
	s.signer, err = testkeys.Open(journal, key.Private, sourceFacts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.signer.SignOpen(ctx, &auction.Open, append(p, q...)); err != nil {
		t.Fatal(err)
	}
	if err := s.node.CheckSigningHistory(s.signer); err != nil {
		t.Fatal(err)
	}
	// Isolate the reverse order from the Gateway pass. A signer can first
	// drop its execution Witness without losing either signed source.
	if _, err := s.pruneWitnesses(ctx, 1, 2); err != nil {
		t.Fatal(err)
	}
	w, err := s.node.WitnessPruneProgress()
	if err != nil || w.Through != 2 || w.Archives != [2]node.VerifiedArchive{} {
		t.Fatal("unexpected signer execution Witness coverage", w, err)
	}
	for h := uint64(1); h <= 2; h++ {
		if has, err := s.node.Records().HasWitness(h); err != nil || has {
			t.Fatal("execution Witness still present", h, err)
		}
		if signed, err := s.node.ExportSignedReplay(h); err != nil || len(signed.Record) == 0 || len(signed.Source) == 0 {
			t.Fatal("execution Witness release lost a native signed UPDATE", h, err)
		}
	}
	s.retention.HistoryWitness, s.retention.SignatureHistory = 1, 1
	if changed, err := s.maintainSignatures(ctx, true); !changed || err != nil || s.signer.RetiredThrough() != 2 {
		t.Fatal("independent signature retirement", err)
	}
	if p, err := s.node.History().HistoryProgress(); err != nil || p.Through != 0 {
		t.Fatal("signature retirement advanced History", err)
	}
	if ok, err := s.node.HasNativeSource(2); err != nil || !ok {
		t.Fatal("signature retirement removed H2 proof", err)
	}
	if changed, err := s.maintainHistoryWitness(ctx, true); !changed || err != nil {
		t.Fatal("independent History release", err)
	}
	progress, err := s.node.HistoryProgress()
	if err != nil || progress.Through != 2 || progress.Released != 1 || progress.Retained != 1 || progress.Preserved {
		t.Fatal("signing node's History release did not preserve the repeated UPDATE", progress, err)
	}
	for i, a := range progress.Archives {
		if a.Peer != "" || a.NativeDomain != s.retention.SignatureArchives[i].FailureDomain || a.Cursor.Head.H != 2 {
			t.Fatal("History release skipped the independent native archive", a)
		}
	}
	if ok, err := s.node.HasNativeSource(2); err != nil || ok {
		t.Fatal("retired H2 proof remained available", err)
	}
	if _, err := s.historyPublication(ctx, 1); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatal("Validator relayed a retired signature", err)
	}
	if _, err := s.recoveredPublication(ctx, 1); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatal("native mount restored a retired signature", err)
	}
	if err := errors.Join(s.host.Close(), s.node.Close(), s.signer.Close()); err != nil {
		t.Fatal(err)
	}
	reopened := serviceAtDataDir(t, s.dataDir, source, "")
	reopened.role, reopened.retention = ValidatorRole, s.retention
	if err := reopened.node.PublishSettlement(observed); err != nil {
		t.Fatal(err)
	}
	v, err := testkeys.Open(journal, key.Private, sourceFacts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = v.Close() }()
	if err := reopened.node.CheckSigningHistory(v); err != nil || v.RetiredThrough() != 2 {
		t.Fatal("native journal reconciliation", err)
	}
	// The unfinalized H3 still holds A -> B, but the next retry H4 needs
	// its own UPDATE witness even after a successful offline restart.
	n := reopened.node
	if ok, err := n.HasNativeSource(3); err != nil || !ok {
		t.Fatal("lost H3's shared proof", err)
	}
	root, err := os.OpenRoot(native)
	if err != nil {
		t.Fatal(err)
	}
	next, err := storage.ReadReplayBundle(root, 4)
	if err := errors.Join(err, root.Close()); err != nil {
		t.Fatal(err)
	}
	missing := next
	missing.Source = nil
	if _, err := n.ReplayBundle(ctx, missing, v, nil); !errors.Is(err, storage.ErrPublishedSourceMissing) || n.Head().H != 3 || n.Halted() {
		t.Fatal("reclaimed H2 or retained H3 supplied H4's UPDATE proof", err)
	}
	if _, err := n.ReplayBundle(ctx, next, v, nil); err != nil {
		t.Fatal("native H4 retry", err)
	}
	if err := n.ReplayDirectory(ctx, native, 5, v); err != nil || n.Head().BlockAnchor() != batches[1].Accepted.BlockAnchor {
		t.Fatal("native H5 diverged after History release", err)
	}
	seq, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 2).Private, sourceFacts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = seq.Close() }()
	clock := nativeSigningClock(n.Head().Time + 1)
	quote := protocol.Quote{BidGwei: 30}
	if raw, err := n.Produce(ctx, &clock, v, seq, quote); err == nil || !strings.Contains(err.Error(), "unknown archived finalized fact") || len(raw) != 0 || n.Halted() {
		t.Fatal("recovered evidence substituted for live L1 confirmation", err)
	}
	// Confirm B from independently supplied native proofs, without
	// installing those proofs back into the reclaimed store.
	anchor := s.image.Anchor()
	for _, name := range []string{"1.history.json", "2.history.json"} {
		proof, err := jsonfile.Read[l1source.History](filepath.Join(native, name))
		if err != nil {
			t.Fatal(err)
		}
		anchor, err = proof.Successor(s.image.SourceAuthority(), anchor)
		if err != nil {
			t.Fatal(err)
		}
		sourceFacts[anchor.Finality] = anchor
	}
	for h := uint64(6); h <= 7; h++ {
		before := n.Head()
		raw, err := n.Produce(ctx, &clock, v, seq, quote)
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Import(ctx, raw); err != nil || n.Head().H != h || n.Head().E != before.E+1 {
			t.Fatal("production after authenticated retirement", h, err)
		}
	}
	if err := n.CheckSigningHistory(v); err != nil {
		t.Fatal(err)
	}
}

// H4 retries H2's candidate on the same Published parent. An outstanding
// Sequencer Bid owns that proof even when the H2 settlement falls outside
// the local History window. The journal and rolling archive survive restart.
func checkSequencerHistoryLifecycle(t *testing.T, fixture string) {
	ctx := t.Context()
	s, batches := historyWitnessService(t, fixture, 3)
	native := mountNativeHistory(t, fixture, s)
	s.retention.HistoryWitness = 1
	raw, err := os.ReadFile(filepath.Join(native, "4.ssz"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil || r.Winner.Bid.SequencerIndex != 1 || r.Open.Parent != s.node.Head() || r.Open.PublicationPlan == s.node.SourceStatus().Published {
		t.Fatal("missing H4 UPDATE auction", err)
	}
	parent, root := s.node.PublishedL1Anchor()
	proof, err := jsonfile.Read[l1source.History](filepath.Join(native, "4.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	child, err := proof.Successor(s.image.SourceAuthority(), parent)
	if err != nil {
		t.Fatal(err)
	}
	facts := l1source.ArchivedFacts{}
	journal := t.TempDir()
	openBidder := func() {
		t.Helper()
		s.role, s.signerJournal, s.index = SequencerRole, journal, 1
		s.l1Archive = s.node.OpenL1Archive(0)
		s.signer, err = testkeys.Open(journal, auctionFixtureKey(t, 3).Private, facts)
		if err != nil {
			t.Fatal(err)
		}
		s.signer.SigningGuard = s.l1Archive.CheckActive
	}
	openBidder()
	validator, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = validator.Close() }()
	plan, err := s.node.PublicPlan(r.Open.PublicationPlan)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := validator.SignOpen(ctx, &r.Open, plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.node.ObserveSignedOpen(&protocol.SignedOpen{Open: r.Open, Signature: sig}); err != nil {
		t.Fatal(err)
	}
	pool, err := txpool.New(s.node.InstalledView, &s.index)
	if err != nil {
		t.Fatal(err)
	}
	var input protocol.CandidateInput
	if err := protocol.UnmarshalSSZ(&input, r.OriginalInput); err != nil {
		t.Fatal(err)
	}
	for _, tx := range input.Transactions {
		if _, err := pool.Submit(tx); err != nil {
			t.Fatal(err)
		}
	}
	clock := nativeSigningClock(r.Open.OpenTime)
	amount := r.Winner.Bid.Amount
	prices := consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{EmptyGwei: amount, FundedGwei: amount}}
	bid := func(source consensus.TransactionSource) (protocol.SignedBid, error) {
		return s.node.BuildPoolBid(ctx, &clock, s.signer, source, r.Open, sig, s.index, prices)
	}
	if _, err := bid(pool); err == nil || !strings.Contains(err.Error(), "unknown archived finalized fact") {
		t.Fatal("shared History replaced independent confirmation for Bid", err)
	}
	facts[child.Finality] = child
	signed, err := bid(pool)
	if err := errors.Join(err, pool.Close()); err != nil || !reflect.DeepEqual(signed, r.Winner) {
		t.Fatal("live UPDATE Bid", err)
	}
	if changed, err := s.maintainHistoryWitness(ctx, true); changed || err == nil || !strings.Contains(err.Error(), "active history candidate") {
		t.Fatal("unresolved Open and Bid did not block History release", err)
	}
	if ok, err := s.node.HasNativeSource(2); err != nil || !ok {
		t.Fatal("retired H2 during a shared active auction", err)
	}
	if err := errors.Join(s.host.Close(), s.node.Close(), s.signer.Close()); err != nil {
		t.Fatal(err)
	}
	retention := s.retention
	s = serviceAtDataDir(t, s.dataDir, filepath.Join(fixture, "source"), "")
	s.retention = retention
	openBidder()
	defer func() { _ = s.signer.Close() }()
	if err := s.l1Archive.ReconcilePins(3, s.l1SigningIntent); err != nil {
		t.Fatal(err)
	}
	if err := s.l1Archive.Prune(time.Now().Add(time.Hour), time.Second, 3, s.image.GenesisAnchorRoot()); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.l1Archive.HasWitness(root, r.Open.PublicationPlan); !ok || err != nil {
		t.Fatal("restart lost the pinned UPDATE", err)
	}
	if again, err := bid(nil); err != nil || !reflect.DeepEqual(again, signed) {
		t.Fatal("journal recovery did not resume the signed Bid", err)
	}
	if err := s.node.ReplayDirectory(ctx, native, 4, s.signer); err != nil {
		t.Fatal("native completion of the open auction", err)
	}
	if err := s.node.PublishSettlement(historyWitnessFacts(t, fixture, batches[:1])); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.maintainHistoryWitness(ctx, true); !changed || err != nil {
		t.Fatal("completed Bid still blocked History release", err)
	}
	if p, err := s.node.HistoryProgress(); err != nil || p.Through != 2 || p.Released != 1 || p.Retained != 1 || p.Preserved {
		t.Fatal("unexpected Sequencer History coverage", p, err)
	}
	if _, err := s.recoveredPublication(ctx, 1); !errors.Is(err, storage.ErrPublishedSourceMissing) {
		t.Fatal("Sequencer acquired a Validator's relay duty", err)
	}
	clock = nativeSigningClock(s.node.Head().Time + 1)
	raw, err = s.node.Produce(ctx, &clock, validator, s.signer, protocol.Quote{BidGwei: 30})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := protocol.DecodeRecord(raw)
	if err != nil || fresh.Validator != nil || fresh.Winner.Bid.SequencerIndex != s.index {
		t.Fatal("missing fresh Sequencer Bid after release", err)
	}
	if err := s.node.Import(ctx, raw); err != nil {
		t.Fatal(err)
	}
	if err := s.node.CheckSigningHistory(s.signer); err != nil || s.node.Head().H != 5 {
		t.Fatal("Sequencer could not reconcile its signed history after GC", err)
	}
	if ok, err := s.l1SigningIntent(4, r.Open.Attempt); err != nil || !ok {
		t.Fatal("History release erased the Bid journal", err)
	}
}

func TestHistoryAuditPreservesEvidence(t *testing.T) {
	ctx := t.Context()
	dir := os.Getenv("METIS_RETENTION_FIXTURE")
	if dir == "" {
		t.Skip("requires the archived two-range UPDATE settlement fixture")
	}
	ref, ranges := historyWitnessService(t, dir, 3)
	s := serviceAtGenesis(t, filepath.Join(dir, "source"), HistoryFull)
	s.role = ObserverRole
	s.retention = ref.retention
	s.retention.HistoryWitness = 1
	j, err := da.InstalledSignatureJournal(ctx, 1, 3, 1, s.image.Schedule, ref.node.Records())
	if err != nil {
		t.Fatal(err)
	}
	id := common.Hash{1}
	a := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: id, VerifyingKeyID: id, FormatID: id, PublicValues: j.Bytes(), Proof: []byte{9}}
	s.proofVerifier = historyFixtureVerifier{j}
	if err = s.node.InstallSignatureRange(ctx, s.proofVerifier, &a, func(h uint64) (node.EvidenceHeight, error) {
		b, e := ref.node.ExportBundle(h)
		if e != nil {
			return node.EvidenceHeight{}, e
		}
		r, e := ref.node.Records().InstalledNativeReplay(h)
		return node.EvidenceHeight{Record: r, Source: b.Source, Witness: b.Witness}, e
	}); err != nil {
		t.Fatal("signature install", err)
	}
	facts := historyWitnessFacts(t, dir, ranges[:1])
	if err = s.node.PublishSettlement(facts); err != nil {
		t.Fatal(err)
	}
	m := da.SettledManifests{ranges[0].Batches[0].Manifest}
	var manifests [2]atomic.Uint32
	var withheld atomic.Bool
	for i := range 2 {
		ar := serviceAtGenesis(t, filepath.Join(dir, "source"), HistoryArchive)
		if err := ar.bootstrap(ctx, filepath.Join(dir, "history"), 3); err != nil {
			t.Fatal(err)
		}
		if err = ar.node.PublishSettlement(facts); err != nil {
			t.Fatal(err)
		}
		if err = ar.node.InstallFinalizedRange(ctx, m, nil); err != nil {
			t.Fatal("prepare native archive", err)
		}
		srv := ar.host.ServeHistoryParts(func(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
			b, w, e := ar.node.ExportReplayPart(h, part)
			b.Record = nil
			if i == 1 && h == 2 {
				withheld.Store(true)
				b.Source = nil
			}
			return b, w, e
		})
		ar.host.ServeFinalizedManifests(func(id common.Hash) ([]byte, error) {
			manifests[i].Add(1)
			return ar.finalizedManifest(id)
		})
		srv.ServeSignatureEvidence(func(h uint64) (*protocol.ProofArtifact, error) { return ar.node.History().SignatureEvidence(h) }, func(h uint64) (protocol.HistoryEvidenceRange, protocol.HistoryEvidenceRange, error) {
			return ar.node.History().EvidenceCoverage(h)
		})
		srv.ServeReplayRecords(func() p2p.CanonicalReplaySource { return ar.node.History().Records() })
		if err = s.host.Connect(ctx, peer.AddrInfo{ID: ar.host.ID(), Addrs: ar.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
		s.archives = append(s.archives, ar.host.ID())
	}
	beforeSig, beforeFinal, err := s.node.History().EvidenceCoverage(1)
	if err != nil {
		t.Fatal(err)
	}
	changed, cause := s.maintainHistoryWitness(ctx, true)
	if !withheld.Load() || manifests[0].Load() != 1 || manifests[1].Load() != 1 {
		t.Fatalf("expected one certificate per Archive through the missing H2 witness, got %d and %d, err=%v", manifests[0].Load(), manifests[1].Load(), cause)
	}
	afterSig, afterFinal, err := s.node.History().EvidenceCoverage(1)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.node.HistoryProgress()
	if err != nil {
		t.Fatal(err)
	}
	native, err := s.node.HasNativeSource(2)
	if err != nil {
		t.Fatal(err)
	}
	if changed || cause == nil || p.Through != 0 || !native || beforeSig.End != 3 || beforeSig != afterSig || beforeFinal != afterFinal {
		t.Fatalf("maintenance: changed=%v err=%v history-through=%d H2-native=%v, H1 signature coverage end %d->%d finalized coverage end %d->%d", changed, cause, p.Through, native, beforeSig.End, afterSig.End, beforeFinal.End, afterFinal.End)
	}
	if err = s.node.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := pebble.New(filepath.Join(s.dataDir, "genesis", "cl"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, h := range []uint64{1, 2, 3} {
		sig, err := db.Has(storage.SignatureReplayKey(h))
		if err != nil {
			t.Fatal(err)
		}
		final, err := db.Has(storage.FinalizedReplayKey(h))
		if err != nil {
			t.Fatal(err)
		}
		if !sig || final {
			t.Errorf("after failed maintenance H%d signature-ref=%v finalized-ref=%v", h, sig, final)
		}
	}
}
