package noderun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func AdminURL(dir string) (string, error) {
	c, err := jsonfile.Read[MemberFile](filepath.Join(dir, "network.json"))
	if err != nil {
		return "", err
	}
	key, err := networkKey(dir, false)
	if err != nil {
		return "", err
	}
	id, err := peer.IDFromPrivateKey(key)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("http://127.0.0.1:%d/node/%s", c.AdminPort, id), nil
}

func (s *service) adminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(os.Getpid())
	})
	mux.HandleFunc("GET /status", s.nodeStatus)
	mux.HandleFunc("GET /public", s.publicStatus)
	metrics := s.metrics
	metrics.Registry.MustRegister(nodeCollector{s, metrics})
	mux.Handle("GET /metrics", promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{}))
	pins := http.NewCrossOriginProtection().Handler(http.HandlerFunc(s.signaturePin))
	mux.Handle("PUT /signature-pins/{owner}/{from}/{to}", pins)
	mux.Handle("DELETE /signature-pins/{owner}", pins)
	mux.HandleFunc("GET /signature-coverage/{commitment}", archiveCoverage(s, (*node.History).SignatureArchiveReceipt))
	mux.HandleFunc("GET /history-coverage/{commitment}", archiveCoverage(s, (*node.History).HistoryArchiveReceipt))
	mux.Handle("POST /prune-signatures", http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A complete archive recovery can exceed the normal small-response deadline.
		if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := s.runSignatureMaintenance(r.Context(), true); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		progress, err := s.node.History().SignatureProgress()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(progress)
	})))
	mux.Handle("POST /prune/{from}/{to}", http.NewCrossOriginProtection().Handler(http.HandlerFunc(s.prune)))
	mux.HandleFunc("GET /background", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(s.host.BackgroundUsage()) })
	mux.HandleFunc("GET /head", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(s.node.History().Head())
	})
	mux.HandleFunc("GET /committed/{height}", s.committed)
	mux.HandleFunc("GET /archive/{height}", s.exportArchive)
	// Bind CLI requests to the directory's peer identity when a local port is reused.
	s.mu.Lock()
	s.refreshHistoryRanges()
	s.mu.Unlock()
	local := http.NewServeMux()
	prefix := "/node/" + s.host.ID().String()
	local.Handle(prefix+"/", http.StripPrefix(prefix, mux))
	local.Handle("/node/", http.NotFoundHandler())
	local.Handle("/", mux)
	return local
}

func (s *service) serveAdmin(ctx context.Context, port int) (func(), error) {
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, err
	}
	return serveAdminHTTP(ctx, ln, s.adminHandler()), nil
}

func serveAdminHTTP(ctx context.Context, ln net.Listener, handler http.Handler) func() {
	// Close disconnects clients but cannot interrupt local compaction.
	// StateNew runs in the accept loop, which Shutdown joins before Wait.
	var clients sync.WaitGroup
	httpd := http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      20 * time.Second,
		ConnState: func(_ net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				clients.Add(1)
			case http.StateClosed, http.StateHijacked:
				clients.Done()
			}
		},
	}
	go func() {
		if err := httpd.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			telemetry.Log(ctx, slog.LevelError, "admin server stopped unexpectedly")
		}
	}()
	return func() {
		shutdown, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer stop()
		if err := httpd.Shutdown(shutdown); err != nil {
			_ = httpd.Close()
		}
		clients.Wait()
	}
}

func (s *service) publicStatus(w http.ResponseWriter, r *http.Request) {
	if s.events == nil {
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	peers := 0
	if s.mesh != nil {
		peers = len(s.mesh.Transactions.ListPeers())
	}
	_ = json.NewEncoder(w).Encode(struct {
		publicEvidence
		ID   string
		Mesh int
	}{s.evidence, s.host.ID().String(), peers})
}

func (s *service) exportArchive(w http.ResponseWriter, r *http.Request) {
	height, err := strconv.ParseUint(r.PathValue("height"), 10, 64)
	if err != nil {
		http.Error(w, "invalid height", 400)
		return
	}
	// Hold the same read generation as historical RPC while copying the
	// native evidence. A slow HTTP client never delays reclamation.
	release, err := s.pin(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	archive, err := s.node.History().ExportArchive(r.Context(), height)
	release()
	if err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	_ = json.NewEncoder(w).Encode(archive)
}

func (s *service) committed(w http.ResponseWriter, r *http.Request) {
	height, err := strconv.ParseUint(r.PathValue("height"), 10, 64)
	if err != nil {
		http.Error(w, "invalid height", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	if height > s.node.Head().H {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	form := r.URL.Query().Get("form")
	if form == "opening" && height < s.node.History().StateAnchor().H {
		s.mu.Unlock()
		http.Error(w, "Published opening predates retained state", http.StatusGone)
		return
	}
	records := s.node.Records()
	// The builder checks network identity even when retained history starts at a snapshot.
	head := records.GenesisHead()
	if height != 0 {
		head, err = records.InstalledHeadAt(height)
	}
	if err == nil && form == "opening" {
		opening, err := s.node.History().PublishedOpening(r.Context(), head)
		s.mu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", "private")
		_ = json.NewEncoder(w).Encode(struct {
			Head    protocol.Head
			Opening genesis.PublishedOpening
		}{head, opening})
		return
	}
	if err == nil && form == "anchor" {
		var plan common.Hash
		if height == 0 || plan.UnmarshalText([]byte(r.URL.Query().Get("plan"))) != nil {
			s.mu.Unlock()
			http.Error(w, "invalid publication request", http.StatusBadRequest)
			return
		}
		raw, err := s.node.History().PublicationAnchor(r.Context(), height, plan)
		s.mu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if raw == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(raw)
		return
	}
	var el *types.Header
	var record []byte
	var resultHeader *protocol.ResultHeader
	if err == nil && height != 0 {
		if form == "header" {
			var header protocol.ResultHeader
			header, err = s.node.InstalledResultHeader(height)
			resultHeader = &header
		} else {
			record, err = records.InstalledRecord(height)
			if errors.Is(err, storage.ErrSignedRecordUnavailable) {
				// Proof-based catch-up can populate signatures later. Only a
				// durable retirement cursor establishes a permanent gap.
				progress, readErr := s.node.History().SignatureProgress()
				if readErr != nil {
					err = readErr
				} else if height <= progress.Through {
					s.mu.Unlock()
					http.Error(w, "signed record retired", http.StatusGone)
					return
				}
			}
		}
		el = s.node.GetHeaderByHash(head.ExecutionHash)
		if el == nil {
			err = storage.ErrInstalledHeaderUnavailable
		}
	}
	s.mu.Unlock()
	if errors.Is(err, storage.ErrInstalledHeaderUnavailable) || errors.Is(err, storage.ErrSignedRecordUnavailable) {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(struct {
		Head            protocol.Head
		Record          []byte
		ExecutionHeader *types.Header
		ResultHeader    *protocol.ResultHeader `json:",omitempty"`
	}{head, record, el, resultHeader})
}

func (s *service) signaturePin(w http.ResponseWriter, r *http.Request) {
	var owner common.Hash
	if err := owner.UnmarshalText([]byte(r.PathValue("owner"))); err != nil || owner == (common.Hash{}) {
		http.Error(w, "invalid pin owner", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	if r.Method == http.MethodDelete {
		err = s.node.ReleaseSignaturePin(owner)
	} else {
		from, e1 := strconv.ParseUint(r.PathValue("from"), 10, 64)
		to, e2 := strconv.ParseUint(r.PathValue("to"), 10, 64)
		if e1 != nil || e2 != nil {
			http.Error(w, "invalid pin range", http.StatusBadRequest)
			return
		}
		err = s.node.PinSignatureRange(owner, from, to)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Resolve both kinds of receipt from a current read view on each request.
func archiveCoverage[T any](s *service, receiptFor func(*node.History, common.Hash) (*T, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var id common.Hash
		if err := id.UnmarshalText([]byte(r.PathValue("commitment"))); err != nil {
			http.Error(w, "invalid BatchCommitment", http.StatusBadRequest)
			return
		}
		receipt, err := receiptFor(s.node.History(), id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if receipt == nil {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(receipt)
	}
}
