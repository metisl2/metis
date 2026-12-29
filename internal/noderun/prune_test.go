package noderun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"golang.org/x/sync/errgroup"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/txpool"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/telemetry"
	sample "github.com/metisl2/metis/internal/testcandidate"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

func TestArchiveFetchInterruption(t *testing.T) {
	t.Parallel()
	expired, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	for _, cause := range []error{network.ErrNoConn, os.ErrDeadlineExceeded} {
		err := fmt.Errorf("archive request: %w", cause)
		if got := archiveFetchError(t.Context(), "archive", err); !errors.Is(got, errArchiveUnavailable) || !errors.Is(got, cause) {
			t.Errorf("archive interruption %v lost its retry status or cause: %v", cause, got)
		}
		if got := archiveFetchError(expired, "archive", err); !errors.Is(got, context.DeadlineExceeded) || errors.Is(got, errArchiveUnavailable) {
			t.Errorf("caller deadline during %v reported as %v", cause, got)
		}
	}
}

func TestSignedArchiveMaterial(t *testing.T) {
	s := archivedServices(t, "normal")[0]
	bundle, err := s.node.ExportBundle(1)
	sample.Check(t, err)
	view := s.node.History()
	cur := view.GenesisArchiveCursor()
	sample.Begin("signed-archive")
	next, err := s.replaySignedArchiveHeight(t.Context(), view, cur.Head, cur, bundle, nil)
	sample.End()
	sample.Check(t, err)
	if next.Head != view.Head() || s.node.Halted() {
		t.Fatal("archive did not reproduce installed head")
	}
	clear(bundle.Record)
	sample.Save(t, "signed-archive", next.Head)
}

func TestCheckedArchivePrune(t *testing.T) {
	peersAtHeightOne := archivedServices(t, "normal", "normal", "normal")
	full := peersAtHeightOne[0]
	full.observer = true
	full.retention.Mode = HistoryFull
	first := peersAtHeightOne[1]
	second := peersAtHeightOne[2]

	for _, source := range []*service{first, second} {
		if err := full.host.Connect(t.Context(), peer.AddrInfo{ID: source.host.ID(), Addrs: source.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
	}
	// Prime the P2P cache before the pruning attempts.
	obj, err := full.history.Object(1)
	if err != nil {
		t.Fatal(err)
	}
	chunk, err := protocol.MarshalSSZ(&p2p.ChunkRequest{Height: 1, Content: obj.Manifest.Content})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	interrupted := make(chan struct{})
	mux.HandleFunc("POST /prune/{from}/{to}", func(w http.ResponseWriter, r *http.Request) {
		full.prune(w, r)
		if r.Header.Get("Prune-Test") == "interrupt" {
			close(interrupted)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	full.archives = []peer.ID{first.host.ID(), second.host.ID()}
	before, err := full.node.WitnessPruneProgress()
	if err != nil {
		t.Fatal(err)
	}
	post := func(ctx context.Context, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/prune/1/1", nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != want {
			body, _ := io.ReadAll(res.Body)
			t.Fatalf("status %d, want %d: %s", res.StatusCode, want, body)
		}
		if want != http.StatusOK {
			if progress, err := full.node.WitnessPruneProgress(); err != nil || progress != before {
				t.Fatalf("failed prune changed progress: %+v %v", progress, err)
			}
		}
	}
	// A valid manifest and record cannot replace a missing witness.
	b, err := second.node.ExportBundle(1)
	if err != nil {
		t.Fatal(err)
	}
	b.Witness = nil
	second.host.ServeHistory(func(uint64) (storage.ReplayBundle, error) { return b, nil })
	post(t.Context(), http.StatusConflict)
	if _, err := full.node.ExportBundle(1); err != nil {
		t.Fatal("missing witness removed local copy", err)
	}
	withSource, err := second.node.ExportBundle(1)
	if err != nil || len(withSource.Source) != 0 {
		t.Fatal("fixture requires an inherited source at H1", err)
	}
	withSource.Source = []byte("invalid source")
	second.host.ServeHistory(func(uint64) (storage.ReplayBundle, error) { return withSource, nil })
	post(t.Context(), http.StatusConflict)
	if _, err := full.node.ExportBundle(1); err != nil {
		t.Fatal("unreplayable bundle removed local copy", err)
	}
	second.host.Handle(p2p.Chunk, second.history.Chunk)
	entered, resume := make(chan struct{}), make(chan struct{})
	second.host.Handle(p2p.History, func(id peer.ID, raw []byte) ([]byte, error) {
		close(entered)
		<-resume
		return second.history.Manifest(id, raw)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/prune/1/1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Prune-Test", "interrupt")
	requestDone := make(chan error, 1)
	go func() {
		res, err := server.Client().Do(req)
		if res != nil {
			_ = res.Body.Close()
		}
		requestDone <- err
	}()
	select {
	case <-entered:
	case err := <-requestDone:
		t.Fatalf("prune ended before second archive: %v", err)
	}
	post(t.Context(), http.StatusConflict)
	cancel()
	close(resume)
	<-interrupted
	if err := <-requestDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled prune: %v", err)
	}
	if _, err := full.node.ExportBundle(1); err != nil {
		t.Fatal("interrupted verification removed local copy", err)
	}
	second.host.Handle(p2p.History, second.history.Manifest)
	if _, err := full.pruneWitnesses(ctx, 1, 1); !errors.Is(err, context.Canceled) || errors.Is(err, errArchiveUnavailable) {
		t.Fatalf("caller cancellation reported as archive failure: %v", err)
	}
	// A chunk that fails manifest verification is a conflict, even when
	// a reset at the same point would be retryable.
	second.host.Handle(p2p.Chunk, func(peer.ID, []byte) ([]byte, error) { return []byte{0}, nil })
	post(t.Context(), http.StatusConflict)

	// Interrupt the second Archive after its manifest, with the first
	// Archive's replay already complete. Neither cursor may be committed.
	var servedFirst, interruptedAfterFirst atomic.Bool
	first.host.Handle(p2p.Chunk, func(id peer.ID, raw []byte) ([]byte, error) {
		data, err := first.history.Chunk(id, raw)
		servedFirst.Store(err == nil)
		return data, err
	})
	second.host.Handle(p2p.Chunk, func(peer.ID, []byte) ([]byte, error) {
		interruptedAfterFirst.Store(servedFirst.Load())
		return nil, errors.New("interrupt archive chunk")
	})
	post(t.Context(), http.StatusServiceUnavailable)
	if !interruptedAfterFirst.Load() {
		t.Fatal("did not interrupt the second Archive after the first served H1")
	}
	if _, err := full.node.ExportBundle(1); err != nil {
		t.Fatal("interrupted transfer removed local witness", err)
	}
	first.host.Handle(p2p.Chunk, first.history.Chunk)
	second.host.Handle(p2p.Chunk, second.history.Chunk)
	post(t.Context(), http.StatusOK)
	progress, err := full.node.WitnessPruneProgress()
	if err != nil || progress.Through != 1 {
		t.Fatalf("retry did not prune H1: %+v %v", progress, err)
	}
	for i, archive := range progress.Archives {
		if archive.Peer != full.archives[i] || archive.Cursor.Head != full.node.Head() {
			t.Fatalf("retry did not verify H1 on Archive %d: %+v", i, archive)
		}
	}
	if has, err := full.node.Records().HasWitness(1); err != nil || has {
		t.Fatal("verified witness still present after retry", err)
	}
	if _, err := full.history.Chunk("", chunk); err == nil {
		t.Fatal("served cached pruned witness")
	}
	parent, err := full.node.Records().BlockIDAt(0)
	if err != nil {
		t.Fatal(err)
	}
	q, err := protocol.MarshalSSZ(&p2p.HeaderRangeRequest{Start: 1, Limit: 1, Parent: parent})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := full.headerExchange().ServeRange("", q)
	if err != nil {
		t.Fatal(err)
	}
	var page p2p.HeaderPage
	if err = p2p.Decode(raw, &page); err != nil || len(page.Headers) != 1 {
		t.Fatal("wrong retained headers", err)
	}
	history := unpackHistory(t, "normal")
	for _, node := range []*service{full, first, second} {
		if err := node.bootstrap(t.Context(), history, 3); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []struct{ height, through uint64 }{{3, 1}, {2, 3}} {
		if want.height == 2 {
			second.host.Handle(p2p.History, func(peer.ID, []byte) ([]byte, error) {
				return nil, errors.New("archived witness no longer available")
			})
			full.retention.Witness = 1
			full.autoPruneWitnesses(t.Context())
			if has, err := full.node.Records().HasWitness(want.height); err != nil || !has || full.historyStatus.WitnessWaiting == "" {
				t.Fatal("saved cursor bypassed the current batch's Archive availability check", err)
			}
			second.host.Handle(p2p.History, second.history.Manifest)
		}
		if _, err := full.pruneWitnesses(t.Context(), want.height, want.height); err != nil {
			t.Fatal(err)
		}
		progress, err := full.node.WitnessPruneProgress()
		if err != nil || progress.Through != want.through {
			t.Fatalf("pruning H%d reported prefix H%d, want H%d: %v", want.height, progress.Through, want.through, err)
		}
	}
}

func TestArchivePruneSignedConflict(t *testing.T) {
	peersAtHeightOne := archivedServices(t, "normal", "normal", "consensus")
	fork := peersAtHeightOne[2]
	// The signature must reach the live Full even if the archive withholds its witness.
	b, err := fork.node.ExportBundle(1)
	if err != nil {
		t.Fatal(err)
	}
	b.Witness = nil
	fork.host.ServeHistory(func(uint64) (storage.ReplayBundle, error) { return b, nil })
	for i, name := range []string{"witness pruning", "state rotation"} {
		t.Run(name, func(t *testing.T) {
			full := peersAtHeightOne[i]
			full.observer = true
			full.retention.Mode = HistoryFull
			if err := full.host.Connect(t.Context(), peer.AddrInfo{ID: fork.host.ID(), Addrs: fork.host.Addrs()}); err != nil {
				t.Fatal(err)
			}
			before := full.node.Head()
			var err error
			if name == "state rotation" {
				_, err = full.recoverArchiveRange(t.Context(), fork.host.ID(), chainsnapshot.Trust{}, false, before)
			} else {
				_, err = full.replayArchive(t.Context(), fork.host.ID(), full.node.GenesisArchiveCursor(), before.H, nil)
			}
			if !errors.Is(err, consensus.ErrSafetyHalt) || !full.node.Halted() || full.node.Head() != before {
				t.Fatal("signed conflict failed to halt Full at its installed head", err)
			}
			if _, err := full.node.ExportBundle(1); err != nil || len(full.node.RouteAuthority().Sequencers) != 0 {
				t.Fatal("lost witness or retained signing authority", err)
			}
		})
	}
}

func TestHistoryPageAfterWitnessPrune(t *testing.T) {
	v, err := jsonfile.Read[struct {
		HistoryPage struct {
			Start, Count     uint64
			Pruned           [2]uint64
			FirstSSZ         hexutil.Bytes
			HeadersOffsetSSZ hexutil.Bytes
		}
	}](testVectors + "/public-wire.json")
	if err != nil {
		t.Fatal(err)
	}
	vector := v.HistoryPage
	s := archivedServices(t, "normal")[0]
	if err = s.bootstrap(t.Context(), unpackHistory(t, "normal"), vector.Count); err != nil {
		t.Fatal(err)
	}
	if err = s.node.PruneWitnesses(vector.Pruned[0], vector.Pruned[1]); err != nil {
		t.Fatal(err)
	}
	parent, err := s.node.Records().BlockIDAt(vector.Start - 1)
	if err != nil {
		t.Fatal(err)
	}
	in, err := protocol.MarshalSSZ(&p2p.HeaderRangeRequest{Start: vector.Start, Limit: vector.Count, Parent: parent})
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.headerExchange().ServeRange("", in)
	if err != nil {
		t.Fatal(err)
	}
	var page p2p.HeaderPage
	if err = p2p.Decode(out, &page); err != nil || uint64(len(page.Headers)) != vector.Count || !bytes.HasPrefix(out, vector.FirstSSZ) ||
		len(out) < 164 || !bytes.Equal(out[160:164], vector.HeadersOffsetSSZ) {
		t.Fatal("range differs from wire vector", err)
	}
}

func TestGatewayFullWitnessPrune(t *testing.T) {
	peers := archivedServices(t, "normal", "normal", "normal")
	gateway, first, second := peers[0], peers[1], peers[2]
	gateway.retention = historySettings{Mode: HistoryFull, Witness: 1}
	gateway.archives = []peer.ID{first.host.ID(), gateway.host.ID()}
	if err := validateArchiveSources(gateway.archives, gateway.host.ID()); err == nil {
		t.Fatal("Gateway accepted its own archive identity")
	}
	gateway.archives[1] = second.host.ID()
	connect := func(t *testing.T, from, to *service) peer.AddrInfo {
		t.Helper()
		addr := peer.AddrInfo{ID: to.host.ID(), Addrs: to.host.Addrs()}
		if err := from.host.Connect(t.Context(), addr); err != nil {
			t.Fatal(err)
		}
		return addr
	}
	connect(t, gateway, first)
	if _, err := gateway.pruneWitnesses(t.Context(), 1, 1); !errors.Is(err, errArchiveUnavailable) {
		t.Fatalf("pruned without the disconnected Archive: %v", err)
	}
	if _, err := gateway.node.ExportBundle(1); err != nil {
		t.Fatal("Gateway lost local Witness", err)
	}
	connect(t, gateway, second)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /prune/{from}/{to}", gateway.prune)
	server := httptest.NewServer(mux)
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/prune/1/1", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("Gateway prune status %d", res.StatusCode)
	}
	if has, err := gateway.node.Records().HasWitness(1); err != nil || has {
		t.Fatalf("Witness after Gateway pruning = %t, error %v", has, err)
	}
	client := serviceAtGenesis(t, testGenesis, "")
	addr := connect(t, client, gateway)
	if err := client.synchronize(t.Context(), addr, false); err != nil || client.commonHead() != gateway.commonHead() {
		t.Fatalf("core pull after Gateway pruning: %v", err)
	}
}

func TestSigningNodeWitnessEviction(t *testing.T) {
	fixture := unpackHistory(t, "source")
	s := serviceAtGenesis(t, fixture, "")
	s.retention = historySettings{Mode: HistoryFull, Witness: 1}
	s.mu.Lock()
	s.refreshHistoryRanges()
	s.mu.Unlock()
	if err := s.bootstrap(t.Context(), fixture, 2); err != nil {
		t.Fatal(err)
	}
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	s.signer, err = testkeys.Open(t.TempDir(), key, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.signer.Close() }()
	before := s.node.Head()
	expected, err := s.node.ExportSignedReplay(1)
	if err != nil || len(expected.Source) == 0 {
		t.Fatalf("fixture must carry a signed L1 publication: %v", err)
	}

	h1, err := s.node.Records().InstalledHeadAt(1)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		view, release, err := s.openRPCState(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := s.pruneWitnesses(ctx, 1, 1)
			done <- err
		}()
		synctest.Wait()
		if s.stateGeneration.TryAcquire(1) {
			s.stateGeneration.Release(1)
			t.Fatal("Witness eviction did not queue behind the RPC reader")
		}
		if !s.mu.TryLock() {
			t.Fatal("Witness eviction held the coordinator while waiting for RPC")
		}
		s.mu.Unlock()
		if got, _, err := view.LedgerStateAt(t.Context(), 1); err != nil || got != h1 {
			t.Fatal("queued eviction interrupted historical RPC", got, err)
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatal("canceled Witness writer", err)
			}
		default:
			t.Fatal("canceled Witness writer still waiting for RPC")
		}
		if has, err := s.node.Records().HasWitness(1); err != nil || !has {
			t.Fatal("canceled eviction lost the Witness", err)
		}
	})

	s.autoPruneWitnesses(t.Context())
	if s.historyStatus.WitnessWaiting != "" {
		t.Fatal(s.historyStatus.WitnessWaiting)
	}
	if status := readLocalStatus(t, s); status.RangesAtH != before.H || status.Ranges.WitnessPrunedThrough != 1 {
		t.Errorf("H%d prune reported H%d ranges through %d", before.H, status.RangesAtH, status.Ranges.WitnessPrunedThrough)
	}
	if err := s.node.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := s.mu.Open(t.Context(), s.dataDir, s.image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if got := reopened.Head(); got != before {
		t.Fatalf("restart Head = %+v, want %+v", got, before)
	}
	if through, err := reopened.History().WitnessPrunedThrough(); err != nil || through != 1 {
		t.Fatalf("restart prune progress = %d, error %v", through, err)
	}
	for _, h := range []uint64{1, 2} {
		if has, err := reopened.Records().HasWitness(h); err != nil || has != (h == 2) {
			t.Fatalf("witness availability at H%d = %t, error %v", h, has, err)
		}
	}
	got, err := reopened.ExportSignedReplay(1)
	if err != nil || !bytes.Equal(got.Record, expected.Record) || !bytes.Equal(got.Source, expected.Source) {
		t.Fatalf("lost the signed replay inputs at H1: %v", err)
	}
	if err := reopened.CheckSigningHistory(s.signer); err != nil {
		t.Fatalf("signer history after Witness eviction: %v", err)
	}
	s.node = reopened
	if err := s.bootstrap(t.Context(), fixture, 3); err != nil {
		t.Fatal(err)
	}
	s.autoPruneWitnesses(t.Context())
	if through, err := reopened.History().WitnessPrunedThrough(); err != nil || through != 2 {
		t.Fatalf("continued prune progress = %d, error %v", through, err)
	}
}

func TestAutomaticWitnessPruneResumesEachArchive(t *testing.T) {
	peersAtHeightOne := archivedServices(t, "normal", "normal", "normal", "normal")
	full := peersAtHeightOne[0]
	full.observer = true
	full.retention.Mode = HistoryFull
	full.retention.Witness = 1
	full.historyWake = make(chan struct{}, 1)
	first := peersAtHeightOne[1]
	second := peersAtHeightOne[2]
	third := peersAtHeightOne[3]
	history := unpackHistory(t, "normal")
	for _, node := range []*service{full, first, second, third} {
		if err := node.bootstrap(t.Context(), history, 3); err != nil {
			t.Fatal(err)
		}
	}
	for _, source := range []*service{first, second, third} {
		if err := full.host.Connect(t.Context(), peer.AddrInfo{ID: source.host.ID(), Addrs: source.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
	}

	full.archives = []peer.ID{first.host.ID(), second.host.ID()}
	full.retention.Witness = 2
	full.autoPruneWitnesses(t.Context())
	progress, err := full.node.WitnessPruneProgress()
	if err != nil || progress.Through != 1 || progress.Archives[0].Cursor.Head.H != 1 || progress.Archives[1].Cursor.Head.H != 1 {
		t.Fatalf("first independently committed range: %+v %v", progress, err)
	}
	// The first source's old prefix is no longer served. The next round
	// succeeds only if the first source resumes at H2. The replacement
	// must separately verify H1 before it can cover H2.
	if err := first.history.Prune(1, 1, func() error { return first.node.PruneWitnesses(1, 1) }); err != nil {
		t.Fatal(err)
	}
	if err := third.history.Prune(1, 1, func() error { return third.node.PruneWitnesses(1, 1) }); err != nil {
		t.Fatal(err)
	}
	full.archives[1] = third.host.ID()
	full.retention.Witness = 1
	full.autoPruneWitnesses(t.Context())
	unchanged, err := full.node.WitnessPruneProgress()
	if err != nil || unchanged.Through != 1 || unchanged.Archives[1].Peer != second.host.ID() {
		t.Fatal("missing replacement prefix advanced committed progress", err)
	}
	full.archives[1] = second.host.ID()
	full.autoPruneWitnesses(t.Context())
	progress, err = full.node.WitnessPruneProgress()
	if err != nil || progress.Through != 2 || progress.Archives[0].Cursor.Head.H != 2 || progress.Archives[1].Cursor.Head.H != 2 {
		t.Fatalf("incremental committed range: %+v %v", progress, err)
	}
	for height := uint64(1); height <= 3; height++ {
		has, err := full.node.Records().HasWitness(height)
		if err != nil || has != (height == 3) {
			t.Fatalf("H%d Witness availability %v: %v", height, has, err)
		}
		if _, err := full.node.Records().SignedHeaderAt(height); err != nil {
			t.Fatal("lost signed history", err)
		}
	}
}

func TestCancelStateGenerationWait(t *testing.T) {
	full := serviceAtGenesis(t, testGenesis, HistoryFull)
	synctest.Test(t, func(t *testing.T) {
		if err := full.stateGeneration.Acquire(t.Context(), stateWriterWeight); err != nil {
			t.Fatal(err)
		}
		releaseWriter := sync.OnceFunc(func() { full.stateGeneration.Release(stateWriterWeight) })
		defer releaseWriter()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, release, err := full.openRPCState(ctx)
			if err == nil {
				release()
			}
			done <- err
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatal("state reader did not observe cancellation", err)
			}
		default:
			t.Fatal("state reader still waiting for writer after cancellation")
		}
		releaseWriter()
		if err := full.replaceState(t.Context(), "rotation", func(chainWriter) error { return nil }); err != nil {
			t.Fatal("writer could not reenter after reader cancellation", err)
		}
	})
}

func TestStateGenerationQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &service{liveChain: &liveChain{stateGeneration: newStateGeneration()}}
		unpin, err := s.pin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		unpin = sync.OnceFunc(unpin)
		defer unpin()
		var calls int
		write := func(chainWriter) error { calls++; return nil }
		queue := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() { done <- s.replaceState(ctx, "rotation", write) }()
			synctest.Wait()
			if s.stateGeneration.TryAcquire(1) {
				s.stateGeneration.Release(1)
				t.Fatal("writer not queued behind the pinned reader")
			}
			if calls != 0 || !s.mu.TryLock() {
				t.Fatal("writer entered the coordinator before draining readers")
			}
			s.mu.Unlock()
			return done
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancelled := queue(ctx)
		cancel()
		if err := <-cancelled; !errors.Is(err, context.Canceled) || calls != 0 {
			t.Fatalf("cancelled writer ran %d times: %v", calls, err)
		}
		if !s.stateGeneration.TryAcquire(1) {
			t.Fatal("cancelled writer still excludes readers")
		}
		s.stateGeneration.Release(1)

		done := queue(t.Context())
		late := make(chan int, 1)
		go func() {
			release, err := s.pin(t.Context())
			if err != nil {
				late <- -1
				return
			}
			late <- calls
			release()
		}()
		synctest.Wait()
		if len(late) != 0 {
			t.Fatal("late reader overtook a queued writer")
		}
		unpin()
		if err := <-done; err != nil || <-late != 1 || calls != 1 {
			t.Fatalf("expected exactly one switch before the late reader: %v", err)
		}
	})
}

// Pause the first historical IPC request after the actual H1 replay and
// before the RPC handler can release the retiring generation.
type rotationReader struct {
	metisrpc.InstalledView
	afterReplay func()
}

func (r rotationReader) LedgerStateAt(ctx context.Context, h uint64) (protocol.Head, state.BidState, error) {
	head, ledger, err := r.InstalledView.LedgerStateAt(ctx, h)
	if h == 1 && err == nil {
		r.afterReplay()
	}
	return head, ledger, err
}

func TestFinalizedAutomaticStateRotation(t *testing.T) {
	run := os.Getenv("METIS_SNAPSHOT_RUN")
	if run == "" {
		t.Skip("requires settlement snapshot archive")
	}

	work := filepath.Dir(run)
	source := filepath.Join(work, "source")
	fullDir := t.TempDir()
	full := serviceAtDataDir(t, fullDir, source, HistoryFull)
	archives := []*service{
		serviceAtGenesis(t, source, HistoryArchive),
		serviceAtGenesis(t, source, HistoryArchive),
	}
	for _, s := range append(archives, full) {
		if err := s.bootstrap(t.Context(), filepath.Join(work, "history"), 5); err != nil {
			t.Fatal(err)
		}
		s.handlers(t.Context(), true)
	}
	for _, archive := range archives {
		if err := full.host.Connect(t.Context(), peer.AddrInfo{ID: archive.host.ID(), Addrs: archive.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
		full.archives = append(full.archives, archive.host.ID())
	}
	full.retention = historySettings{Witness: 1, CLState: 1, State: 1,
		SettlementRoute: filepath.Join(work, "route.json"), FinalityEvidence: filepath.Join(work, "accepted-finality")}
	head := full.node.Head()
	if err := full.maintainState(t.Context()); err == nil || full.node.StateAnchor().H != 0 {
		t.Fatal("state rotation proceeded without Accepted-finalized", err)
	}
	trust, err := jsonfile.Read[chainsnapshot.Trust](filepath.Join(run, "trust.json"))
	if err != nil {
		t.Fatal(err)
	}
	selected, err := full.node.Records().InstalledHeadAt(2)
	if err != nil {
		t.Fatal(err)
	}
	outbox, err := full.node.InstalledOutbox(selected)
	if err != nil {
		t.Fatal(err)
	}
	initial := protocol.SettlementFacts{Network: trust.Route.Network, Instance: trust.Route.Instance,
		Genesis: full.node.Records().GenesisHead().BlockID, Finalized: new(selected.BlockAnchor()), FinalizedID: trust.AcceptedID,
		FinalizedRecords: []protocol.FinalizedRange{{Head: selected.BlockAnchor(), ID: trust.AcceptedID, RegisteredID: trust.RegisteredID, HistoryVersion: trust.HistoryVersion, Outbox: &outbox}}}
	if err := full.node.PublishSettlement(initial); err != nil {
		t.Fatal(err)
	}
	if err := full.maintainState(t.Context()); !errors.Is(err, errArchiveUnavailable) || full.node.StateAnchor().H != 0 {
		t.Fatal("state rotation did not wait for Archive snapshots", err)
	}
	for _, archive := range archives {
		if err := archive.node.PublishSettlement(initial); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("LaterSnapshotWithMissingEarlierEvidence", func(t *testing.T) {
		archive := archives[0]
		tail, err := jsonfile.Read[struct {
			AcceptedID common.Hash `json:"acceptedID"`
		}](filepath.Join(work, "next.accepted.json"))
		if err != nil {
			t.Fatal(err)
		}
		tailOutbox, err := full.node.InstalledOutbox(head)
		if err != nil {
			t.Fatal(err)
		}
		view := initial
		view.Finalized, view.FinalizedID = new(head.BlockAnchor()), tail.AcceptedID
		view.FinalizedRecords = append(view.FinalizedRecords,
			protocol.FinalizedRange{Head: head.BlockAnchor(), ID: tail.AcceptedID, RegisteredID: trust.RegisteredID, HistoryVersion: trust.HistoryVersion, Outbox: &tailOutbox})
		if err := archive.node.PublishSettlement(view); err != nil {
			t.Fatal(err)
		}
		archive.retention.SettlementRoute = full.retention.SettlementRoute
		archive.retention.FinalityEvidence = t.TempDir()
		for _, name := range []string{
			trust.RegisteredID.Hex() + ".registration.json",
			trust.RegisteredID.Hex() + ".registry.json",
			tail.AcceptedID.Hex() + "." + trust.RegisteredID.Hex() + ".evidence.json",
		} {
			raw, err := os.ReadFile(filepath.Join(full.retention.FinalityEvidence, name))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(archive.retention.FinalityEvidence, name), raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := archive.maintainRecoverySnapshots(t.Context()); !errors.Is(err, errMaintenanceWaiting) {
			t.Fatalf("expected the missing H2 proof to remain pending: %v", err)
		}
		if _, err := os.Stat(archive.recoverySnapshotPath(tail.AcceptedID, trust.RegisteredID)); err != nil {
			t.Fatalf("missing H2 proof blocked an independently verified H5 snapshot: %v", err)
		}
	})
	for _, archive := range archives {
		archive.retention.SettlementRoute = full.retention.SettlementRoute
		archive.retention.FinalityEvidence = full.retention.FinalityEvidence
		if err := archive.maintainRecoverySnapshots(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("recheck prepared target after head advances", func(t *testing.T) {
		ctx := t.Context()
		s := serviceAtGenesis(t, source, HistoryFull)
		history := filepath.Join(work, "history")
		if err := s.bootstrap(ctx, history, head.H-1); err != nil {
			t.Fatal(err)
		}
		if err := s.node.PublishSettlement(initial); err != nil {
			t.Fatal(err)
		}
		view := s.node.History()
		target := view.Head()
		if err := full.verifyRotationArchives(ctx, view, trust, selected, target); err != nil {
			t.Fatal(err)
		}
		base, err := jsonfile.Read[chainsnapshot.Base](filepath.Join(run, "snapshot.json"))
		if err != nil {
			t.Fatal(err)
		}
		job, err := view.PrepareStateRotation(ctx, trust, base.Registration, base.Evidence)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := job.Close(); err != nil {
				t.Error(err)
			}
		}()
		if err := s.bootstrap(ctx, history, head.H); err != nil {
			t.Fatal(err)
		}
		wrong := target
		wrong.BlockID[0] ^= 1
		if err := s.publishStateRotation(ctx, job, wrong); err == nil || !strings.Contains(err.Error(), "installed recovery target changed") ||
			s.node.History().Head() != head || s.node.StateAnchor().H != 0 {
			t.Fatal("accepted a different recovery target at the same height", err)
		}
		if err := s.publishStateRotation(ctx, job, target); err != nil || s.node.History().Head() != head || s.node.StateAnchor() != selected {
			t.Fatal("failed to replay the extension over the prepared target", err)
		}
		status := readLocalStatus(t, s)
		if status.Head != head || status.RangesAtH != head.H || status.Ranges.CLStateFrom != selected.H ||
			status.Ranges.ELStateFrom != selected.E || status.Ranges.FirstRecord != 1 ||
			status.SettlementCheck == nil || status.SettlementCheck.LastH != selected.H || status.SettlementCheck.Error != "" {
			t.Fatalf("status after rotation: %+v, check %+v", status.Ranges, status.SettlementCheck)
		}
	})
	t.Run("Gateway", func(t *testing.T) {
		gateway := serviceAtGenesis(t, source, "")
		gateway.retention = full.retention
		gateway.retention.Mode = HistoryFull
		gateway.archives = full.archives
		gateway.handlers(t.Context(), true)
		if err := gateway.bootstrap(t.Context(), filepath.Join(work, "history"), head.H); err != nil {
			t.Fatal(err)
		}
		if err := gateway.node.PublishSettlement(initial); err != nil {
			t.Fatal(err)
		}
		if err := gateway.maintainState(t.Context()); !errors.Is(err, errArchiveUnavailable) || gateway.node.StateAnchor().H != 0 {
			t.Fatalf("Gateway reclaimed state without reachable Archives: %v", err)
		}
		for _, archive := range archives {
			info := peer.AddrInfo{ID: archive.host.ID(), Addrs: archive.host.Addrs()}
			if err := gateway.host.Connect(t.Context(), info); err != nil {
				t.Fatal(err)
			}
		}
		auth := gateway.node.RouteAuthority()
		if _, err := gateway.pruneWitnesses(t.Context(), 1, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := gateway.pruneWitnesses(t.Context(), 3, 3); err != nil {
			t.Fatal(err)
		}
		raw, err := gateway.node.Records().InstalledRecord(1)
		if err != nil {
			t.Fatal(err)
		}
		record, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		selection, err := record.Selection.SelectionID()
		if err != nil {
			t.Fatal(err)
		}
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{1}, 32))
		if err != nil {
			t.Fatal(err)
		}
		signer, err := testkeys.Open(t.TempDir(), key, l1source.ArchivedFacts{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = signer.Close() }()
		peerID := []byte(gateway.host.ID())
		route, err := consensus.SignPeerRecord(t.Context(), signer, auth.Instance, protocol.ValidatorRoute(), peerID, head.Time)
		if err != nil {
			t.Fatal(err)
		}
		req := protocol.RecoveryRequest{Height: 1, Auction: record.Selection.AuctionID, Selection: selection, Route: route}
		if got, err := gateway.node.RecoveryRecord(req, peerID, head.Time); err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("historical Validator recovery before rotation: %v", err)
		}
		if err := gateway.maintainState(t.Context()); err != nil || gateway.node.StateAnchor() != selected || gateway.node.Head() != head {
			t.Fatalf("Gateway failed to rotate state at unchanged Common Head: %v", err)
		}
		if _, err := gateway.pruneWitnesses(t.Context(), 2, 2); err != nil {
			t.Fatalf("rechecking the Witness gap below the rotated anchor: %v", err)
		}
		progress, err := gateway.node.History().WitnessPruneProgress()
		if err != nil || progress.Through != 3 {
			t.Fatalf("Witness eviction did not close the gap: %+v, %v", progress, err)
		}
		if err := gateway.node.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := node.OpenNode(gateway.dataDir, gateway.image)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reopened.Close() }()
		if reopened.StateAnchor() != selected || reopened.Head() != head ||
			reopened.RouteAuthority().Validator != auth.Validator || !maps.Equal(reopened.RouteAuthority().Sequencers, auth.Sequencers) {
			t.Fatal("Gateway restart lost its state anchor, Common Head or role authority")
		}
		if _, err := reopened.ExportSignedReplay(1); err != nil {
			t.Fatalf("missing signed replay preceding the state anchor: %v", err)
		}
		if got, err := reopened.RecoveryRecord(req, peerID, head.Time); err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("historical Validator recovery after rotation and restart: %v", err)
		}
		if _, err := reopened.RecoveryRecord(req, []byte("different-peer"), head.Time); err == nil {
			t.Fatal("historical decision returned to a peer outside the signed route")
		}
		req.Selection[0] ^= 1
		if _, err := reopened.RecoveryRecord(req, peerID, head.Time); err == nil {
			t.Fatal("historical route authorized another selection")
		}
	})
	t.Run("ImportedSnapshotWithoutEarlierSidecars", func(t *testing.T) {
		archive := archives[0]
		dir := t.TempDir()
		snap, err := jsonfile.Read[chainsnapshot.Snapshot](archive.recoverySnapshotPath(trust.AcceptedID, trust.RegisteredID))
		if err != nil {
			t.Fatal(err)
		}
		if err := node.InstallSnapshot(dir, archive.image, &snap, trust); err != nil {
			t.Fatal(err)
		}
		if err := node.WithOfflineRecords(dir, archive.image, func(r node.OfflineRecords) error {
			got, err := r.InstalledHeadAt(selected.H)
			if err != nil || got != selected {
				t.Fatalf("offline snapshot parent %+v, want %+v: %v", got, selected, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		recovery := serviceAtDataDir(t, dir, source, HistoryFull)
		for _, want := range []protocol.Head{recovery.node.Records().GenesisHead(), selected} {
			req := httptest.NewRequestWithContext(t.Context(), "GET", "/committed/"+fmt.Sprint(want.H)+"?form=header", nil)
			req.SetPathValue("height", fmt.Sprint(want.H))
			resp := httptest.NewRecorder()
			recovery.committed(resp, req)
			var row struct {
				Head         protocol.Head
				ResultHeader *protocol.ResultHeader
			}
			if err := json.Unmarshal(resp.Body.Bytes(), &row); err != nil || row.Head != want || want.H != 0 && (row.ResultHeader == nil || *row.ResultHeader != snap.Header) {
				t.Fatalf("committed H%d: %s", want.H, resp.Body)
			}
		}
		if err := recovery.bootstrap(t.Context(), filepath.Join(work, "history"), 3); err != nil {
			t.Fatal(err)
		}
		if err := recovery.host.Connect(t.Context(), peer.AddrInfo{ID: archive.host.ID(), Addrs: archive.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
		archive.host.ServeHistory(func(h uint64) (storage.ReplayBundle, error) {
			bundle, err := archive.node.ExportBundle(h)
			if h <= selected.H {
				bundle.Record = nil
			}
			return bundle, err
		})
		t.Cleanup(func() { archive.serveArchiveHistory() })
		cur, err := recovery.replayArchive(t.Context(), archive.host.ID(), recovery.node.GenesisArchiveCursor(), 3, nil)
		if err != nil || cur.Head != recovery.node.Head() {
			t.Fatal("peer snapshot and suffix failed to recover installed history", cur.Head, err)
		}
	})
	snapPath := archives[1].recoverySnapshotPath(trust.AcceptedID, trust.RegisteredID)
	original, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(snapPath); err != nil {
		t.Fatal(err)
	}
	if err := full.maintainState(t.Context()); !errors.Is(err, errArchiveUnavailable) || full.node.StateAnchor().H != 0 || full.node.History().Head() != head {
		t.Fatal("state rotation did not wait for the second Archive snapshot", err)
	}
	if err := os.WriteFile(snapPath, []byte("corrupt snapshot"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := full.maintainState(t.Context()); err == nil || errors.Is(err, errArchiveUnavailable) || full.node.StateAnchor().H != 0 {
		t.Fatal("state rotation did not reject a corrupt remote snapshot", err)
	}
	if err := os.WriteFile(snapPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	full.autoPruneWitnesses(t.Context())
	if full.historyStatus.WitnessWaiting != "" {
		t.Fatal(full.historyStatus.WitnessWaiting)
	}
	archives[1].host.ServeHistory(func(height uint64) (storage.ReplayBundle, error) {
		bundle, err := archives[1].node.ExportBundle(height)
		if height == selected.H {
			bundle.Witness = []byte{0xc0} // An empty RLP list in place of the Witness.
		}
		return bundle, err
	})
	if err := full.maintainState(t.Context()); err == nil || errors.Is(err, errArchiveUnavailable) ||
		!strings.Contains(err.Error(), "replay height 2: rlp: too few elements") ||
		full.node.StateAnchor().H != 0 {
		t.Fatalf("expected Witness decoding at the unchanged rotation boundary: %v", err)
	}
	// H3 and H4 carry the same A -> B obligation. A proof cached while
	// replaying H3 cannot establish that this Archive still serves H4.
	var withheld atomic.Bool
	archives[1].host.ServeHistory(func(height uint64) (storage.ReplayBundle, error) {
		bundle, err := archives[1].node.ExportBundle(height)
		if height == 4 && len(bundle.Source) != 0 {
			withheld.Store(true)
			bundle.Source = nil
		}
		return bundle, err
	})
	if err := full.maintainState(t.Context()); err == nil || !withheld.Load() ||
		full.node.StateAnchor().H != 0 || full.node.Head() != head {
		t.Fatalf("expected a gap for the repeated H4 UPDATE: %v", err)
	}
	archives[1].host.Handle(p2p.History, archives[1].history.Manifest)
	archives[1].host.Handle(p2p.WitnessPage, archives[1].history.WitnessPage)
	archives[1].host.Handle(p2p.Chunk, archives[1].history.Chunk)
	checkRotationRPC(t, full, archives[0], head, initial)
	if err := full.host.Close(); err != nil {
		t.Fatal(err)
	}
	if err := full.node.Close(); err != nil {
		t.Fatal(err)
	}
	for _, archive := range archives {
		recovery := serviceAtGenesis(t, source, HistoryFull)
		if err := recovery.host.Connect(t.Context(), peer.AddrInfo{ID: archive.host.ID(), Addrs: archive.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
		if _, err := recovery.recoverArchiveRange(t.Context(), archive.host.ID(), trust, true, head); err != nil {
			t.Fatalf("single-Archive recovery after rotation failed: %v", err)
		}
	}
	t.Run("Recovered", func(t *testing.T) {
		checkRecoveredRotations(t, run, archives, trust, full.retention)
	})
}

func checkRotationRPC(t *testing.T, full, archive *service, head protocol.Head, index protocol.SettlementFacts) {
	pool, err := txpool.New(full.node.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	full.pool = pool
	defer func() { _ = pool.Close() }()
	// Use the non-rotating Archive as the reference for the complete H1 reply.
	old, ledger, err := archive.node.InstalledView().LedgerStateAt(t.Context(), 1)
	if err != nil || old.H != 1 {
		t.Fatal("missing Archive H1 ledger", err)
	}
	validator := common.Hash(ledger.ValidatorKey.KeyID)
	// Keep an IPC subscription and repeated history queries live across the store swap.
	rpcDir, err := os.MkdirTemp("/tmp", "metis-rotation-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(rpcDir) }()
	full.metrics, err = telemetry.New(t.Context(), telemetry.Config{}, "full", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer full.metrics.Close()
	stopRPC, err := full.serveRPC(t.Context(), rpcDir, DefaultRPCConfig(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer stopRPC()
	// Count publications synchronously, before asynchronous IPC delivery.
	var notifications atomic.Int32
	publish := full.node.OnExecutionHead
	full.node.OnExecutionHead = func(previous, current uint64) {
		notifications.Add(1)
		publish(previous, current)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	client, err := gethrpc.DialIPC(ctx, filepath.Join(rpcDir, "metis.ipc"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	heads := make(chan *types.Header, 1)
	sub, err := client.EthSubscribe(ctx, heads, "newHeads")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	// Block and receipt readers use the permanent stores even when the writer
	// owns the state generation. This also checks the subscription stays idle.
	if err := full.stateGeneration.Acquire(ctx, stateWriterWeight); err != nil {
		t.Fatal(err)
	}
	var canonical types.Header
	queryErr := client.CallContext(ctx, &canonical, "eth_getBlockByNumber", "latest", false)
	var logs []*types.Log
	logErr := client.CallContext(ctx, &logs, "eth_getLogs", map[string]string{"fromBlock": "latest", "toBlock": "latest"})
	var receipts []*types.Receipt
	receiptErr := client.CallContext(ctx, &receipts, "eth_getBlockReceipts", "latest")
	full.stateGeneration.Release(stateWriterWeight)
	if err := errors.Join(logErr, receiptErr); err != nil || logs == nil || receipts == nil {
		t.Fatalf("permanent execution history during rotation: logs=%v receipts=%v err=%v", logs, receipts, err)
	}
	if queryErr != nil || canonical.Hash() != head.ExecutionHash {
		t.Fatalf("block lookup during exclusive state access: %v", queryErr)
	}
	var balance hexutil.Big
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	from := crypto.PubkeyToAddress(key.PublicKey)
	if err := client.CallContext(ctx, &balance, "eth_getBalance", from, head.ExecutionHash); err != nil {
		t.Fatal(err)
	}
	transfer := &types.DynamicFeeTx{
		ChainID: full.node.InstalledView().ExecutionChain().Config().ChainID, To: &from, Gas: 21000,
		GasTipCap: big.NewInt(1), GasFeeCap: new(big.Int).Add(canonical.BaseFee, big.NewInt(2_000_000_000)),
	}
	raw, err := types.NewTx(transfer).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	keyID := common.Hash{1}
	previous, err := full.node.Records().InstalledHeadAt(head.H - 1)
	if err != nil {
		t.Fatal(err)
	}
	readHistorical := func(parent context.Context, client *gethrpc.Client) (protocol.Head, error) {
		ctx, cancel := context.WithTimeout(parent, time.Minute)
		defer cancel()
		var usage metisrpc.KeyUsage
		err := client.CallContext(ctx, &usage, "metis_getKeyUsage", validator, "0x1")
		if err == nil && (usage.KeyID != validator || !usage.InUse || usage.Role == nil || *usage.Role != "validator" || usage.SequencerIndex != nil) {
			return protocol.Head{}, fmt.Errorf("H1 Validator binding differs from Archive: %+v", usage)
		}
		return usage.Head, err
	}
	if prior, err := readHistorical(ctx, client); err != nil || prior != old {
		t.Fatal("H1 ledger before rotation differs from Archive", prior, err)
	}
	readHead := func(parent context.Context) error {
		ctx, cancel := context.WithTimeout(parent, time.Minute)
		defer cancel()
		var got types.Header
		if err := client.CallContext(ctx, &got, "eth_getBlockByNumber", "latest", false); err != nil {
			return err
		}
		if got.Hash() != head.ExecutionHash {
			return errors.New("RPC execution head changed during rotation")
		}
		var usage metisrpc.KeyUsage
		if err := client.CallContext(ctx, &usage, "metis_getKeyUsage", keyID, hexutil.Uint64(previous.H)); err != nil {
			return err
		}
		if usage.Head != previous {
			return fmt.Errorf("predecessor changed across rotation: %+v", usage.Head)
		}
		var gotBalance hexutil.Big
		if err := client.CallContext(ctx, &gotBalance, "eth_getBalance", from, head.ExecutionHash); err != nil {
			return err
		}
		if gotBalance.ToInt().Cmp(balance.ToInt()) != 0 {
			return errors.New("RPC account balance changed during rotation")
		}
		var estimate metisrpc.FeeEstimate
		if err := client.CallContext(ctx, &estimate, "metis_estimateTransactionFees", from, hexutil.Bytes(raw)); err != nil {
			return err
		}
		// EIP-2780 charges only the base cost for a self-transfer.
		if estimate.Parent != head.BlockID || estimate.Gas != 12_000 {
			return fmt.Errorf("fee estimate during rotation: parent %s, gas %d", estimate.Parent, estimate.Gas)
		}
		return nil
	}
	if err := readHead(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	rotateWithIPCReaders(t, full, rpcDir, old, readHistorical, readHead)
	if err := readHead(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := notifications.Load(); got != 0 {
		t.Fatalf("unchanged head triggered %d publications", got)
	}
	select {
	case h := <-heads:
		t.Fatalf("unchanged head generated newHeads: %v", h)
	case err := <-sub.Err():
		t.Fatal("subscription ended during rotation", err)
	default:
	}
	samples, err := full.metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var publications uint64
	for _, family := range samples {
		if family.GetName() == "metis_state_writer_wait_duration_seconds" {
			for _, m := range family.Metric {
				if m.Label[0].GetValue() == "rotation" {
					publications += m.GetHistogram().GetSampleCount()
					t.Logf("state writer waited %s with two IPC readers", time.Duration(m.GetHistogram().GetSampleSum()*float64(time.Second)))
				}
			}
		}
	}
	if publications != 1 {
		t.Fatalf("expected one state rotation, observed %d writer waits", publications)
	}

	anchor := full.node.StateAnchor()
	if anchor.H != 2 || anchor.E != 1 || full.node.Head() != head {
		t.Fatalf("rotated state at H%d/E%d, head %+v", anchor.H, anchor.E, full.node.Head())
	}
	// The joint head is unchanged, but the old PathDB has been closed.
	chain := full.node.InstalledView().ExecutionChain()
	header := chain.CurrentHeader()
	db, err := chain.StateAt(header.Root, header.Number, header.Time)
	if err != nil {
		t.Fatal(err)
	}
	nonce := db.GetNonce(from)
	if err := db.Error(); err != nil {
		t.Fatal(err)
	}
	transfer.Nonce = nonce
	signed, err := types.SignNewTx(key, types.LatestSigner(chain.Config()), transfer)
	if err != nil {
		t.Fatal(err)
	}
	if hash, err := pool.Admit(signed); err != nil || hash != signed.Hash() {
		t.Fatalf("post-rotation admission: %s, %v", hash, err)
	}
	next, pending, _, err := pool.PendingAccount(from)
	if err != nil || next != nonce+1 || len(pending) != 1 || pending[0].Hash() != signed.Hash() {
		t.Fatalf("post-rotation pending nonce %d, transactions %v: %v", next, pending, err)
	}
	if _, err := full.node.Records().SignedHeaderAt(1); err != nil {
		t.Fatal("lost old signed result", err)
	}
	if _, _, err := full.node.InstalledView().NativeStateAt(1); err == nil {
		t.Fatal("old CL state remains readable after rotation")
	}
	_, queryErr = readHistorical(t.Context(), client)
	if e, ok := errors.AsType[gethrpc.Error](queryErr); !ok || e.ErrorCode() != storage.HistoryUnavailableCode {
		t.Fatalf("pre-rotation H1 ledger should be unavailable, got %v", queryErr)
	}

	found := false
	for i, row := range index.FinalizedRecords {
		if row.Head.H == anchor.H {
			index.FinalizedRecords[i].ID[0] ^= 1
			found = true
			break
		}
	}
	if !found {
		t.Fatal("fixture missing the selected Accepted record")
	}
	if err := full.node.PublishSettlement(index); !errors.Is(err, consensus.ErrSafetyHalt) || !full.node.Halted() {
		t.Fatal("rotation lost historical Accepted identity", err)
	}
}

func rotateWithIPCReaders(t *testing.T, full *service, rpcDir string, old protocol.Head,
	readHistorical func(context.Context, *gethrpc.Client) (protocol.Head, error), readHead func(context.Context) error,
) {
	pinned, resume := make(chan struct{}), make(chan struct{})
	unpin := sync.OnceFunc(func() { close(resume) })
	pause := sync.OnceFunc(func() { close(pinned); <-resume })
	open := func(ctx context.Context) (metisrpc.InstalledView, func(), error) {
		view, release, err := full.openRPCState(ctx)
		if err != nil {
			return nil, nil, err
		}
		return rotationReader{view, pause}, release, nil
	}
	path := filepath.Join(rpcDir, "history.ipc")
	listener, server, err := gethrpc.StartIPCEndpoint(path, metisrpc.APIs(full.node.InstalledView, open, full.pool, wallClock{}, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close(); server.Stop() }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	historical, err := gethrpc.DialIPC(ctx, path)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	defer historical.Close()
	// Leave time to cancel outstanding IPC requests and drain the workers.
	deadline, ok := t.Deadline()
	if !ok {
		deadline = time.Now().Add(10 * time.Minute)
	}
	job, stop := context.WithDeadline(t.Context(), deadline.Add(-30*time.Second))
	defer stop()
	group, work := errgroup.WithContext(job)
	finished := make(chan struct{})
	workers := make(map[string]<-chan struct{})
	start := func(name string, run func() error) {
		done := make(chan struct{})
		workers[name] = done
		group.Go(func() error {
			defer close(done)
			return run()
		})
	}
	start("H1 history", func() error {
		for {
			prior, err := readHistorical(work, historical)
			if e, ok := errors.AsType[gethrpc.Error](err); ok && e.ErrorCode() == storage.HistoryUnavailableCode && full.node.History().StateAnchor().H == 2 {
				return nil
			}
			if err != nil {
				return fmt.Errorf("H1 replay: %w", err)
			}
			if prior != old {
				return fmt.Errorf("unexpected H1 during rotation: %+v", prior)
			}
			select {
			case <-finished:
				return nil
			default:
			}
		}
	})
	phase := "pin H1"
	defer func() {
		unpin()
		close(finished)
		if t.Failed() {
			stop()
		}
		done := make(chan error, 1)
		go func() { done <- group.Wait() }()
		var drainErr error
		select {
		case drainErr = <-done:
		case <-time.After(20 * time.Second):
			t.Errorf("rotation workers failed to drain during %s", phase)
			for name, exited := range workers {
				select {
				case <-exited:
				default:
					t.Logf("still running: %s", name)
				}
			}
			stop()
			drainErr = <-done // Keep the RPC endpoints and node alive until every worker exits.
		}
		t.Log("IPC readers and state maintenance drained")
		if drainErr != nil {
			t.Fatalf("rotation during %s: %v", phase, drainErr)
		}
	}()
	select {
	case <-pinned:
		t.Log("H1 history reader pinned")
	case <-work.Done():
		t.Fatalf("%s: %v", phase, context.Cause(work))
	}
	phase = "read head with H1 pinned"
	if err := readHead(work); err != nil {
		t.Fatalf("%s: %v", phase, err)
	}
	start("head queries", func() error {
		for {
			select {
			case <-finished:
				return nil
			default:
			}
			if err := readHead(work); err != nil {
				return fmt.Errorf("concurrent head query: %w", err)
			}
		}
	})
	phase = "verify archives and prepare state before writer queues"
	started := time.Now()
	rotated := make(chan struct{})
	start("state maintenance", func() error {
		if err := full.maintainState(work); err != nil {
			return fmt.Errorf("maintain state: %w", err)
		}
		close(rotated)
		return nil
	})
	// With H1 still pinned, refusal proves queuing rather than ownership.
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for full.stateGeneration.TryAcquire(1) {
		full.stateGeneration.Release(1)
		select {
		case <-tick.C:
		case <-rotated:
			t.Fatalf("%s: rotation passed a pinned reader", phase)
		case <-work.Done():
			t.Fatalf("%s after %s: %v", phase, time.Since(started), context.Cause(work))
		}
	}
	queued := time.Now()
	t.Logf("maintenance started with H1 pinned, observed queued writer after %s", queued.Sub(started))
	phase = "publish state after releasing H1"
	unpin()
	select {
	case <-rotated:
		t.Logf("state rotation completed %s after releasing H1", time.Since(queued))
	case <-work.Done():
		t.Fatalf("%s: %v", phase, context.Cause(work))
	}
}
