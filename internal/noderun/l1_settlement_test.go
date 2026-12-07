package noderun

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

func liveSettlementRPC(t *testing.T, s *service, work, dir string, fromFixture bool) string {
	t.Helper()
	s.retention.SettlementRoute = filepath.Join(work, "route.json")
	s.retention.FinalityEvidence = filepath.Join(work, "accepted-finality")
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancel()
		s.workers.Wait()
		s.close()
	})
	if fromFixture {
		startDAAtFixtureAnchor(t, ctx, s, work, dir)
	}
	if err := s.startL1Collection(ctx); err != nil {
		t.Fatal(err)
	}
	if !fromFixture {
		if err := s.startL1Settlement(ctx, dir); err != nil {
			t.Fatal(err)
		}
	}
	pool, err := txpool.New(s.node.InstalledView, common.Address{})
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

// The online gap test runs after both batches have been published. Use the
// fixture's authenticated capture as the first locally verified L1 anchor
// so the DA worker can observe those publications without deployment backfill.
func startDAAtFixtureAnchor(t *testing.T, ctx context.Context, s *service, work, dir string) {
	t.Helper()
	evidence, err := jsonfile.Read[l1source.Evidence](filepath.Join(work, "source", "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.l1Archive = s.node.L1CollectionArchive()
	s.l1Retention = l1source.DefaultRetention
	if err := s.l1Archive.Seed(evidence, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.startL1Settlement(ctx, dir); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for {
		view, err := s.node.History().SettlementView()
		if err != nil {
			t.Fatal(err)
		}
		if view.OfficialDARecovery != nil {
			return
		}
		select {
		case <-wait.Done():
			t.Fatal("DA did not start at the authenticated fixture anchor", wait.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func TestFinalizedWithOfficialDAGap(t *testing.T) {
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

	first, err := jsonfile.Read[struct{ ID common.Hash }](filepath.Join(work, "fulu.batch.json"))
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := jsonfile.Read[struct{ AcceptedID common.Hash }](filepath.Join(work, "gloas.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := os.ReadFile(filepath.Join(work, "fulu.blobs"))
	if err != nil {
		t.Fatal(err)
	}
	needle := []byte("0x" + hex.EncodeToString(blob))
	var blocked atomic.Bool
	var withheld atomic.Uint64
	blocked.Store(true)
	a, b, err := l1source.ReadReferences(filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []*l1source.Reference{&a, &b} {
		upstream, err := url.Parse(ref.BeaconURL)
		if err != nil {
			t.Fatal(err)
		}
		proxy := &httputil.ReverseProxy{Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(upstream)
			// Let the upstream transport decode compression before ModifyResponse.
			req.Out.Header.Del("Accept-Encoding")
		}}
		proxy.ModifyResponse = func(resp *http.Response) error {
			if !blocked.Load() || resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Request.URL.Path, "/eth/v1/beacon/blobs/") {
				return nil
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				return err
			}
			if bytes.Contains(bytes.ToLower(body), needle) {
				withheld.Add(1)
				resp.StatusCode, resp.Status = http.StatusServiceUnavailable, "503 Service Unavailable"
				resp.Header.Del("Content-Length")
				body = nil
			}
			resp.ContentLength = int64(len(body))
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return nil
		}
		server := httptest.NewServer(proxy)
		t.Cleanup(server.Close)
		ref.BeaconURL = server.URL
	}
	full.l1Primary, full.l1Independent = b, a
	client, err := gethrpc.DialHTTP(liveSettlementRPC(t, full, work, dir, true))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var evidence []metisrpc.SettlementHeads
	for _, phase := range []string{"blocked", "restored"} {
		blocked.Store(phase == "blocked")
		ctx, cancel := context.WithTimeout(t.Context(), 240*time.Second)
		for {
			var heads metisrpc.SettlementHeads
			err := client.CallContext(ctx, &heads, "metis_getSettlementHeads")
			if err == nil && heads.Local == tip && heads.Finalized != nil && heads.Finalized.BlockID == tip.BlockID && heads.FinalizedID == accepted.AcceptedID {
				p := heads.OfficialDARecovery
				if p != nil && p.SafeView == heads.SafeView &&
					((phase == "blocked" && withheld.Load() > 0 && heads.StrictDASafe == nil && p.Height == 0 &&
						p.Next.Height == 1 && p.Next.BatchID != nil && *p.Next.BatchID == first.ID && p.Next.StartHeight == 1 && p.Next.EndHeight == 2 &&
						p.Next.Reason == "dataUnavailable" && p.Next.BlobIndex != nil && *p.Next.BlobIndex == 0) ||
						(phase == "restored" && heads.StrictDASafe != nil && *heads.StrictDASafe == tip && p.Height == tip.H && p.Next.Height == tip.H+1)) {
					if heads.ExecutionTags.Safe.Source != "finalizedSettlement" {
						t.Fatalf("wrong safe source: %+v", heads.ExecutionTags.Safe)
					}
					for _, tag := range []string{"safe", "finalized"} {
						var block metisrpc.ExecutionTag
						if err := client.CallContext(ctx, &block, "eth_getBlockByNumber", tag, false); err != nil || uint64(block.Number) != tip.E || block.Hash != tip.ExecutionHash {
							t.Fatalf("%s resolved to %+v: %v", tag, block, err)
						}
					}
					evidence = append(evidence, heads)
					cancel()
					break
				}
			}
			select {
			case <-ctx.Done():
				cancel()
				last, _ := json.Marshal(heads)
				t.Fatalf("%s: settlement did not converge, withheld=%d, heads=%s: %v", phase, withheld.Load(), last, errors.Join(err, ctx.Err()))
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	// A second Full starts after the Blob is available and has no L2 peers
	// initially. L1 settlement must report the gap without importing history.
	lagDir := t.TempDir()
	lagging := serviceAtDataDir(t, lagDir, source, HistoryFull)
	lagging.l1Primary, lagging.l1Independent = b, a
	lagRPC, err := gethrpc.DialHTTP(liveSettlementRPC(t, lagging, work, lagDir, true))
	if err != nil {
		t.Fatal(err)
	}
	defer lagRPC.Close()
	evidence = append(evidence, awaitSettlement(t, lagRPC, func(v metisrpc.SettlementHeads) bool {
		p := v.OfficialDARecovery
		return v.Local.H == 0 && v.Finalized == nil && v.StrictDASafe == nil && v.AcceptedID == accepted.AcceptedID &&
			p != nil && p.Height == 0 && p.Next.Height == 1 && p.Next.BatchID != nil && *p.Next.BatchID == first.ID && p.Next.Reason == ""
	}))
	if err := lagging.host.Connect(t.Context(), remote); err != nil {
		t.Fatal(err)
	}
	if err := lagging.synchronize(t.Context(), remote, false); err != nil {
		t.Fatal(err)
	}
	evidence = append(evidence, awaitSettlement(t, lagRPC, func(v metisrpc.SettlementHeads) bool {
		return v.Local == tip && v.StrictDASafe != nil && *v.StrictDASafe == tip && v.FinalizedID == accepted.AcceptedID
	}))
	// A true cold start after settlement can see the concrete Finalized
	// record, but recent L1 discovery cannot establish the skipped prefix.
	coldDir := t.TempDir()
	cold := serviceAtDataDir(t, coldDir, source, HistoryFull)
	if err := cold.host.Connect(t.Context(), remote); err != nil {
		t.Fatal(err)
	}
	if err := cold.synchronize(t.Context(), remote, false); err != nil {
		t.Fatal(err)
	}
	cold.l1Primary, cold.l1Independent = b, a
	coldRPC, err := gethrpc.DialHTTP(liveSettlementRPC(t, cold, work, coldDir, false))
	if err != nil {
		t.Fatal(err)
	}
	defer coldRPC.Close()
	evidence = append(evidence, awaitSettlement(t, coldRPC, func(v metisrpc.SettlementHeads) bool {
		p := v.OfficialDARecovery
		return v.Local == tip && v.FinalizedID == accepted.AcceptedID && v.StrictDASafe == nil &&
			p != nil && p.Height == 0 && p.Next.Height == 1 && p.Next.BatchID == nil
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
	endpoint := liveSettlementRPC(t, full, work, dir, false)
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
