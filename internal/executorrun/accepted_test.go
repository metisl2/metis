package executorrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

// Change one response from the archive while retaining the genuine finality
// evidence. Corrupting a copy of the verified record can no longer drive sync.
type alteredArchive struct {
	source *gethrpc.Client
	height uint64
	change string
}

func (a alteredArchive) GetOutboxHistoryHeader(ctx context.Context, height hexutil.Uint64) (*protocol.ResultHeader, error) {
	var h *protocol.ResultHeader
	err := a.source.CallContext(ctx, &h, "metis_getOutboxHistoryHeader", height)
	if err == nil && h != nil && uint64(height) == a.height && a.change == "ancestry" {
		h.BodyRoot[0] ^= 1
	}
	return h, err
}

func (a alteredArchive) GetOutboxBlock(ctx context.Context, height hexutil.Uint64) (*metisrpc.OutboxBlock, error) {
	var b *metisrpc.OutboxBlock
	err := a.source.CallContext(ctx, &b, "metis_getOutboxBlock", height)
	if err == nil && b != nil && uint64(height) == a.height {
		switch a.change {
		case "time":
			b.Head.Time++
		case "execution height":
			b.Head.E++
		case "execution root":
			b.Head.ExecutionRoot[0] ^= 1
		case "checkpoint":
			b.Requests = append(b.Requests, []byte{protocol.OutboxRequestType, 0})
		}
	}
	return b, err
}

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
	var final l1sync.FinalizedAccepted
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
		if got.Record().Outbox.Count > 0 && got.Record().H > d.Height {
			d, final = next, got
		}
	}
	target := final.Record()
	if target.H == 0 {
		t.Fatal("missing nonempty Accepted record")
	}
	bad := d
	bad.Height++
	if _, err = verifyDemandPostAnchor(work, image, bad); err == nil {
		t.Fatal("accepted wrong notification height")
	}
	var lagHead uint64
	if target.H > 20 {
		lagHead = target.H - 20
	}
	start := func(dir string, through uint64) (*gethrpc.Client, string) {
		n, err := metisnode.OpenNode(dir, image)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = n.Close() })
		if through > 0 {
			if err = n.ReplayDirectory(t.Context(), filepath.Join(work, "history"), through, nil); err != nil {
				t.Fatal(err)
			}
		}
		pool, err := txpool.New(n.InstalledView, nil)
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
	primary, primaryURL := start(base, lagHead)
	archive, archiveURL := start(filepath.Join(work, "producer"), 0)
	x, err := indexer.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	initial, err := x.Sync(t.Context(), image, primary, archive)
	if err != nil || initial.Head.H != lagHead {
		t.Fatal(initial.Head.H, err)
	}
	if ready, err := installedForLive(x, target); err != nil || ready {
		t.Fatal("live Accepted crossed uninstalled history", ready, err)
	}
	// The last parent can be NORMAL or CL-only. Check its EL fields
	// independently of the final Accepted anchor.
	parent := target.H - 1
	for _, tc := range []struct {
		change string
		height uint64
	}{
		{"ancestry", target.H},
		{"time", parent},
		{"execution height", parent},
		{"execution root", parent},
		{"time", target.H},
		{"execution height", target.H},
		{"execution root", target.H},
		{"checkpoint", target.H},
	} {
		if tc.height <= lagHead {
			continue // A single-block gap has no intermediate height.
		}
		server := gethrpc.NewServer()
		if err := server.RegisterName("metis", alteredArchive{archive, tc.height, tc.change}); err != nil {
			t.Fatal(err)
		}
		client := gethrpc.DialInProc(server)
		_, err := x.SyncAccepted(t.Context(), client, final)
		client.Close()
		server.Stop()
		if err == nil || errors.Is(err, l1source.ErrFinalityConflict) {
			t.Fatalf("H%d %s mismatch must fail without freezing publication: %v", tc.height, tc.change, err)
		}
		missing := tc.height
		if tc.change == "ancestry" {
			missing = lagHead + 1
		}
		if _, err = x.At(missing); !errors.Is(err, pebble.ErrNotFound) {
			t.Fatalf("%s: installed unauthenticated height %d: %v", tc.change, missing, err)
		}
	}
	got, err := x.SyncAccepted(t.Context(), archive, final)
	if err != nil || got.MatchAccepted(target) != nil {
		t.Fatal(got, err)
	}
	if ready, err := installedForLive(x, target); err != nil || !ready {
		t.Fatal("verified Archive prefix did not make the endpoint eligible", err)
	}
	wrong := target
	wrong.ExecutionRoot[0] ^= 1
	if ready, e := installedForLive(x, wrong); ready || e == nil || errors.Is(e, l1source.ErrFinalityConflict) {
		t.Errorf("live mismatch must wait without halting native publication: %t %v", ready, e)
	}
	different := got
	different.Head.ExecutionRoot[0] ^= 1
	if e := different.MatchFinalized(final); !errors.Is(e, l1source.ErrFinalityConflict) {
		t.Errorf("native mismatch did not stop publication: %v", e)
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
	t.Logf("primary H%d, verified Accepted %s H%d/E%d, root %s, count %d", lagHead, d.AcceptedID, target.H, target.E, target.Outbox.Root, target.Outbox.Count)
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
	if err = stageDemands(t.Context(), c, image, idx, ledger); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "accepted-finality", d.AcceptedID.Hex()+"."+d.Checkpoint.Hex()+".evidence.json")); err != nil {
		t.Fatal(err)
	}
	tasks, err := os.ReadDir(c.Inbox)
	if err != nil {
		t.Fatal(err)
	}
	at, err := idx.At(d.Height)
	if err != nil || uint64(len(tasks)) < at.Root.Epoch+1 {
		t.Fatal("staging did not deliver all authenticated epochs", tasks, at, err)
	}
	if os.Getenv("M7_ORIGIN") != "" {
		verifyFirstProofPublication(t, abs, image, idx, c, d)
	}
	t.Logf("registered checkpoint %s, staged %d epoch(s) via lagging primary and Archive", d.Checkpoint, len(tasks))
}

// Both epochs were authenticated at asset-return. The later refund
// endpoint can authenticate the same roots with new evidence.
func verifyFirstProofPublication(t *testing.T, work string, image *genesis.Image, idx *indexer.Index, c proofConfig, d readyEvidence) {
	t.Helper()
	ctx := t.Context()
	bucket := os.Getenv("M7_BUCKET")
	r := storeConfig{Region: "us-east-1", Endpoint: os.Getenv("M7_ORIGIN"), Bucket: bucket}
	scratch := t.TempDir()
	store, db, err := r.open(ctx, filepath.Join(scratch, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	c.EvidenceWork = scratch
	if err = os.Symlink(filepath.Join(work, "route.json"), filepath.Join(scratch, "route.json")); err != nil {
		t.Fatal(err)
	}
	if err = liveCycle(ctx, c, image, idx, db, store); err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(scratch, "executor-live", d.AcceptedID.Hex(), "*.json"))
	if err != nil || len(paths) != 2 {
		t.Fatal("expected live tasks for both epochs", paths, err)
	}
	var last publication.Task
	for _, path := range paths {
		task, err := jsonfile.Read[publication.Task](path)
		if err != nil {
			t.Fatal(err)
		}
		verifyLivePromotion(t, work, image, idx, db, store, r, scratch, task)
		if task.Manifest.Epoch == 1 {
			last = task
		}
	}
	cut, err := settlementview.Read(ctx, filepath.Join(scratch, "route.json"), image)
	if err != nil {
		t.Fatal(err)
	}
	el, err := ethclient.DialContext(ctx, cut.Execution)
	if err != nil {
		t.Fatal(err)
	}
	defer el.Close()
	c.Store = r
	verifyLiveRetry(t, c, image, idx, cut, el, last)
}

// Interrupt staging between the two epochs while an earlier publication
// is withdrawn. On restart the sealed proof is no longer available.
func verifyLiveRetry(t *testing.T, c proofConfig, image *genesis.Image, idx *indexer.Index, cut settlementview.View, el *ethclient.Client, last publication.Task) {
	t.Helper()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	c.Database, c.EvidenceWork = filepath.Join(t.TempDir(), "retry"), t.TempDir()
	store, db, err := c.Store.open(ctx, c.Database)
	check(err)
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()
	pub := publication.Publisher{Image: image, Index: idx, Ledger: db, Store: store}
	live, err := pub.OpenLive(ctx, cut, el)
	check(err)
	check(live.Publish(ctx, last))
	m := last.Manifest
	key := fmt.Sprintf("v1/trees/%s/epochs/%d/live.json", m.Tree, m.Epoch)
	head, err := store.Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &store.Bucket, Key: &key})
	check(err)
	_, err = store.Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &store.Bucket, Key: &key, IfMatch: head.ETag, Body: strings.NewReader("null"),
	})
	check(err)
	// Both directories are private to the test. Keep the predecessor's
	// stage separate from the new endpoint's partially staged inbox.
	ref := m.RootRef.Hex()
	check(os.Remove(filepath.Join(last.Stage, "v1/rootrefs", ref+".bin")))
	blocked := filepath.Join(c.EvidenceWork, "executor-live", cut.AcceptedID.Hex(), ref+".json")
	check(os.MkdirAll(blocked, 0700))
	var monitor proofMonitor
	err = publishLiveView(ctx, c, pub, cut, el)
	check(monitor.write(c, idx, err))
	status, err := jsonfile.Read[proofMonitor](c.Database + ".status.json")
	check(err)
	if !strings.Contains(status.LastError, "restore live "+ref) || !strings.Contains(status.LastError, blocked) {
		t.Fatal("expected both predecessor and inbox errors", status.LastError)
	}
	check(db.Close())
	check(os.Remove(blocked))
	store, db, err = c.Store.open(ctx, c.Database)
	check(err)
	pub.Store, pub.Ledger = store, db
	c.RPC, c.ArchiveRPC = "", ""
	if err := publishLiveView(ctx, c, pub, cut, el); !errors.Is(err, publication.ErrLiveRepairPending) {
		t.Fatal("missing predecessor diagnostic before replacement", err)
	}
	check(publishLiveView(ctx, c, pub, cut, el))
	obj, err := store.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: &store.Bucket, Key: &key})
	check(err)
	defer func() { _ = obj.Body.Close() }()
	var got publication.Manifest
	check(json.NewDecoder(obj.Body).Decode(&got))
	if got != m {
		t.Fatal("failed to resume at the second epoch", got)
	}
}

func verifyLivePromotion(t *testing.T, work string, image *genesis.Image, idx *indexer.Index, db *pebble.DB, store publication.Store, r storeConfig, scratch string, task publication.Task) {
	t.Helper()
	ctx := t.Context()
	m := task.Manifest
	bound, closer, err := db.Get([]byte("first/" + m.RootIdentity.Hex()))
	if err != nil {
		t.Fatal(err)
	}
	if len(bound) != 2*common.HashLength {
		_ = closer.Close()
		t.Fatal("invalid retained first authentication")
	}
	digest := common.Hash(bound[common.HashLength:])
	if err = closer.Close(); err != nil {
		t.Fatal(err)
	}
	first, err := firstStagedProof(work, image, m, digest)
	if err != nil {
		t.Fatal("need distinct first opening", err)
	}

	get := func(path string, want int) []byte {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.Endpoint+"/"+r.Bucket+"/v1/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatal(path, resp.Status, err)
		}
		return body
	}
	epoch := fmt.Sprintf("trees/%s/epochs/%d/", m.Tree, m.Epoch)
	publish := func(dir string) error {
		pub := publication.Publisher{Index: idx, Image: image, Ledger: db, Store: store}
		return pub.PublishPermanent(ctx, dir, task)
	}
	if err = publish(scratch); err == nil || !strings.Contains(err.Error(), "missing authenticated Accepted evidence") {
		t.Fatal("missing history allowed publication", err)
	}
	get(epoch+"latest.json", http.StatusNotFound)
	var live publication.Manifest
	if err = json.Unmarshal(get(epoch+"live.json", 200), &live); err != nil || live != m {
		t.Fatal(live, err)
	}
	// Historical publication needs the approved deployment and native files,
	// even after both online endpoints have been decommissioned.
	offline := t.TempDir()
	route, err := jsonfile.Read[map[string]json.RawMessage](filepath.Join(work, "route.json"))
	if err != nil {
		t.Fatal(err)
	}
	delete(route, "beacon")
	delete(route, "execution")
	raw, err := json.Marshal(route)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(offline, "route.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(filepath.Join(work, "accepted-finality"), filepath.Join(offline, "accepted-finality")); err != nil {
		t.Fatal(err)
	}
	if err = publish(offline); err != nil {
		t.Fatal(err)
	}
	var latest publication.Manifest
	if err = json.Unmarshal(get(epoch+"latest.json", 200), &latest); err != nil || latest != m {
		t.Fatal(latest, err)
	}
	if !bytes.Equal(get("first-proofs/"+digest.Hex()+".bin", 200), first) {
		t.Fatal("lost first proof bytes")
	}
	t.Logf("the archive retains first digest %s after archiving %s for root %s", digest, m.RootRef, m.RootIdentity)
}

func TestNativePublicationRestart(t *testing.T) {
	dir := t.TempDir()
	open := func() *pebble.DB {
		db, err := pebble.Open(dir, &pebble.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	defer func() { _ = db.Close() }()
	if err := publication.Stop(db, "verified-pair", l1source.ErrFinalityConflict); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	err := archiveCycle(t.Context(), proofConfig{}, nil, db, nil, publication.Store{})
	if !errors.Is(err, l1source.ErrFinalityConflict) || !strings.Contains(err.Error(), "verified-pair") {
		t.Fatal("lost conflict evidence across restart", err)
	}
}

// Locate the first root by its full identity. The static evidence object
// contains both the record and proof, but the cache authenticates only proof.
func firstStagedProof(work string, image *genesis.Image, m publication.Manifest, digest common.Hash) ([]byte, error) {
	stage := filepath.Join(work, "static-stage", "v1")
	names, err := filepath.Glob(filepath.Join(stage, "rootrefs", "*.bin"))
	if err != nil {
		return nil, err
	}
	d, _, _ := image.OutboxProfile()
	for _, path := range names {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		root, evidence, err := imt.ReadRootRef(raw, d)
		if err != nil {
			return nil, err
		}
		id, err := root.ID()
		if err != nil {
			return nil, err
		}
		if id != m.RootIdentity || evidence == m.Evidence {
			continue
		}
		data, err := os.ReadFile(filepath.Join(stage, "root-evidence", evidence.Hex()+".bin"))
		if err != nil {
			return nil, err
		}
		_, opening, err := bridge.DecodeRootEvidence(data)
		if err != nil {
			return nil, err
		}
		first, err := opening.EncodeABI()
		if err != nil {
			return nil, err
		}
		if crypto.Keccak256Hash(first) == digest {
			return first, nil
		}
	}
	return nil, errors.New("missing first proof")
}
