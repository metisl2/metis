package prepared

import (
	"bytes"
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
)

// registerProverInputs enables private immutable reads from Prepared batches.
// A worker needs the operator credential in addition to a BatchID.
func registerProverInputs(mux *http.ServeMux, archive *da.Archive, tokenFile string) error {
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
	parts := map[string]da.ProverInputKind{"replay": da.ReplayInput, "signature": da.SignatureInput, "signer-keys": da.SignerKeysInput}
	slots := make(chan struct{}, maxConcurrentWitnessReads)
	mux.HandleFunc("GET /prover/batches/{id}/heights/{height}/{part}", func(w http.ResponseWriter, r *http.Request) {
		presented, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare(token, []byte(presented)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var id common.Hash
		h, err := strconv.ParseUint(r.PathValue("height"), 10, 64)
		part := r.PathValue("part")
		kind := parts[part]
		if err != nil || h == 0 || id.UnmarshalText([]byte(r.PathValue("id"))) != nil || kind == 0 {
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
		data, err := archive.PreparedInput(id, h, kind)
		if err != nil {
			if errors.Is(err, da.ErrPreparedInputReleased) {
				http.Error(w, err.Error(), http.StatusGone)
			} else if errors.Is(err, da.ErrPreparedInputNotFound) {
				http.NotFound(w, r)
			} else {
				http.Error(w, "frozen witness unavailable", http.StatusServiceUnavailable)
			}
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "private")
		http.ServeContent(w, r, part, time.Time{}, bytes.NewReader(data))
	})
	return nil
}
