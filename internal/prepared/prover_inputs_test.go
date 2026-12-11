package prepared

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

func TestPreparedProverInputs(t *testing.T) {
	raw, err := os.ReadFile("../../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, err := jsonfile.Read[struct{ BlockDomain common.Hash }]("../../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	a, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	p, err := a.Collect(t.Context(), record.Open.Parent, da.SettlementTarget{}, protocol.BlockIDDomain(f.BlockDomain), da.CollectionPolicy{Through: 1, MaxWait: time.Minute}, func(context.Context, uint64) ([]byte, error) { return raw, nil })
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	path := filepath.Join(t.TempDir(), "token")
	token := strings.Repeat("a", 32)
	if err := os.WriteFile(path, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	if err := registerProverInputs(mux, a, path); err != nil {
		t.Fatal(err)
	}
	get := func(part, auth, span string, want int) []byte {
		req := httptest.NewRequestWithContext(t.Context(), "GET", "/prover/batches/"+p.ID.Hex()+"/heights/1/"+part, nil)
		req.Header.Set("Authorization", auth)
		req.Header.Set("Range", span)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s: HTTP %d: %s", part, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	get("signature", "", "", 401)
	auth := "Bearer " + token
	replayRaw := get("replay", auth, "", 200)
	if !bytes.Equal(get("replay", auth, "bytes=8-15", 206), replayRaw[8:16]) {
		t.Fatal("incorrect resumed bytes")
	}
	var replay protocol.ReplayRecord
	if err := protocol.UnmarshalSSZ(&replay, replayRaw); err != nil {
		t.Fatal(err)
	}
	var sidecar protocol.SignatureSidecar
	if err := protocol.UnmarshalSSZ(&sidecar, get("signature", auth, "", 200)); err != nil {
		t.Fatal(err)
	}
	hash, err := protocol.ReplayRecordHash(1, replayRaw)
	if err != nil || sidecar.RecordHash != hash {
		t.Fatal("signature witness identity", err)
	}
	var keys []protocol.SigningKey
	if err := protocol.UnmarshalSSZ(&keys, get("signer-keys", auth, "", 200)); err != nil {
		t.Fatal(err)
	}
	recovered, err := replay.WithWitnesses(sidecar.Signatures, keys, sidecar.KeyRevealWitnesses)
	if err != nil {
		t.Fatal(err)
	}
	got, err := protocol.MarshalSSZ(recovered)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatal("frozen witness round trip", err)
	}
}
