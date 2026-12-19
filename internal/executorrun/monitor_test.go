package executorrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
)

func TestExecutionStartupFailureReported(t *testing.T) {
	file := filepath.Join(t.TempDir(), "service.json")
	if err := os.WriteFile(file, []byte(`{"Proof":{},"Execution":{"Config":"missing-worker-config"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	err := Run(t.Context(), io.Discard, &diagnostics, file, "", time.Second, time.Minute, false)
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(diagnostics.String(), "execution service stopped") {
		t.Fatal(err, diagnostics.String())
	}
}

func TestProofMonitorReportsChangedStoreBinding(t *testing.T) {
	dir := t.TempDir()
	testarchive.Extract(t, "../../spec/testvectors/source-history.tar.gz", dir, "manifest.json", "authority.json", "evidence.json", "commitments.json", "execution.l2state")
	c := proofConfig{
		Database: filepath.Join(dir, "index"), Inbox: filepath.Join(dir, "inbox"),
		Network: dir, Contracts: "../../contracts/out", RPC: "http://localhost",
		Stores: replicas{Region: "us-east-1", Endpoints: [2]string{"http://origin", "http://mirror"}, Buckets: [2]string{"proofs", "proofs"}},
	}
	_, ledger, err := c.Stores.open(t.Context(), c.Database)
	if err != nil {
		t.Fatal(err)
	}
	if err = ledger.Close(); err != nil {
		t.Fatal(err)
	}
	c.EvidenceWork = dir
	if err := runProofService(t.Context(), c, time.Second, true); err == nil || !strings.Contains(err.Error(), "missing Genesis bridge configuration") {
		t.Fatalf("proof worker started without a bridge: %v", err)
	}
	c.Stores.Endpoints[0] = "http://different-origin"
	err = runProofService(t.Context(), c, time.Second, true)
	if err == nil || !strings.Contains(err.Error(), "publication ledger belongs to different stores") {
		t.Fatalf("changed store binding: %v", err)
	}
	status, err := jsonfile.Read[proofMonitor](c.Database + ".status.json")
	if err != nil || status.LastError != "publication ledger belongs to different stores" {
		t.Fatalf("missing store binding failure in status: %q, %v", status.LastError, err)
	}
}

func TestProofMonitorPublishesWholeCycles(t *testing.T) {
	c := proofConfig{Database: filepath.Join(t.TempDir(), "index")}
	db, err := indexer.Open(c.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var monitor proofMonitor
	monitor.synced()
	fail := errors.New("archive unavailable")
	if err = monitor.write(c, db, fail); err != nil {
		t.Fatal(err)
	}
	path := c.Database + ".status.json"
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	if err = monitor.write(c, db, nil); err != nil {
		t.Fatal(err)
	}
	previous, err := old.Stat()
	if err != nil {
		t.Fatal(err)
	}
	current, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(previous, current) {
		t.Fatal("status modified in place")
	}
	var before proofMonitor
	if err = json.NewDecoder(old).Decode(&before); err != nil {
		t.Fatal(err)
	}
	after, err := jsonfile.Read[proofMonitor](path)
	if err != nil {
		t.Fatal(err)
	}
	if before.LastError != fail.Error() || after.LastError != "" || before.LastSuccessfulSync == nil || after.LastSuccessfulSync == nil || !before.LastSuccessfulSync.Equal(*after.LastSuccessfulSync) || after.UpdatedAt.Before(before.UpdatedAt) || after.DiskBytes == 0 {
		t.Fatal(before, after)
	}
}

func TestStalledPrimaryDoesNotSuppressPublicationIntake(t *testing.T) {
	release := make(chan struct{})
	source := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer source.Close()
	defer close(release)
	dir := t.TempDir()
	c := proofConfig{Database: filepath.Join(dir, "index"), Inbox: filepath.Join(dir, "inbox"), RPC: source.URL, workTimeout: time.Second}
	if err := os.Mkdir(c.Inbox, 0700); err != nil {
		t.Fatal(err)
	}
	// The malformed notification must be diagnosed even while the source stalls.
	if err := os.WriteFile(filepath.Join(c.Inbox, "queued.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	x, err := indexer.Open(c.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	ledger, err := pebble.Open(filepath.Join(dir, "ledger"), &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ledger.Close() }()
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	m := proofMonitor{}
	err = runPublication(ctx, c, x, ledger, nil, [2]publication.Store{}, &m, time.Second, true)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "publication intake queued.json") || ctx.Err() != nil || m.LastSuccessfulSync != nil {
		t.Fatalf("stalled source suppressed intake or advanced success time: %v", err)
	}

	// In continuous mode the archive worker must keep polling even while
	// the primary request is still outstanding.
	c.workTimeout = time.Minute
	c.StatusFile = filepath.Join(dir, "continuous.json")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() {
		done <- runPublication(ctx, c, x, ledger, nil, [2]publication.Store{}, &proofMonitor{}, 10*time.Millisecond, false)
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for _, name := range []string{"queued.json", "second.json"} {
		if name == "second.json" {
			if err := os.Rename(filepath.Join(c.Inbox, "queued.json"), filepath.Join(c.Inbox, name)); err != nil {
				t.Fatal(err)
			}
		}
		for {
			status, err := jsonfile.Read[proofMonitor](c.StatusFile)
			if err == nil && strings.Contains(status.LastError, "publication intake "+name) {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("stalled source blocked %s: %s, %v", name, status.LastError, err)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
}
