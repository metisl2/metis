package noderun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/telemetry"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

type adminPipeListener struct {
	addr net.Addr
	conn chan net.Conn
}

func (l adminPipeListener) Addr() net.Addr { return l.addr }
func (l adminPipeListener) Close() error   { close(l.conn); return nil }
func (l adminPipeListener) Accept() (net.Conn, error) {
	c, ok := <-l.conn
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}

func TestShutdownDrainsAdminMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		server, client := net.Pipe()
		defer func() { _ = client.Close() }()
		ln := adminPipeListener{server.LocalAddr(), make(chan net.Conn)}
		entered, release := make(chan struct{}), make(chan struct{})
		stop := serveAdminHTTP(ctx, ln, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(entered)
			<-release // Local compaction runs to completion despite cancellation.
		}))
		ln.conn <- server
		if _, err := io.WriteString(client, "POST /prune-signatures HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		<-entered
		cancel()
		stopped := make(chan struct{})
		go func() {
			stop()
			close(stopped)
		}()
		// Virtual time advances to the graceful shutdown deadline.
		if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("expected forced disconnect: %v", err)
		}
		synctest.Wait()
		select {
		case <-stopped:
			t.Error("released node stores while maintenance was still active")
		default:
		}
		close(release)
		<-stopped
	})
}

func TestCommittedWaitsForUnsignedHistory(t *testing.T) {
	nChain, _, err := openNode(t.TempDir(), testGenesis)
	if err != nil {
		t.Fatal(err)
	}
	n := nChain.node
	t.Cleanup(func() { _ = n.Close() })
	raw, err := os.ReadFile(testVectors + "/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := r.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	if err := n.ApplyAcceptedReplay(t.Context(), &replay); err != nil {
		t.Fatal(err)
	}

	s := service{liveChain: nChain}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /committed/{height}", s.committed)
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"1", http.StatusServiceUnavailable},
		{"2", http.StatusNotFound},
		{"2?form=anchor", http.StatusNotFound},
		{"0?form=anchor&plan=" + r.Open.PublicationPlan.Hex(), http.StatusBadRequest},
		{"1?form=anchor&plan=bad", http.StatusBadRequest},
		{"1?form=anchor&plan=" + (common.Hash{}).Hex(), http.StatusInternalServerError},
		{"1?form=header", http.StatusOK},
		{"0?form=opening", http.StatusOK},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/committed/"+tc.path, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%s returned %d, want %d: %s", tc.path, w.Code, tc.status, w.Body)
			continue
		}
		switch tc.path {
		case "1?form=header":
			var got struct {
				Head         protocol.Head
				Record       []byte
				ResultHeader protocol.ResultHeader
			}
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Head != n.Head() || got.ResultHeader != r.Header || len(got.Record) != 0 {
				t.Error("missing independent committed header", err)
			}
		case "0?form=opening":
			var got struct {
				Head    protocol.Head
				Opening genesis.PublishedOpening
			}
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Head != r.Open.Parent || w.Header().Get("Cache-Control") != "private" || got.Opening.Verify(r.Header.NetworkInstanceID, got.Head.ConsensusRoot) != nil {
				t.Error("invalid private opening", err)
			}
		}
	}
	if _, err := n.History().VerifyInstalledRecord(1, raw); err != nil {
		t.Fatal("cannot authenticate an independent complete archive record", err)
	}
}

func TestPenaltyExportDuringCoordination(t *testing.T) {
	nChain, _, err := openNode(t.TempDir(), testGenesis)
	if err != nil {
		t.Fatal(err)
	}
	n := nChain.node
	defer func() { _ = n.Close() }()
	dir := unpackHistory(t, "consensus")
	if err := n.ReplayDirectory(t.Context(), dir, 5, nil); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(dir, "5.candidate-header.rlp"))
	if err != nil {
		t.Fatal(err)
	}
	s := service{liveChain: nChain}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/archive/5", nil)
	req.SetPathValue("height", "5")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	s.mu.Lock()
	go func() {
		defer close(done)
		s.exportArchive(w, req)
	}()
	select {
	case <-done:
		s.mu.Unlock()
	case <-time.After(5 * time.Second):
		s.mu.Unlock()
		<-done
		t.Fatal("archive request blocked behind coordinator")
	}
	var archive metisnode.Archive
	if err := json.Unmarshal(w.Body.Bytes(), &archive); err != nil || w.Code != http.StatusOK || archive.Candidate == nil || !bytes.Equal(archive.Candidate.Header, want) {
		t.Fatalf("penalty export status %d: %v", w.Code, err)
	}
}

func TestAdminDuringProduction(t *testing.T) {
	s := serviceAtGenesis(t, testGenesis, "")
	s.role = ValidatorRole
	s.syncMode = MemberConfig{Role: s.role}.syncMode()
	m, err := telemetry.New(t.Context(), telemetry.Config{}, string(s.role), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	s.metrics = m
	handler := s.adminHandler()
	prefix := "/node/" + s.host.ID().String()
	read := func(t *testing.T, path string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		done := make(chan struct{})
		s.mu.Lock()
		go func() {
			defer close(done)
			handler.ServeHTTP(w, req)
		}()
		select {
		case <-done:
			s.mu.Unlock()
		case <-time.After(2 * time.Second):
			s.mu.Unlock()
			<-done
			t.Fatalf("%s blocked behind production", path)
		}
		return w
	}
	if w := read(t, "/node/another-peer/status"); w.Code != http.StatusNotFound {
		t.Fatalf("wrong directory returned %d", w.Code)
	}
	for _, stage := range []string{"initial", "installed"} {
		if stage == "installed" {
			raw, err := os.ReadFile(testVectors + "/normal.ssz")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.node.Import(t.Context(), raw); err != nil {
				t.Fatal(err)
			}
		}
		want := s.node.Head()
		t.Run(stage+"/head", func(t *testing.T) {
			w := read(t, prefix+"/head")
			var got protocol.Head
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got != want {
				t.Fatalf("head %s, want %+v", w.Body, want)
			}
		})
		t.Run(stage+"/status", func(t *testing.T) {
			w := read(t, prefix+"/status")
			var got struct {
				Role                          Role
				SyncMode, PeerID, StateScheme string
				Head                          protocol.Head
				Slot, RangesAtH               uint64
				Ranges                        metisnode.HistoryRanges
				LastAdvance                   time.Time
				Production                    *struct{ Stage string }
			}
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Role != ValidatorRole ||
				got.PeerID != s.host.ID().String() || got.Head != want || got.Slot != want.H ||
				got.SyncMode != "gateways" || got.StateScheme != s.node.StateScheme() || got.RangesAtH != want.H ||
				got.Ranges.FirstRecord != want.H || got.Ranges.TransactionIndexFrom != 1 ||
				got.LastAdvance.IsZero() != (stage == "initial") || got.Production == nil {
				t.Fatalf("status %d %s, want %+v", w.Code, w.Body, want)
			}
		})
	}
}

func TestStatusTransactionCoverage(t *testing.T) {
	s := serviceAtGenesis(t, testGenesis, "")
	if err := s.bootstrap(t.Context(), unpackHistory(t, "normal"), 2); err != nil {
		t.Fatal(err)
	}
	s.refreshHistoryRanges()
	for _, tc := range []struct{ window, first uint64 }{{1, 2}, {0, 1}} {
		if changed, more, err := s.node.MaintainTransactionIndex(tc.window); err != nil || !changed || more {
			t.Fatal("expected the transaction index to move", changed, more, err)
		}
		if status := readLocalStatus(t, s); status.Ranges.TransactionIndexFrom != tc.first || status.RangesAtH != 2 {
			t.Fatalf("status before maintenance refresh: %+v, want first E%d", status.Ranges, tc.first)
		}
	}
}

func readLocalStatus(t *testing.T, s *service) localStatus {
	t.Helper()
	w := httptest.NewRecorder()
	s.nodeStatus(w, nil)
	var got localStatus
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}
