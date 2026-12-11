package executorrun

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source/checkpoint"
	metisnode "github.com/metisl2/metis/node"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

// Exercise the actual retained Accepted evidence and two independent installed nodes.
func TestAcceptedAbovePrimary(t *testing.T) {
	work := os.Getenv("METIS_INDEX_ACCEPTED")
	if work == "" {
		t.Skip("requires fresh bridge archive and finalized Accepted evidence")
	}
	artifacts := os.Getenv("METIS_INDEX_CONTRACTS")
	if artifacts == "" {
		artifacts = "../../contracts/out"
	}
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), artifacts)
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(work, "accepted-finality", "*.evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	var d readyEvidence
	var target checkpoint.VerifiedAccepted
	for _, p := range files {
		names := strings.Split(filepath.Base(p), ".")
		data, err := jsonfile.Read[struct{ Height uint64 }](p)
		if err != nil {
			t.Fatal(err)
		}
		next := readyEvidence{AcceptedID: common.HexToHash(names[0]), Checkpoint: common.HexToHash(names[1]), Height: data.Height}
		got, err := verifyDemandPostAnchor(work, image, next)
		if err != nil {
			t.Fatal(err)
		}
		if got.Outbox.Count > 0 && got.H > d.Height {
			d, target = next, got
		}
	}
	if target.H == 0 {
		t.Fatal("missing nonempty Accepted record")
	}
	bad := d
	bad.Height++
	if _, err = verifyDemandPostAnchor(work, image, bad); err == nil {
		t.Fatal("accepted wrong notification height")
	}
	start := func(dir string) (*gethrpc.Client, string) {
		n, err := metisnode.OpenNode(dir, image)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = n.Close() })
		pool, err := txpool.New(n.InstalledView, common.Address{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		server, err := metisrpc.NewServer(n.InstalledView, pool, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(server.Stop)
		client := gethrpc.DialInProc(server)
		t.Cleanup(client.Close)
		httpServer := httptest.NewServer(server)
		t.Cleanup(httpServer.Close)
		return client, httpServer.URL
	}
	base := t.TempDir()
	if err = image.Install(base); err != nil {
		t.Fatal(err)
	}
	primary, primaryURL := start(base)
	archive, archiveURL := start(filepath.Join(work, "producer"))
	x, err := indexer.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	initial, err := x.Sync(t.Context(), image, primary, archive)
	if err != nil || initial.Head.H != 0 {
		t.Fatal(initial.Head.H, err)
	}
	wrong := target
	wrong.BlockID[0] ^= 1
	if _, err = x.SyncAccepted(t.Context(), image, archive, wrong); err == nil {
		t.Fatal("accepted wrong ancestry")
	}
	if _, err = x.At(1); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("unverified archive mutated cursor", err)
	}
	wrong = target
	wrong.ExecutionRoot[0] ^= 1
	if _, err = x.SyncAccepted(t.Context(), image, archive, wrong); err == nil {
		t.Fatal("accepted wrong postAnchor")
	}
	got, err := x.SyncAccepted(t.Context(), image, archive, target)
	if err != nil || got.MatchAccepted(target) != nil {
		t.Fatal(got, err)
	}
	if _, err = x.Envelope(target.Outbox.Identity, 0); err != nil {
		t.Fatal(err)
	}
	later, err := x.Sync(t.Context(), image, primary, archive)
	if err != nil || later != got {
		t.Fatal("lagging primary regressed authenticated history", err)
	}
	if os.Getenv("METIS_INDEX_LIVE_DEMAND") == "1" {
		exerciseLiveDemand(t, work, image, d, primary, primaryURL, archiveURL)
	}
	t.Logf("primary H0, verified Accepted %s H%d/E%d, root %s, count %d", d.AcceptedID, target.H, target.E, target.Outbox.Root, target.Outbox.Count)
}

func exerciseLiveDemand(t *testing.T, work string, image *genesis.Image, d readyEvidence, primary *gethrpc.Client, primaryURL, archiveURL string) {
	t.Helper()
	abs, err := filepath.Abs(work)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, key := range []string{"route.json", "bridge.json", "manifest.json", "source", "accepted-finality"} {
		if err = os.Symlink(filepath.Join(abs, key), filepath.Join(dir, key)); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir("../..")
	c := proofConfig{EvidenceWork: dir, Inbox: filepath.Join(dir, "inbox"), RPC: primaryURL, ArchiveRPC: archiveURL, workTimeout: 2 * time.Minute}
	idx, err := indexer.Open(filepath.Join(dir, "index"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	if _, err = idx.Sync(t.Context(), image, primary, nil); err != nil {
		t.Fatal(err)
	}
	ledger, err := pebble.Open(filepath.Join(dir, "ledger"), &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ledger.Close() }()
	demands := filepath.Join(dir, "executor-demands")
	if err := os.Mkdir(demands, 0700); err != nil {
		t.Fatal(err)
	}
	notification := filepath.Join(demands, d.AcceptedID.Hex()+"."+d.Checkpoint.Hex()+".json")
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(notification, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = stageDemands(t.Context(), c, image, idx, ledger); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(notification); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("notification stayed pending after the durable Inbox handoff", err)
	}
	tasks, err := os.ReadDir(c.Inbox)
	if err != nil {
		t.Fatal(err)
	}
	at, err := idx.At(d.Height)
	if err != nil || uint64(len(tasks)) != at.Root.Epoch+1 {
		t.Fatal("staging did not deliver all authenticated epochs", tasks, at, err)
	}
	t.Logf("registered checkpoint %s, staged %d epoch(s) via lagging primary and Archive", d.Checkpoint, len(tasks))
}
