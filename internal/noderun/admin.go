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
	query := r.URL.Query()
	form := query.Get("form")
	data, status, detail := s.readCommitted(r.Context(), height, form, query.Get("plan"))
	if status == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	if status != http.StatusOK {
		http.Error(w, detail, status)
		return
	}
	switch form {
	case "opening":
		w.Header().Set("Cache-Control", "private")
		_ = json.NewEncoder(w).Encode(struct {
			Head    protocol.Head
			Opening genesis.PublishedOpening
		}{data.head, data.opening})
	case "anchor":
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data.anchor)
	default:
		_ = json.NewEncoder(w).Encode(struct {
			Head            protocol.Head
			Record          []byte
			ExecutionHeader *types.Header
			ResultHeader    *protocol.ResultHeader `json:",omitempty"`
		}{data.head, data.record, data.execution, data.header})
	}
}

type committedData struct {
	head      protocol.Head
	opening   genesis.PublishedOpening
	anchor    []byte
	record    []byte
	execution *types.Header
	header    *protocol.ResultHeader
}

// Read the head and its requested material in one generation. Release the
// service lock before encoding a response or writing to the HTTP client.
func (s *service) readCommitted(ctx context.Context, height uint64, form, planText string) (committedData, int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var data committedData
	if height > s.node.Head().H {
		return data, http.StatusNotFound, ""
	}
	if form == "opening" && height < s.node.History().StateAnchor().H {
		return data, http.StatusGone, "Published opening predates retained state"
	}
	// The builder checks network identity even when retained history starts at a snapshot.
	records := s.node.Records()
	data.head = records.GenesisHead()
	var err error
	if height != 0 {
		data.head, err = records.InstalledHeadAt(height)
		if err != nil {
			return data, committedErrorStatus(err), err.Error()
		}
	}
	switch form {
	case "opening":
		data.opening, err = s.node.History().PublishedOpening(ctx, data.head)
	case "anchor":
		var plan common.Hash
		if height == 0 || plan.UnmarshalText([]byte(planText)) != nil {
			return data, http.StatusBadRequest, "invalid publication request"
		}
		data.anchor, err = s.node.History().PublicationAnchor(ctx, height, plan)
		if err == nil && data.anchor == nil {
			return data, http.StatusNotFound, ""
		}
	default:
		if height != 0 {
			status, detail := s.readCommittedRecord(height, form == "header", &data)
			return data, status, detail
		}
	}
	if err != nil {
		return data, http.StatusInternalServerError, err.Error()
	}
	return data, http.StatusOK, ""
}

// Caller holds s.mu.
func (s *service) readCommittedRecord(height uint64, headerOnly bool, data *committedData) (int, string) {
	var err error
	if headerOnly {
		var header protocol.ResultHeader
		header, err = s.node.InstalledResultHeader(height)
		data.header = &header
	} else {
		data.record, err = s.node.Records().InstalledRecord(height)
		if errors.Is(err, storage.ErrSignedRecordUnavailable) {
			// Proof-based catch-up can populate signatures later. Only a
			// durable retirement cursor establishes a permanent gap.
			progress, readErr := s.node.History().SignatureProgress()
			if readErr != nil {
				err = readErr
			} else if height <= progress.Through {
				return http.StatusGone, "signed record retired"
			}
		}
	}
	data.execution = s.node.GetHeaderByHash(data.head.ExecutionHash)
	if data.execution == nil {
		err = storage.ErrInstalledHeaderUnavailable
	}
	if err != nil {
		return committedErrorStatus(err), err.Error()
	}
	return http.StatusOK, ""
}

func committedErrorStatus(err error) int {
	if errors.Is(err, storage.ErrInstalledHeaderUnavailable) || errors.Is(err, storage.ErrSignedRecordUnavailable) {
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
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
