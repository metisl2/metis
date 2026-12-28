package prepared

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testda"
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
	schedule, err := protocol.NewSchedule(protocol.ProtocolV1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	p, err := a.Collect(t.Context(), record.Open.Parent, da.SettlementTarget{}, schedule, da.CollectionPolicy{Opening: testda.PublishedOpening, Through: 1, MaxWait: time.Minute}, func(context.Context, uint64) ([]byte, error) { return raw, nil })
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
		path := part
		if part != "published-opening" {
			path = "heights/1/" + part
		}
		req := httptest.NewRequestWithContext(t.Context(), "GET", "/prover/batches/"+p.ID.Hex()+"/"+path, nil)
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
	get("invalid-candidate", "Bearer "+token, "", 404)
	auth := "Bearer " + token
	get("published-opening", "", "", 401)
	get("published-opening", "Bearer wrong", "", 401)
	var opening genesis.PublishedOpening
	if err := json.Unmarshal(get("published-opening", auth, "", 200), &opening); err != nil {
		t.Fatal(err)
	}
	if err := opening.Verify(p.Manifest.NetworkInstanceID, p.Parent.ConsensusRoot); err != nil {
		t.Fatal(err)
	}
	public, err := json.Marshal(p)
	if err != nil || bytes.Contains(public, []byte(opening.Proof.String())) || bytes.Contains(public, []byte("ParentPublishedAnchorRoot")) {
		t.Fatal("private input in public Prepared", err)
	}
	replayRaw := get("replay", auth, "", 200)
	if !bytes.Equal(get("replay", auth, "bytes=8-15", 206), replayRaw[8:16]) {
		t.Fatal("incorrect resumed bytes")
	}
	projection, err := protocol.DecodePublicReplay(replayRaw)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := projection.OpenNative(nil)
	if err != nil {
		t.Fatal(err)
	}
	var sidecar protocol.SignatureSidecar
	if err := protocol.UnmarshalSSZ(&sidecar, get("signature", auth, "", 200)); err != nil {
		t.Fatal(err)
	}
	hash, err := protocol.HashPublicRecord(1, replayRaw)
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

type unavailableInput struct {
	*da.Archive
	err error
}

func (a unavailableInput) PreparedInput(common.Hash, uint64, da.ProverInputKind) ([]byte, error) {
	return nil, a.err
}

func TestPreparedInvalidCandidateEndpoint(t *testing.T) {
	raw := testarchive.Records(t, "../../spec/testvectors/requests/TestInvalidTransactionA.json")[0]
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	schedule, err := protocol.NewSchedule(protocol.ProtocolV1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	p, err := a.Collect(t.Context(), r.Open.Parent, da.SettlementTarget{}, schedule, da.CollectionPolicy{Opening: testda.PublishedOpening, Through: 1, MaxWait: time.Minute}, func(context.Context, uint64) ([]byte, error) { return raw, nil })
	if err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("a", 32)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(reader proverInputs, h, auth string, status int) {
		t.Helper()
		mux := http.NewServeMux()
		if err := registerProverInputs(mux, reader, file); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(t.Context(), "GET", "/prover/batches/"+p.ID.Hex()+"/heights/"+h+"/invalid-candidate", nil)
		req.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != status || status == 200 && (!bytes.Equal(w.Body.Bytes(), r.OriginalInput) || w.Header().Get("Cache-Control") != "private") || status != 200 && bytes.Contains(w.Body.Bytes(), r.OriginalInput) {
			t.Fatalf("expected status %d and exact private response, got %d size %d", status, w.Code, w.Body.Len())
		}
	}
	auth := "Bearer " + token
	check(a, "1", "", 401)
	check(a, "1", auth, 200)
	check(a, "2", auth, 404)
	check(unavailableInput{a, da.ErrPreparedInputReleased}, "1", auth, 410)
	check(unavailableInput{a, os.ErrNotExist}, "1", auth, 503)
}
