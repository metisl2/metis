// Package prepared serves Prepared DA and private Prover Inputs.
package prepared

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
)

func Serve(ctx context.Context, a *da.Archive, addr, proverTokenFile string, output io.Writer) error {
	return ServeOnline(ctx, a, addr, proverTokenFile, output, nil)
}

func ServeOnline(ctx context.Context, a *da.Archive, addr, proverTokenFile string, output io.Writer, live *Live) error {
	mux := http.NewServeMux()
	reader := live
	if reader == nil {
		reader = NewLive(a)
	}
	if live != nil {
		mux.HandleFunc("GET /batches/selected", live.serve)
		mux.HandleFunc("GET /builder/status", func(w http.ResponseWriter, _ *http.Request) {
			active, err := a.ActiveCollection()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(struct {
				Health
				Collection *da.CollectionStatus `json:",omitempty"`
			}{live.Health(), active})
		})
	}
	if err := registerProverInputs(mux, a, proverTokenFile); err != nil {
		return err
	}
	mux.HandleFunc("GET /batches", func(w http.ResponseWriter, r *http.Request) {
		var after uint64
		if value := r.URL.Query().Get("after"); value != "" {
			var err error
			after, err = strconv.ParseUint(value, 10, 64)
			if err != nil {
				http.Error(w, "invalid cursor", 400)
				return
			}
		}
		ids, err := a.List(after)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		_ = json.NewEncoder(w).Encode(ids)
	})
	mux.HandleFunc("GET /batches/{id}", func(w http.ResponseWriter, r *http.Request) {
		var id common.Hash
		if err := id.UnmarshalText([]byte(r.PathValue("id"))); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		p, err := reader.Manifest(r.Context(), id)
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		_ = json.NewEncoder(w).Encode(p)
	})
	mux.HandleFunc("GET /batches/{id}/blobs/{index}", func(w http.ResponseWriter, r *http.Request) {
		var id common.Hash
		i, err := strconv.ParseUint(r.PathValue("index"), 10, 32)
		if err != nil || id.UnmarshalText([]byte(r.PathValue("id"))) != nil {
			http.Error(w, "invalid blob reference", 400)
			return
		}
		b, err := reader.BlobBytes(r.Context(), id, int(i))
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(b)
	})
	return serveHTTP(ctx, mux, addr, output, live)
}

func serveHTTP(ctx context.Context, mux *http.ServeMux, addr string, output io.Writer, live *Live) error {
	s := http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second}
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	if live != nil {
		live.apiRunning()
	}
	if _, err = fmt.Fprintln(output, ln.Addr()); err != nil {
		_ = ln.Close()
		return err
	}
	shutdown := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		shutdown <- s.Shutdown(context.WithoutCancel(ctx))
	})
	err = s.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	if stop() {
		err = errors.Join(err, s.Shutdown(context.WithoutCancel(ctx)))
	} else {
		err = errors.Join(err, <-shutdown)
	}
	return err
}
