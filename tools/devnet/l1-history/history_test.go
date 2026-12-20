package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/l1source"
)

func TestCaptureRequiresPositiveCount(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "archive")
	err := runHistory(t.Context(), io.Discard, historyOptions{archive: archive, interval: time.Second})
	if err == nil || err.Error() != "test capture requires a positive --count" {
		t.Fatalf("unexpected capture result: %v", err)
	}
	if _, err := os.Stat(archive); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid capture touched archive: %v", err)
	}
}

func TestArchivedFinality(t *testing.T) {
	source := t.TempDir()
	testarchive.Extract(t, "../../../spec/testvectors/source-history.tar.gz", source, "authority.json", "evidence.json", "1.history.json", "2.history.json")
	auth, err := jsonfile.Read[l1source.Authority](filepath.Join(source, "authority.json"))
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := jsonfile.Read[l1source.Evidence](filepath.Join(source, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	genesis, err := l1source.Authenticate(auth, evidence)
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "archive[1]")
	exported := filepath.Join(t.TempDir(), "export")
	first := filepath.Join(source, "1.history.json")
	second := filepath.Join(source, "2.history.json")
	if err := fixtureHistory(archive, auth, false, func(store *l1source.Archive) error {
		return l1sync.ImportHistory(t.Context(), store, source, true, []string{first, second})
	}); err != nil {
		t.Fatal(err)
	}
	if err := fixtureHistory(archive, auth, true, func(store *l1source.Archive) error {
		if err := l1sync.ExportHistory(t.Context(), io.Discard, store, auth, "", 0); err != nil {
			return err
		}
		return l1sync.ExportHistory(t.Context(), io.Discard, store, auth, exported, 2)
	}); err != nil {
		t.Fatal(err)
	}
	tip := genesis
	for index := 1; index <= 2; index++ {
		h, err := jsonfile.Read[l1source.History](filepath.Join(exported, fmt.Sprintf("%06d.history.json", index)))
		if err != nil {
			t.Fatal(err)
		}
		tip, err = h.Successor(auth, tip)
		if err != nil {
			t.Fatal(err)
		}
	}
	if tip.Number != 95 {
		t.Fatalf("unexpected exported execution end %d", tip.Number)
	}
}

func TestOfferBeforeCollection(t *testing.T) {
	source := t.TempDir()
	testarchive.Extract(t, "../../../spec/testvectors/source-history.tar.gz", source, "authority.json", "evidence.json", "1.history.json")
	archive := t.TempDir()
	path := filepath.Join(source, "1.history.json")
	auth, err := jsonfile.Read[l1source.Authority](filepath.Join(source, "authority.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := fixtureHistory(archive, auth, false, func(store *l1source.Archive) error {
		return l1sync.OfferHistory(store, auth, source, path)
	}); err != nil {
		t.Fatal(err)
	}
	parentEvidence, err := jsonfile.Read[l1source.Evidence](filepath.Join(source, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	history, err := jsonfile.Read[l1source.History](path)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := l1source.Authenticate(auth, parentEvidence)
	if err != nil {
		t.Fatal(err)
	}
	target, err := history.Successor(auth, parent)
	if err != nil {
		t.Fatal(err)
	}
	parentRoot, err := genesis.AnchorRoot(parent, auth)
	if err != nil {
		t.Fatal(err)
	}
	targetRoot, err := genesis.AnchorRoot(target, auth)
	if err != nil {
		t.Fatal(err)
	}
	db, err := pebble.New(archive, 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if ok, err := l1source.NewArchive(db, auth).HasWitness(parentRoot, targetRoot); err != nil || !ok {
		t.Fatalf("missing offered witness: %v", err)
	}
}

func TestRetainedBeaconObservation(t *testing.T) {
	data, err := exec.CommandContext(t.Context(), "gzip", "-dc", "../../../spec/testvectors/gloas-inherit.json.gz").Output()
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		l1source.Evidence
		Authority              l1source.Authority
		Parent, Child, Sibling json.RawMessage
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(v.Parent, &v.Light); err != nil {
		t.Fatal(err)
	}
	source, archive := t.TempDir(), t.TempDir()
	write := func(name string, input json.RawMessage) {
		if err := os.WriteFile(filepath.Join(source, name), input, 0600); err != nil {
			t.Fatal(err)
		}
	}
	authority, err := json.Marshal(v.Authority)
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(v.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	write("authority.json", authority)
	write("evidence.json", input)

	// Stop the first collector on its next poll, after the observation is durable.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var polls atomic.Int32
	beacon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		switch {
		case strings.Contains(r.URL.Path, "/bootstrap/"):
			err = json.NewEncoder(w).Encode(v.Bootstrap)
		case strings.HasSuffix(r.URL.Path, "/finality_update"):
			switch polls.Add(1) {
			case 1:
				_, err = w.Write(v.Child)
			case 2:
				cancel()
				// Wait for the client to disconnect so an empty 200 response can't race cancellation.
				<-r.Context().Done()
			default:
				_, err = w.Write(v.Sibling)
			}
		default:
			t.Errorf("unexpected Beacon request %s", r.URL.Path)
		}
		if err != nil {
			t.Error(err)
		}
	}))
	defer beacon.Close()
	el := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		header := v.Header
		switch req.Method {
		case "eth_getBlockByHash":
		case "eth_getBlockByNumber":
			header = v.ExecutionGenesis
		default:
			t.Errorf("unexpected EL request %s", req.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(struct {
			Version string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Result  *types.Header   `json:"result"`
		}{"2.0", req.ID, header}); err != nil {
			t.Error(err)
		}
	}))
	defer el.Close()
	references, err := json.Marshal(map[string]string{"bn0": beacon.URL, "el0": el.URL, "bn1": beacon.URL + "/reference", "el1": el.URL + "/reference"})
	if err != nil {
		t.Fatal(err)
	}
	write("references.json", references)
	o := historyOptions{source: source, archive: archive, references: filepath.Join(source, "references.json"), count: 1, interval: time.Millisecond, seed: true}
	if err := runHistory(ctx, io.Discard, o); !errors.Is(err, context.Canceled) {
		t.Fatalf("first collector: %v", err)
	}
	db, err := pebble.New(archive, 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	count, err := l1source.NewArchive(db, v.Authority).Count()
	if err = errors.Join(err, db.Close()); err != nil || count != 0 {
		t.Fatalf("Beacon-only observation changed the durable UPDATE count to %d: %v", count, err)
	}
	if err := runHistory(t.Context(), io.Discard, o); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatalf("conflicting sibling after restart: %v", err)
	}
	if err := fixtureHistory(archive, v.Authority, true, func(store *l1source.Archive) error {
		return l1sync.ExportHistory(t.Context(), io.Discard, store, v.Authority, "", 0)
	}); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("lost durable halt", err)
	}
}

func fixtureHistory(dir string, auth l1source.Authority, readOnly bool, use func(*l1source.Archive) error) (err error) {
	db, err := pebble.New(dir, 16, 16, "", readOnly)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	return use(l1source.NewArchive(db, auth))
}
