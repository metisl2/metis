package noderun

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testsettlement"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/storage"
)

// One Accepted range has five distinct Batches. Every local store and mount
// is a test-owned copy. The source fixture can be completely offline.
func TestIndexedHistoryMaintenance(t *testing.T) {
	dir := os.Getenv("METIS_INDEXED_RETENTION")
	if dir == "" {
		t.Skip("requires the five-Batch Indexed settlement")
	}
	ctx := t.Context()
	source := filepath.Join(dir, "source")
	s := serviceAtGenesis(t, source, HistoryFull)
	s.role = ObserverRole
	s.retention.SettlementRoute = filepath.Join(dir, "route.json")
	if err := s.bootstrap(ctx, filepath.Join(dir, "history"), 5); err != nil {
		t.Fatal(err)
	}
	// H2, H3 and H4 reference the same A -> B proof.
	var logicalBytes uint64
	for _, h := range []uint64{1, 2} {
		b, err := s.node.ExportSignedReplay(h)
		if err != nil || len(b.Source) == 0 {
			t.Fatal("missing reference proof", h, err)
		}
		logicalBytes += uint64(len(b.Source))
	}
	pub, err := jsonfile.Read[publication.Settlement](filepath.Join(dir, "indexed.verified-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	ranges, err := publication.VerifyFinalized(ctx, s.image, s.retention.SettlementRoute, filepath.Join(dir, "publication-evidence-indexed"), 5, pub.AcceptedID, publication.ExactEndpoint)
	if err != nil || len(ranges) != 1 || len(ranges[0].Batches) != 5 {
		t.Fatal("expected one authenticated five-Batch range", err)
	}
	if err := s.node.PublishSettlement(historyWitnessFacts(t, dir, ranges)); err != nil {
		t.Fatal(err)
	}
	pair := testsettlement.ArchivePair(t, dir, ranges)
	s.retention.SignatureArchives = pair
	for range pair {
		a := serviceAtGenesis(t, source, HistoryArchive)
		if err := a.bootstrap(ctx, filepath.Join(dir, "history"), 5); err != nil {
			t.Fatal(err)
		}
		a.handlers(ctx, true)
		if err := s.host.Connect(ctx, peer.AddrInfo{ID: a.host.ID(), Addrs: a.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
		s.archives = append(s.archives, a.host.ID())
	}
	// At H5 a positive window cannot retire this settlement, even though
	// several individual Batches would fit. Advancing to H8 makes W=3 exact.
	s.retention.HistoryWitness = 1
	s.runHistoryMaintenance(ctx)
	checkHistoryWaiting(t, s, false)
	produceRotationTail(t, s.node, func(uint64, []byte) {})
	control := s.node.Head()
	s.retention.HistoryWitness = 4
	s.runHistoryMaintenance(ctx)
	checkHistoryWaiting(t, s, false)
	s.retention.HistoryWitness = 3
	last := ranges[0].Batches[4]
	for _, a := range pair {
		path := filepath.Join(a.Root, dastore.BlobKey(last.Manifest.NetworkInstanceID, last.BatchID, 0))
		if err := os.Rename(path, path+".withheld"); err != nil {
			t.Fatal(err)
		}
		s.runHistoryMaintenance(ctx)
		checkHistoryWaiting(t, s, true)
		if err := os.Rename(path+".withheld", path); err != nil {
			t.Fatal(err)
		}
	}
	s.runHistoryMaintenance(ctx)
	checkHistoryReport(t, s, pub, logicalBytes)
	// Disabling new releases still requires the last receipt's DA
	// domains. Healthy replacements cannot stand in for those domains.
	domain, window := pair[0].FailureDomain, s.retention.HistoryWitness
	s.retention.HistoryWitness = 0
	pair[0].FailureDomain = "replacement"
	if changed, err := s.maintainHistoryWitness(ctx, true); changed || !errors.Is(err, errMaintenanceWaiting) {
		t.Fatal("audit with a different DA domain", changed, err)
	}
	pair[0].FailureDomain, s.retention.HistoryWitness = domain, window
	if err := s.node.Close(); err != nil {
		t.Fatal(err)
	}
	// The two archives and the other peers are absent on restart.
	reopened := serviceAtDataDir(t, s.dataDir, source, HistoryFull)
	if reopened.node.Head() != control || reopened.node.Halted() {
		t.Fatal("offline restart changed H8")
	}
	checkHistoryReport(t, reopened, pub, logicalBytes)
}

func checkHistoryWaiting(t *testing.T, s *service, blocked bool) {
	t.Helper()
	status := readLocalStatus(t, s)
	if status.Ranges.HistoryPrunedThrough != 0 || status.HistoryWitness != nil || (status.History.HistoryWaiting != "") != blocked {
		t.Fatalf("premature retirement or wrong wait status: %+v, %+v", status.Ranges, status.History)
	}
	for h := uint64(1); h <= 4; h++ {
		if b, err := s.node.ExportSignedReplay(h); err != nil || len(b.Source) == 0 {
			t.Fatal("lost native UPDATE", h, err)
		}
	}
}

func checkHistoryReport(t *testing.T, s *service, pub publication.Settlement, logicalBytes uint64) {
	t.Helper()
	status := readLocalStatus(t, s)
	p, r := status.HistoryWitness, status.Ranges
	if p == nil || p.Window != 3 || p.AcceptedID != pub.AcceptedID || p.BatchCommitment != pub.Accepted.BatchCommitment ||
		p.Released != 2 || p.Bytes == 0 || p.Bytes != logicalBytes || p.Preserved || r.HistoryPrunedThrough != 5 || r.SignaturePrunedThrough != 0 || r.WitnessPrunedThrough != 0 || status.History.HistoryWaiting != "" {
		t.Fatalf("wrong progress: %+v, %+v, %+v", p, r, status.History)
	}
	checkHistoryMetrics(t, s, logicalBytes, status.HistoryDiskDelta)
	for h := uint64(1); h <= 4; h++ {
		if _, err := s.node.ExportSignedReplay(h); !errors.Is(err, storage.ErrPublishedSourceMissing) {
			t.Fatal("retired UPDATE still served", h, err)
		}
	}
	if b, err := s.node.ExportSignedReplay(5); err != nil || len(b.Source) != 0 {
		t.Fatal("lost inherited record", err)
	}
	get := archiveCoverage(s, (*node.History).HistoryArchiveReceipt)
	for key, want := range map[string]int{"invalid": 400, common.Hash{1}.Hex(): 404, p.BatchCommitment.Hex(): 200} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/history-coverage/"+key, nil)
		req.SetPathValue("commitment", key)
		w := httptest.NewRecorder()
		get(w, req)
		if w.Code != want {
			t.Fatal(key, w.Code, w.Body)
		}
		if want != http.StatusOK {
			continue
		}
		var receipt node.HistoryArchiveReceipt
		if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil || receipt.StartHeight != 1 || receipt.EndHeight != 5 || receipt.Released != 2 || receipt.Bytes != p.Bytes || receipt.Domains != [2]string{"a", "b"} || receipt.AcceptedID != p.AcceptedID {
			t.Fatal("incorrect settlement receipt", err, receipt)
		}
	}
	t.Logf("H%d, through H%d, five Batches, %d objects, %d logical bytes, CL compaction delta %d", status.Head.H, p.Through, p.Released, p.Bytes, status.HistoryDiskDelta)
}

func checkHistoryMetrics(t *testing.T, s *service, logicalBytes uint64, diskDelta int64) {
	t.Helper()
	n, err := telemetry.New(t.Context(), telemetry.Config{}, "observer", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	want := fmt.Sprintf(`
# HELP metis_history_pruned_through_height End height of the last processed Accepted range, including retained native history.
# TYPE metis_history_pruned_through_height gauge
metis_history_pruned_through_height 5
# HELP metis_history_released_objects_total Distinct native L1 History witnesses removed.
# TYPE metis_history_released_objects_total counter
metis_history_released_objects_total 2
# HELP metis_history_released_bytes_total Logical native L1 History witness bytes removed.
# TYPE metis_history_released_bytes_total counter
metis_history_released_bytes_total %d
# HELP metis_history_compaction_disk_delta_bytes Net change in CL database file bytes over the last L1 History compaction.
# TYPE metis_history_compaction_disk_delta_bytes gauge
metis_history_compaction_disk_delta_bytes %d
`, logicalBytes, diskDelta)
	if err := testutil.CollectAndCompare(nodeCollector{s, n}, strings.NewReader(want),
		"metis_history_pruned_through_height", "metis_history_released_objects_total",
		"metis_history_released_bytes_total", "metis_history_compaction_disk_delta_bytes"); err != nil {
		t.Fatal(err)
	}
}
