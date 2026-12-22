package noderun

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/p2p"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

func liveSettlementRPC(t *testing.T, s *service, work, dir string) string {
	t.Helper()
	s.retention.FinalityEvidence = filepath.Join(work, "accepted-finality")
	return startSettlementRPC(t, s, work, dir)
}

func startSettlementRPC(t *testing.T, s *service, work, dir string) string {
	t.Helper()
	s.retention.SettlementRoute = filepath.Join(work, "route.json")
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancel()
		s.workers.Wait()
		s.close()
	})
	if err := s.startL1Collection(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.startL1Settlement(ctx, dir); err != nil {
		t.Fatal(err)
	}
	pool, err := txpool.New(s.node.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	server, err := metisrpc.NewServer(s.node.InstalledView, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	http := httptest.NewServer(server)
	t.Cleanup(http.Close)
	return http.URL
}

func TestSettlementWithoutBlobAccess(t *testing.T) {
	work := os.Getenv("METIS_SETTLEMENT_GAP")
	if work == "" {
		t.Skip("requires live cross-fork settlement")
	}
	t.Chdir("../..")
	source := filepath.Join(work, "source")
	archive := serviceAtDataDir(t, filepath.Join(work, "producer"), source, HistoryArchive)
	archive.handlers(t.Context(), false)
	dir := t.TempDir()
	full := serviceAtDataDir(t, dir, source, HistoryFull)
	remote := peer.AddrInfo{ID: archive.host.ID(), Addrs: archive.host.Addrs()}
	if err := full.host.Connect(t.Context(), remote); err != nil {
		t.Fatal(err)
	}
	if err := full.synchronize(t.Context(), remote, false); err != nil {
		t.Fatal(err)
	}
	tip := full.node.Head()
	if tip != archive.node.Head() || tip.H != 5 {
		t.Fatal("Full did not install the five signed records through P2P")
	}

	first, err := jsonfile.Read[struct{ AcceptedID common.Hash }](filepath.Join(work, "fulu.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := jsonfile.Read[struct{ AcceptedID common.Hash }](filepath.Join(work, "gloas.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, b, err := l1source.ReadReferences(filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	blockBlobDownloads(t, &a, &b)
	full.l1Primary, full.l1Independent = b, a
	client, err := gethrpc.DialHTTP(liveSettlementRPC(t, full, work, dir))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	evidence := []metisrpc.SettlementHeads{awaitSettlement(t, client, func(v metisrpc.SettlementHeads) bool {
		return v.Local == tip && v.SafeID == accepted.AcceptedID && v.FinalizedID == accepted.AcceptedID
	})}
	for _, tag := range []string{"safe", "finalized"} {
		var block metisrpc.ExecutionTag
		if err := client.CallContext(t.Context(), &block, "eth_getBlockByNumber", tag, false); err != nil || uint64(block.Number) != tip.E || block.Hash != tip.ExecutionHash {
			t.Fatalf("%s resolved to %+v: %v", tag, block, err)
		}
	}
	// An observer without matching L2 history cannot expose either execution tag.
	lagDir := t.TempDir()
	lagging := serviceAtDataDir(t, lagDir, source, HistoryFull)
	lagging.l1Primary, lagging.l1Independent = b, a
	lagRPC, err := gethrpc.DialHTTP(liveSettlementRPC(t, lagging, work, lagDir))
	if err != nil {
		t.Fatal(err)
	}
	defer lagRPC.Close()
	evidence = append(evidence, awaitSettlement(t, lagRPC, func(v metisrpc.SettlementHeads) bool {
		return v.Local.H == 0 && v.Finalized == nil && v.Safe == nil && v.AcceptedID == accepted.AcceptedID
	}))
	if err := lagging.host.Connect(t.Context(), remote); err != nil {
		t.Fatal(err)
	}
	for h := uint64(1); h <= 2; h++ {
		bundle, err := lagging.host.FetchSignedReplay(t.Context(), remote.ID, h)
		if err != nil {
			t.Fatal(err)
		}
		err = replayFixture(t.Context(), lagging, bundle, p2p.PublicationArrival{})
		if err != nil {
			t.Fatal(err)
		}
	}
	evidence = append(evidence, awaitSettlement(t, lagRPC, func(v metisrpc.SettlementHeads) bool {
		return v.Local.H == 2 && v.Safe != nil && v.Safe.H == 2 && v.SafeID == first.AcceptedID && v.AcceptedID == accepted.AcceptedID
	}))
	if err := lagging.synchronize(t.Context(), remote, false); err != nil {
		t.Fatal(err)
	}
	evidence = append(evidence, awaitSettlement(t, lagRPC, func(v metisrpc.SettlementHeads) bool {
		return v.Local == tip && v.Safe != nil && *v.Safe == tip && v.FinalizedID == accepted.AcceptedID
	}))
	raw, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "finality-gap.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func awaitSettlement(t *testing.T, client *gethrpc.Client, ready func(metisrpc.SettlementHeads) bool) metisrpc.SettlementHeads {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	for {
		var heads metisrpc.SettlementHeads
		err := client.CallContext(ctx, &heads, "metis_getSettlementHeads")
		if err == nil && ready(heads) {
			return heads
		}
		select {
		case <-ctx.Done():
			last, _ := json.Marshal(heads)
			t.Fatalf("Full settlement view did not converge: %s, %v", last, errors.Join(err, ctx.Err()))
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func TestLiveSettlementReorg(t *testing.T) {
	work := os.Getenv("METIS_ONLINE_REORG")
	if work == "" {
		t.Skip("requires the live L1 reorg driver")
	}
	t.Chdir("../..")
	dir := filepath.Join(work, "online")
	full := serviceAtDataDir(t, dir, filepath.Join(work, "source"), HistoryFull)
	if err := full.bootstrap(t.Context(), filepath.Join(work, "history"), 5); err != nil {
		t.Fatal(err)
	}
	a, b, err := l1source.ReadReferences(filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	full.l1Primary, full.l1Independent = a, b
	endpoint := liveSettlementRPC(t, full, work, dir)
	if err := os.WriteFile(filepath.Join(work, "online.rpc"), []byte(endpoint), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	for {
		if _, err := os.Stat(filepath.Join(work, "online.stop")); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func blockBlobDownloads(t *testing.T, refs ...*l1source.Reference) {
	t.Helper()
	for _, ref := range refs {
		upstream, err := url.Parse(ref.BeaconURL)
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(upstream)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/blobs/") || strings.Contains(r.URL.Path, "/blob_sidecars/") {
				t.Error("settlement made a Beacon Blob request")
				http.Error(w, "Blob unavailable", http.StatusServiceUnavailable)
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		ref.BeaconURL = server.URL
	}
}
