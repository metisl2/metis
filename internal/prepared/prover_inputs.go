package prepared

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
)

type proverInputs interface {
	PreparedOpening(common.Hash) (genesis.PublishedOpening, error)
	PreparedInput(common.Hash, uint64, da.ProverInputKind) ([]byte, error)
}

// registerProverInputs enables private immutable reads from Prepared batches.
// A worker needs the operator credential in addition to a BatchID.
func registerProverInputs(mux *http.ServeMux, archive proverInputs, tokenFile string) error {
	if tokenFile == "" {
		return nil
	}
	secret, err := os.ReadFile(tokenFile) // #nosec G304 -- local credential file selected by the operator.
	if err != nil {
		return err
	}
	token := bytes.TrimSpace(secret)
	if len(token) < 32 || bytes.ContainsAny(token, " \t\r\n") {
		return errors.New("prover bearer token must contain at least 32 non-whitespace bytes")
	}
	const maxConcurrentWitnessReads = 8
	parts := make(map[string]da.ProverInputKind)
	for _, kind := range []da.ProverInputKind{da.ReplayInput, da.SignatureInput, da.SignerKeysInput, da.InvalidCandidateInput} {
		parts[kind.Part()] = kind
	}
	slots := make(chan struct{}, maxConcurrentWitnessReads)
	serve := func(w http.ResponseWriter, r *http.Request) {
		presented, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare(token, []byte(presented)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var id common.Hash
		part := r.PathValue("part")
		var h uint64
		var err error
		if part != "" {
			h, err = strconv.ParseUint(r.PathValue("height"), 10, 64)
		}
		if id.UnmarshalText([]byte(r.PathValue("id"))) != nil || err != nil || part != "" && (h == 0 || parts[part] == 0) {
			http.Error(w, "invalid prover input reference", http.StatusBadRequest)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			http.Error(w, "prover input reads busy", http.StatusServiceUnavailable)
			return
		}
		var data []byte
		if part == "" {
			var opening genesis.PublishedOpening
			opening, err = archive.PreparedOpening(id)
			if err == nil {
				data, err = json.Marshal(opening)
			}
		} else {
			data, err = archive.PreparedInput(id, h, parts[part])
		}
		switch {
		case errors.Is(err, da.ErrPreparedInputReleased):
			http.Error(w, err.Error(), http.StatusGone)
			return
		case errors.Is(err, da.ErrPreparedInputNotFound):
			http.NotFound(w, r)
			return
		case err != nil:
			http.Error(w, "frozen witness unavailable", http.StatusServiceUnavailable)
			return
		}
		if part == "" {
			w.Header().Set("Content-Type", "application/json")
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		w.Header().Set("Cache-Control", "private")
		http.ServeContent(w, r, part, time.Time{}, bytes.NewReader(data))
	}
	mux.HandleFunc("GET /prover/batches/{id}/heights/{height}/{part}", serve)
	mux.HandleFunc("GET /prover/batches/{id}/published-opening", serve)
	return nil
}
