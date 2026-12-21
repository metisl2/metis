package noderun

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/ethdb/pebble"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
)

// TestDAFinalizedObserver serves the isolated reader driven by live-check.sh.
// Its only inputs are the signed history, approved route and L1 references.
func TestDAFinalizedObserver(t *testing.T) {
	work := os.Getenv("METIS_DA_OBSERVER")
	if work == "" {
		t.Skip("requires the live publication driver")
	}
	t.Chdir("../..")
	dir := filepath.Join(work, "node")
	s := serviceAtDataDir(t, dir, filepath.Join(work, "source"), HistoryFull)
	if err := s.bootstrap(t.Context(), filepath.Join(work, "history"), 5); err != nil {
		t.Fatal(err)
	}
	a, b, err := l1source.ReadReferences(filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	blockBlobDownloads(t, &a, &b)
	if os.Getenv("METIS_DA_RESTART") != "" {
		offline := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "offline", http.StatusServiceUnavailable)
		}))
		t.Cleanup(offline.Close)
		a.ExecutionURL, b.ExecutionURL = offline.URL, offline.URL
	}
	s.l1Primary, s.l1Independent = a, b
	rpc := startSettlementRPC(t, s, work, dir)
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(s.settlement.DAStatus())
	}))
	t.Cleanup(status.Close)
	raw, err := json.Marshal(map[string]string{"rpc": rpc, "status": status.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "ready.tmp"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(work, "ready.tmp"), filepath.Join(work, "ready.json")); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(work, "stop")); err == nil {
			return
		}
		select {
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// TestDAFinalizedColdPrefix runs between the H2 and H5 acceptances.
func TestDAFinalizedColdPrefix(t *testing.T) {
	work := os.Getenv("METIS_DA_PREFIX")
	if work == "" {
		t.Skip("requires early H3-H5 publication")
	}
	t.Chdir("../..")
	dir := t.TempDir()
	a, b, err := l1source.ReadReferences(filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"authenticate", "restart"} {
		if phase == "restart" {
			db, err := pebble.New(filepath.Join(dir, "l1-settlement"), 16, 16, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.DeleteRange([]byte("da/"), []byte("da0")); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if !t.Run(phase, func(t *testing.T) {
			s := serviceAtDataDir(t, dir, filepath.Join(work, "source"), HistoryFull)
			if err := s.bootstrap(t.Context(), filepath.Join(work, "history"), 5); err != nil {
				t.Fatal(err)
			}
			s.l1Primary, s.l1Independent = a, b
			if phase == "authenticate" {
				s.retention.FinalityEvidence = filepath.Join(work, "accepted-finality")
			}
			client, err := gethrpc.DialHTTP(startSettlementRPC(t, s, work, dir))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			h2, err := s.node.Records().InstalledHeadAt(2)
			if err != nil {
				t.Fatal(err)
			}
			tip := s.node.Head()
			var status l1sync.DAStatus
			result := awaitSettlement(t, client, func(v metisrpc.SettlementHeads) bool {
				status = s.settlement.DAStatus()
				return status.Scan != 0 && status.Scan == status.Target && v.Local == tip &&
					v.Finalized != nil && *v.Finalized == h2 && v.DAFinalized != nil && *v.DAFinalized == tip
			})
			pub, err := s.node.History().InstalledPublication(h2.H)
			if err != nil || pub == nil {
				t.Fatal("missing H2 publication", err)
			}
			raw, err := json.MarshalIndent(struct {
				Result      metisrpc.SettlementHeads
				Sync        l1sync.DAStatus
				PublishedL1 uint64
			}{result, status, pub.ExecutionNumber}, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "da-prefix-"+phase+".json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
		}) {
			break
		}
	}
}

func TestDAFinalizedMetrics(t *testing.T) {
	samples := func(head *protocol.Head, status l1sync.DAStatus) map[*prometheus.Desc][]float64 {
		out := make(map[*prometheus.Desc][]float64)
		ch := make(chan prometheus.Metric, 16)
		collectDA(ch, head, status)
		close(ch)
		for metric := range ch {
			var sample dto.Metric
			if err := metric.Write(&sample); err != nil {
				t.Fatal(err)
			}
			value := sample.GetGauge().GetValue()
			if metric.Desc() == descDAErrors {
				if len(sample.Label) != 1 || sample.Label[0].GetName() != "reason" {
					t.Fatal("unexpected error labels", sample.Label)
				}
				value = sample.GetCounter().GetValue()
				if value != float64(status.Errors[l1sync.DAErrorReason(sample.Label[0].GetValue())]) {
					t.Fatal("wrong error count", sample.GetCounter())
				}
			}
			out[metric.Desc()] = append(out[metric.Desc()], value)
		}
		return out
	}
	if got := samples(nil, l1sync.DAStatus{}); len(got) != 1 || len(got[descDAErrors]) != 4 {
		t.Fatal("unavailable gauges appeared at startup", got)
	}
	status := l1sync.DAStatus{Ready: true, Scan: 12, Target: 15, LastSuccess: 23, Errors: map[l1sync.DAErrorReason]uint64{"proof": 3}}
	got := samples(&protocol.Head{H: 2}, status)
	for desc, want := range map[*prometheus.Desc]float64{descDAHeight: 2, descDAExecution: 0, descDAScan: 12, descDATarget: 15, descDALastSuccess: 23, descDAPending: 0} {
		if values := got[desc]; len(values) != 1 || values[0] != want {
			t.Fatalf("%s: %v", desc, values)
		}
	}
}

// TestIndexedProducer advances the real installed node one request at a time.
// The Builder sees only the normal admin API.
func TestIndexedProducer(t *testing.T) {
	work := os.Getenv("METIS_INDEXED_PRODUCER")
	if work == "" {
		t.Skip("requires indexed-live.sh")
	}
	t.Chdir("../..")
	s := serviceAtDataDir(t, filepath.Join(work, "producer"), filepath.Join(work, "source"), HistoryFull)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /committed/{height}", func(w http.ResponseWriter, r *http.Request) {
		if _, err := os.Stat(filepath.Join(work, "offline")); err == nil {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		s.committed(w, r)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	if err := os.WriteFile(filepath.Join(work, "admin"), []byte(server.URL), 0600); err != nil {
		t.Fatal(err)
	}
	for {
		if _, e := os.Stat(filepath.Join(work, "stop")); e == nil {
			return
		}
		var height uint64
		if b, e := os.ReadFile(filepath.Join(work, "through")); e == nil && json.Unmarshal(b, &height) == nil && height > s.node.Head().H {
			s.mu.Lock()
			err := s.bootstrap(t.Context(), filepath.Join(work, "history"), height)
			s.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			head, err := json.Marshal(s.node.Head())
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(work, "head.json"), head, 0600); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
