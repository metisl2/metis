package noderun

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/internal/telemetry"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
)

// The rotated H2 checkpoint and signed H3-H5 suffix are still valid.
// Withdrawal of the sole H1 permission affects trusted use, not transport.
func checkDeferredHistoryReaders(t *testing.T, n *metisnode.Node) {
	t.Helper()
	ctx := t.Context()
	_, denied := n.History().Records().InstalledReplay(1)
	if denied == nil {
		t.Fatal("unapproved history became readable")
	}
	server, err := metisrpc.NewServer(n.InstalledView, nil, nil)
	checkArchiveError(t, err)
	defer server.Stop()
	client := gethrpc.DialInProc(server)
	defer client.Close()
	for _, method := range []string{"metis_getReplayRecord", "metis_getReplayInput", "metis_getOutboxHistoryHeader"} {
		var reply json.RawMessage
		err := client.CallContext(ctx, &reply, method, hexutil.Uint64(1))
		if err == nil || !strings.Contains(err.Error(), denied.Error()) || len(reply) != 0 {
			t.Fatalf("%s returned %s, %v, want %v", method, reply, err, denied)
		}
	}
	var raw hexutil.Bytes
	checkArchiveError(t, client.CallContext(ctx, &raw, "metis_getReplayRecord", hexutil.Uint64(3)))
	if len(raw) == 0 || n.Halted() {
		t.Fatal("failed history request affected signed suffix")
	}

	host := func() *p2p.Host {
		key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		checkArchiveError(t, err)
		h, err := p2p.NewPublic(key, n.RouteAuthority(), ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"))
		checkArchiveError(t, err)
		return h
	}
	source := service{liveChain: &liveChain{node: n}, host: host()}
	defer func() { _ = source.host.Close() }()
	source.serveArchiveHistory()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/committed/1?form=header", nil)
	req.SetPathValue("height", "1")
	resp := httptest.NewRecorder()
	source.committed(resp, req)
	if resp.Code != http.StatusInternalServerError || !strings.Contains(resp.Body.String(), denied.Error()) {
		t.Fatalf("Builder received %d %s, want authentication error", resp.Code, resp.Body)
	}

	reader := host()
	defer func() { _ = reader.Close() }()
	id := source.host.ID()
	checkArchiveError(t, reader.Connect(ctx, peer.AddrInfo{ID: id, Addrs: source.host.Addrs()}))
	page, err := reader.HistoryAvailability(ctx, id, p2p.AvailabilityRequest{Height: 1})
	checkArchiveError(t, err)
	if page.HasRawSignatures || page.Record.Height != 1 {
		t.Fatal("incorrect transport hint", page)
	}
	record, err := reader.FetchReplayRecord(ctx, id, page.Record)
	checkArchiveError(t, err)
	local, err := n.History().TransportRecords().InstalledReplay(1)
	checkArchiveError(t, err)
	if !local.EqualInputs(record) {
		t.Fatal("transport returned different inputs")
	}
	if _, err := n.Records().InstalledReplay(1); err == nil || n.Halted() {
		t.Fatal("content delivery authorized trusted use or halted the node", err)
	}
}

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
	checkCommittedSource(t, &s, http.StatusServiceUnavailable)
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
		t.Run(stage+"/committed", func(t *testing.T) {
			for _, form := range []string{"", "?form=header"} {
				path := prefix + "/committed/" + strconv.FormatUint(want.H, 10) + form
				w := read(t, path)
				var response struct {
					Head         protocol.Head
					Record       []byte
					ResultHeader *protocol.ResultHeader
				}
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK || response.Head != want {
					t.Fatalf("%s: returned %d %s, want %+v", path, w.Code, w.Body, want)
				}
				if want.H != 0 && ((form == "") != (len(response.Record) != 0) || (form != "") != (response.ResultHeader != nil)) {
					t.Fatalf("%s: wrong header or original signature availability", path)
				}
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

func checkCommittedSource(t *testing.T, s *service, signed int) {
	t.Helper()
	for path, want := range map[string]int{
		"/committed/1": signed, "/committed/1?form=header": http.StatusOK, "/committed/99": http.StatusNotFound,
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		req.SetPathValue("height", strings.TrimPrefix(req.URL.Path, "/committed/"))
		s.committed(w, req)
		if w.Code != want {
			t.Fatalf("%s returned %d, want %d: %s", path, w.Code, want, w.Body)
		}
		if want == http.StatusOK {
			var response struct {
				Head         protocol.Head
				ResultHeader protocol.ResultHeader
				Record       []byte
			}
			expected, err := s.node.Records().InstalledHeadAt(1)
			if err != nil || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Head != expected || response.ResultHeader.Height != 1 || len(response.Record) != 0 {
				t.Fatalf("wrong installed header %v %v", response.Head, err)
			}
		}
	}
}
