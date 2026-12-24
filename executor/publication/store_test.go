package publication

import (
	"bytes"
	"context"

	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol/bridge"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/executor/indexer"
)

// The server processes the request but the client loses the successful response.
type dropCatalogAck struct {
	path    string
	dropped bool
}

func (f *dropCatalogAck) Do(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultClient.Do(r)
	if err == nil && !f.dropped && r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, f.path) && res.StatusCode == http.StatusOK {
		f.dropped = true
		_ = res.Body.Close()
		return nil, errors.New("injected lost acknowledgment")
	}
	return res, err
}

// Uses an isolated acceptance bucket. An empty endpoint skips the external fixture.
func acceptanceStore(t *testing.T) Store {
	t.Helper()
	endpoint := os.Getenv("M7_ORIGIN")
	if endpoint == "" {
		t.Skip("requires S3 acceptance origin")
	}
	cfg, err := config.LoadDefaultConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return Store{s3.NewFromConfig(cfg, func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint); o.UsePathStyle = true }), os.Getenv("M7_BUCKET")}
}

func TestS3ConditionalDiscovery(t *testing.T) {
	endpoint := os.Getenv("M7_ORIGIN")
	if endpoint == "" {
		t.Skip("requires S3 acceptance origin")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s := Store{s3.NewFromConfig(cfg, func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint); o.UsePathStyle = true }), os.Getenv("M7_BUCKET")}
	dirDB := t.TempDir()
	ledger, err := pebble.Open(dirDB, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ledger.Close() }()
	var tree common.Hash
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	tree = crypto.Keccak256Hash(crypto.FromECDSAPub(&key.PublicKey))
	obj := "test/" + tree.Hex()
	if err = s.immutable(ctx, obj, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err = s.immutable(ctx, obj, []byte("other")); err == nil {
		t.Fatal("immutable overwrite accepted")
	}
	b, etag, err := s.read(ctx, obj, 5)
	if err != nil || !bytes.Equal(b, []byte("first")) {
		t.Fatal("object changed", err)
	}
	if err = s.put(ctx, obj, []byte("second"), etag, false); err != nil {
		t.Fatal(err)
	}
	if err = s.put(ctx, obj, []byte("third"), etag, false); !code(err, "PreconditionFailed", "ConditionalRequestConflict") {
		t.Fatal("stale CAS accepted", err)
	}
	// Lose an acknowledged catalog CAS, then restart using the exact RootRef.
	fault := &dropCatalogAck{path: "/roots/index.json"}
	transient := s
	transient.Client = s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
		o.HTTPClient = fault
		o.RetryMaxAttempts = 1
	})
	interrupt := func(h common.Hash) Manifest {
		t.Helper()
		fault.dropped = false
		m := Manifest{Tree: h, Count: 1, RootIdentity: h, RootRef: h}
		if err := transient.discover(ctx, ledger, m); err == nil || !fault.dropped {
			t.Fatal("expected lost catalog acknowledgment", err)
		}
		return m
	}
	// First retry with all immutable objects still present.
	h := crypto.Keccak256Hash(tree[:])
	if err := s.discover(ctx, ledger, interrupt(h)); err != nil {
		t.Fatal(err)
	}
	checkAppend := func(h common.Hash) (catalogHead, []byte, []byte) {
		t.Helper()
		uDir := "v1/trees/" + h.Hex() + "/epochs/0/roots"
		rawHead, _, err := s.read(ctx, uDir+"/index.json", metadataLimit)
		var recovered catalogHead
		if err != nil || json.Unmarshal(rawHead, &recovered) != nil {
			t.Fatal("missing recovered head", err)
		}
		rawPage, _, err := s.read(ctx, uDir+"/pages/"+recovered.Page.Hex()+".json", metadataLimit)
		var link catalogPage
		if err != nil || crypto.Keccak256Hash(rawPage) != recovered.Page || json.Unmarshal(rawPage, &link) != nil || link.RootRef != h || link.Previous != nil {
			t.Fatal("expected a single public append", err)
		}
		return recovered, rawHead, rawPage
	}
	checkAppend(h)

	// A different interrupted append loses its page before the first retry.
	h = crypto.Keccak256Hash(h[:])
	uncertain := interrupt(h)
	uDir := "v1/trees/" + h.Hex() + "/epochs/0/roots"
	recovered, rawHead, rawPage := checkAppend(h)
	// Reopen the ledger and repair an actual missing link, preserving its digest.
	if err = ledger.Close(); err != nil {
		t.Fatal(err)
	}
	ledger, err = pebble.Open(dirDB, nil)
	if err != nil {
		t.Fatal(err)
	}
	pagePath := uDir + "/pages/" + recovered.Page.Hex() + ".json"
	if _, err = s.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.Bucket, Key: &pagePath}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.read(ctx, pagePath, metadataLimit); !code(err, "NoSuchKey", "NotFound") {
		t.Fatal("page still present", err)
	}
	// The CAS committed before the member marker. The retry must check
	// the saved page before restoring it and completing that same append.
	if err = ledger.Set(pageKey(recovered.Page), []byte("{}"), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if err = s.discover(ctx, ledger, uncertain); err == nil || !strings.Contains(err.Error(), "catalog page digest mismatch") {
		t.Errorf("invalid retained page: %v", err)
	}
	if _, _, err = s.read(ctx, pagePath, metadataLimit); !code(err, "NoSuchKey", "NotFound") {
		t.Fatal("published a conflicting page", err)
	}
	if err = ledger.Set(pageKey(recovered.Page), rawPage, pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if err = s.discover(ctx, ledger, uncertain); err != nil {
		t.Fatal(err)
	}
	if head, _, err := s.read(ctx, uDir+"/index.json", metadataLimit); err != nil || !bytes.Equal(head, rawHead) {
		t.Fatal("retry changed the single append", err)
	}
	if got, _, err := s.read(ctx, pagePath, metadataLimit); err != nil || !bytes.Equal(got, rawPage) {
		t.Fatal("retry did not recover the original page", err)
	}
	if marker, _, err := s.read(ctx, uDir+"/members/"+h.Hex(), common.HashLength); err != nil || !bytes.Equal(marker, h[:]) {
		t.Fatal("retry did not complete catalog membership", err)
	}
	if _, err = s.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.Bucket, Key: &pagePath}); err != nil {
		t.Fatal(err)
	}
	if err = s.repairCatalog(ctx, ledger, uDir, h); err != nil {
		t.Fatal(err)
	}
	restored, _, err := s.read(ctx, pagePath, metadataLimit)
	if err != nil || !bytes.Equal(restored, rawPage) {
		t.Fatal("page repair changed history", err)
	}
	t.Run("intervening append", func(t *testing.T) {
		// Freeze B against the recovered head. C wins the first CAS,
		// then B commits above C but loses its acknowledgement.
		b, c := common.Hash{2}, common.Hash{3}
		if _, err := s.appendPage(ctx, ledger, uDir, b, rawHead); err != nil {
			t.Fatal(err)
		}
		if err := s.catalog(ctx, ledger, uDir, c); err != nil {
			t.Fatal(err)
		}
		raw, _, err := s.read(ctx, uDir+"/index.json", metadataLimit)
		var head catalogHead
		if err != nil || json.Unmarshal(raw, &head) != nil {
			t.Fatal("missing intermediate head", err)
		}
		fault.dropped = false
		if err := transient.catalog(ctx, ledger, uDir, b); err == nil || !fault.dropped {
			t.Fatal("expected lost CAS acknowledgment", err)
		}
		path := uDir + "/pages/" + head.Page.Hex() + ".json"
		link, _, err := s.read(ctx, path, metadataLimit)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.Bucket, Key: &path}); err != nil {
			t.Fatal(err)
		}
		if err := ledger.Delete(pageKey(head.Page), pebble.Sync); err != nil {
			t.Fatal(err)
		}
		if err := s.catalog(ctx, ledger, uDir, b); !errors.Is(err, pebble.ErrNotFound) {
			t.Fatalf("missing intermediate preimage: %v", err)
		}
		marker := uDir + "/members/" + b.Hex()
		if _, _, err := s.read(ctx, marker, common.HashLength); !code(err, "NoSuchKey", "NotFound") {
			t.Fatal("completed broken catalog", err)
		}
		if err := ledger.Set(pageKey(head.Page), link, pebble.Sync); err != nil {
			t.Fatal(err)
		}
		if err := s.catalog(ctx, ledger, uDir, b); err != nil {
			t.Fatal(err)
		}
		if got, _, err := s.read(ctx, path, metadataLimit); err != nil || !bytes.Equal(got, link) {
			t.Fatal("intermediate link not restored", err)
		}
		if got, _, err := s.read(ctx, marker, common.HashLength); err != nil || !bytes.Equal(got, b[:]) {
			t.Fatal("repaired append not completed", err)
		}
	})
	const n = 5
	var wg sync.WaitGroup
	m := make([]Manifest, n)
	for i := range n {
		h := crypto.Keccak256Hash([]byte{byte(i)})
		m[i] = Manifest{Tree: tree, Count: uint64(i + 1), RootIdentity: h, RootRef: h}
		wg.Go(func() {
			if err := s.discover(ctx, ledger, m[i]); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	if err = s.discover(ctx, ledger, m[0]); err != nil {
		t.Fatal(err)
	}
	dir := "v1/trees/" + tree.Hex() + "/epochs/0"
	var latest Manifest
	raw, _, err := s.read(ctx, dir+"/latest.json", metadataLimit)
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(raw, &latest) != nil || latest != m[n-1] {
		t.Fatal("latest regressed")
	}
	var head catalogHead
	raw, _, err = s.read(ctx, dir+"/roots/index.json", metadataLimit)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &head); err != nil {
		t.Fatal(err)
	}
	seen := map[common.Hash]bool{}
	page := &head.Page
	for page != nil {
		raw, _, err = s.read(ctx, dir+"/roots/pages/"+page.Hex()+".json", metadataLimit)
		if err != nil {
			t.Fatal(err)
		}
		if crypto.Keccak256Hash(raw) != *page {
			t.Fatal("wrong catalog page")
		}
		var p catalogPage
		if err = json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		if seen[p.RootRef] {
			t.Fatal("duplicate root reference")
		}
		seen[p.RootRef] = true
		page = p.Previous
	}
	for _, entry := range m {
		if !seen[entry.RootRef] {
			t.Fatal("lost catalog append")
		}
	}
}

func TestS3LiveDiscovery(t *testing.T) {
	s := acceptanceStore(t)
	ledger, err := pebble.Open(t.TempDir(), &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ledger.Close() }()
	ctx := t.Context()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	seed := crypto.Keccak256Hash(crypto.FromECDSAPub(&key.PublicKey))
	a := Manifest{Tree: seed, Count: 150, RootIdentity: seed, RootRef: common.Hash{1}}
	b := a
	b.Count = 100
	b.RootIdentity = common.Hash{2}
	b.RootRef = common.Hash{3}
	c := b
	c.RootRef = common.Hash{4}
	for _, m := range []*Manifest{&a, &b, &c} {
		if err := s.publishLive(ctx, ledger, *m, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	replace := func(expected Manifest, next *Manifest, check func() error) error {
		displaced := map[common.Hash]bool{expected.RootRef: true}
		return s.updateLive(ctx, ledger, livePath(expected), displaced, func() (*Manifest, error) {
			return next, nil
		}, check)
	}
	if err := replace(b, nil, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	raw, _, err := s.read(ctx, livePath(c), metadataLimit)
	var got Manifest
	if err != nil || json.Unmarshal(raw, &got) != nil || got != c {
		t.Fatal("stale withdrawal replaced a newer pointer", err)
	}
	// Replace a displaced endpoint with the surviving lower count. Repeat
	// the old request after a new publication to exercise the CAS guard.
	if err := s.publishLive(ctx, ledger, a, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := replace(a, &b, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := replace(a, &c, func() error { t.Fatal("obsolete rollback"); return nil }); err != nil {
		t.Fatal(err)
	}
	raw, _, err = s.read(ctx, livePath(b), metadataLimit)
	if err != nil || json.Unmarshal(raw, &got) != nil || got != b {
		t.Fatal("lower reference not restored", err)
	}
	// Failure to withdraw B must still stop publication, even when its
	// predecessor is also unavailable.
	err = s.updateLive(ctx, ledger, livePath(b), map[common.Hash]bool{b.RootRef: true},
		func() (*Manifest, error) { return nil, os.ErrNotExist },
		func() error { return l1source.ErrReferencePending })
	if !errors.Is(err, l1source.ErrReferencePending) || !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrLiveRepairPending) {
		t.Fatal("lost withdrawal or predecessor failure", err)
	}
	if raw, _, err := s.read(ctx, livePath(b), metadataLimit); err != nil || json.Unmarshal(raw, &got) != nil || got != b {
		t.Fatal("uncertain withdrawal replaced B", err)
	}
	if err = replace(b, nil, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	raw, _, err = s.read(ctx, livePath(c), metadataLimit)
	if err != nil || string(raw) != "null" {
		t.Fatal("failed withdrawal", err)
	}
	// C wins between the repair's read of null and its conditional PUT.
	if err := replace(a, &b, func() error {
		return s.publishLive(ctx, ledger, c, func() error { return nil })
	}); err != nil {
		t.Fatal(err)
	}
	raw, _, err = s.read(ctx, livePath(c), metadataLimit)
	if err != nil || json.Unmarshal(raw, &got) != nil || got != c {
		t.Fatal("repair overwrote a concurrent replacement", err)
	}
	for _, key := range []string{catalogDirs(c)[0] + "/index.json", catalogDirs(c)[1] + "/index.json", fmt.Sprintf("v1/trees/%s/epochs/0/latest.json", seed), fmt.Sprintf("v1/trees/%s/epochs/0/counts/100", seed)} {
		if _, _, err = s.read(ctx, key, metadataLimit); !code(err, "NoSuchKey", "NotFound") {
			t.Fatal("live publication contaminated archive", err)
		}
	}
}

type canonicalHead struct{ head *types.Header }

func (h canonicalHead) GetBlockByNumber(string, bool) *types.Header { return h.head }

func TestS3LiveRewindMissingPredecessor(t *testing.T) {
	store, ctx, dir := acceptanceStore(t), t.Context(), t.TempDir()
	db, err := pebble.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	idx, err := indexer.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	head := &types.Header{Number: big.NewInt(20), Difficulty: new(big.Int)}
	s := rpc.NewServer()
	defer s.Stop()
	if err := s.RegisterName("eth", canonicalHead{head}); err != nil {
		t.Fatal(err)
	}
	el := ethclient.NewClient(rpc.DialInProc(s))
	defer el.Close()
	cut := settlementview.View{ExecutionHead: types.CopyHeader(head), AcceptedID: common.Hash{1}}
	cut.Accepted.H = 4
	a := Manifest{Tree: head.Hash(), Count: 1, RootRef: common.Hash{1}, RootIdentity: common.Hash{1}}
	b := a
	b.Count, b.RootRef, b.RootIdentity = 2, common.Hash{2}, common.Hash{2}
	other := b
	other.Epoch, other.RootRef = 1, common.Hash{3}
	for _, m := range []Manifest{a, b, other} {
		height := uint64(5)
		if m == a {
			height = 4
		}
		intent := liveIntent{Accepted: m.RootRef, Task: Task{Height: height, Manifest: m}}
		if err := intent.save(db); err != nil {
			t.Fatal(err)
		}
		if err := store.publishLive(ctx, db, m, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		intent.Ready = true
		if err := intent.save(db); err != nil {
			t.Fatal(err)
		}
	}
	live := Live{publisher: Publisher{Ledger: db, Store: store, Index: idx}, cut: cut, el: el}
	live.cut.ExecutionHead.Time++
	if err := live.Rewind(ctx); !errors.Is(err, l1source.ErrReferencePending) {
		t.Fatal(err)
	}
	var got Manifest
	if raw, _, err := store.read(ctx, livePath(b), metadataLimit); err != nil || json.Unmarshal(raw, &got) != nil || got != b {
		t.Fatal("uncertain view removed B", err)
	}
	live.cut.ExecutionHead = head
	if err := live.Rewind(ctx); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("lost error for A", err)
	}
	for _, m := range []Manifest{b, other} {
		if raw, _, err := store.read(ctx, livePath(m), metadataLimit); err != nil || string(raw) != "null" {
			t.Fatalf("stale epoch %d: %s %v", m.Epoch, raw, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = pebble.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	live.publisher.Ledger = db
	checks := []func(context.Context) error{live.RetryRepairs, live.Rewind}
	for _, check := range checks {
		if err := check(ctx); !errors.Is(err, pebble.ErrNotFound) || !strings.Contains(err.Error(), a.RootRef.Hex()) {
			t.Fatal("lost missing predecessor on restart", err)
		}
	}
	if prev, ok, err := taskValue[liveIntent](db, []byte("live/"+a.RootRef.Hex())); err != nil || !ok || prev.Task.Manifest != a {
		t.Fatal("lost predecessor", err)
	}
	// Losing the withdrawal itself must not authorize a create or silently
	// resolve the acknowledged predecessor's repair.
	path := livePath(a)
	if _, err := store.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &store.Bucket, Key: &path}); err != nil {
		t.Fatal(err)
	}
	for _, check := range checks {
		if err := check(ctx); !errors.Is(err, ErrLiveRepairPending) || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), a.RootRef.Hex()) {
			t.Fatal("missing live pointer was not reported", err)
		}
		if _, _, err := store.read(ctx, path, metadataLimit); !code(err, "NoSuchKey", "NotFound") {
			t.Fatal("repair created a missing pointer", err)
		}
	}
	// A concurrent publisher has already filled the gap. Do not require
	// the unavailable predecessor or replace the new reference.
	c := b
	c.RootRef = common.Hash{4}
	if err := store.publishLive(ctx, db, c, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for _, check := range checks {
		if err := check(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if raw, _, err := store.read(ctx, livePath(c), metadataLimit); err != nil || json.Unmarshal(raw, &got) != nil || got != c {
		t.Fatal("repair replaced C", err)
	}
}

// The new tip C has displaced B at the same height. Only its predecessor A
// is installed locally. Return A's archived record for the historical lookup.
type survivorRPC struct {
	canonicalHead
	post checkpoint.VerifiedAccepted
	id   common.Hash
}

func (s survivorRPC) GetStorageAt(_ common.Address, slot common.Hash, _ rpc.BlockNumberOrHash) common.Hash {
	if slot == checkpoint.AcceptedHeightSlot(s.post.H) {
		return common.BigToHash(new(big.Int).SetUint64(s.post.H))
	}
	return common.Hash{}
}

func (s survivorRPC) Call(json.RawMessage, rpc.BlockNumberOrHash) hexutil.Bytes {
	return append(s.post.RecordABI(), s.id[:]...)
}

func TestS3LiveRewindRestore(t *testing.T) {
	work := os.Getenv("METIS_EXECUTOR_ARCHIVE")
	if work == "" {
		t.Skip("requires an indexed bridge archive")
	}
	store := acceptanceStore(t)
	ctx := t.Context()
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	idx, err := indexer.OpenReadOnly(filepath.Join(work, "executor-db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	a, err := jsonfile.Read[Manifest](filepath.Join(work, "static-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	if err := os.CopyFS(stage, os.DirFS(filepath.Join(work, "static-stage"))); err != nil {
		t.Fatal(err)
	}
	proof, err := os.ReadFile(filepath.Join(stage, fmt.Sprintf(evidenceObjectPath, a.Evidence)))
	if err != nil {
		t.Fatal(err)
	}
	_, opening, err := bridge.DecodeRootEvidence(proof)
	if err != nil {
		t.Fatal(err)
	}
	id := opening.AcceptedID
	final, err := nativeRecord(work, image, id)
	if err != nil {
		t.Fatal(err)
	}
	post := final.Record()
	head := &types.Header{Number: big.NewInt(20), Difficulty: new(big.Int)}
	s := rpc.NewServer()
	defer s.Stop()
	if err := s.RegisterName("eth", survivorRPC{canonicalHead{head}, post, id}); err != nil {
		t.Fatal(err)
	}
	el := ethclient.NewClient(rpc.DialInProc(s))
	defer el.Close()
	dir := t.TempDir()
	db, err := pebble.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	route, _ := image.AcceptedRoute()
	cut := settlementview.View{ExecutionHead: head, AcceptedRoute: route, AcceptedID: common.Hash{4}}
	cut.Accepted.H = post.H + 1
	live := Live{publisher: Publisher{Image: image, Ledger: db, Index: idx, Store: store}, cut: cut, el: el}
	task := Task{Height: post.H, Manifest: a, Stage: stage}
	// Keep this fixture independent of tests for the first upload.
	refKey := fmt.Sprintf(rootRefObjectPath, a.RootRef)
	refBytes, err := os.ReadFile(filepath.Join(stage, refKey))
	if err != nil {
		t.Fatal(err)
	}
	putRef := func() {
		t.Helper()
		if err := store.put(ctx, refKey, refBytes, "", true); err != nil {
			t.Fatal(err)
		}
	}
	removeRef := func() {
		t.Helper()
		if _, err := store.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &store.Bucket, Key: &refKey}); err != nil {
			t.Fatal(err)
		}
	}
	putRef()
	defer removeRef()
	survivor := liveIntent{Accepted: id, Post: post, Task: task, Ready: true}
	if err := survivor.save(db); err != nil {
		t.Fatal(err)
	}
	b := a
	b.RootRef = common.Hash{2}
	installB := func() {
		t.Helper()
		intent := liveIntent{Accepted: common.Hash{3}, Task: Task{Height: task.Height + 1, Manifest: b}}
		if err := intent.save(db); err != nil {
			t.Fatal(err)
		}
		if err := store.publishLive(ctx, db, b, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	restore := func(check func(context.Context) error) {
		t.Helper()
		if err := check(ctx); err != nil {
			t.Fatal(err)
		}
		var got Manifest
		if raw, _, err := store.read(ctx, livePath(a), metadataLimit); err != nil || json.Unmarshal(raw, &got) != nil || got != a {
			t.Fatal("did not recover the verified predecessor", err)
		}
	}
	installB()
	restore(live.Rewind)
	installB()
	ref := filepath.Join(stage, refKey)
	if err := os.Rename(ref, ref+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := live.Rewind(ctx); !errors.Is(err, os.ErrNotExist) || !errors.Is(err, ErrLiveRepairPending) {
		t.Fatal("lost repair cause", err)
	}
	if raw, _, err := store.read(ctx, livePath(a), metadataLimit); err != nil || string(raw) != "null" {
		t.Fatal("B still published", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = pebble.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	live.publisher.Ledger = db
	if err := live.Rewind(ctx); !errors.Is(err, ErrLiveRepairPending) || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), a.RootRef.Hex()) {
		t.Fatal("missing predecessor no longer reported after restart", err)
	}
	if err := os.Rename(ref+".saved", ref); err != nil {
		t.Fatal(err)
	}
	restore(live.Rewind)
	// Local recovery is insufficient if the acknowledged RootRef was
	// independently lost in the bucket. A can also become the latest tip.
	installB()
	removeRef()
	if err := live.Rewind(ctx); !errors.Is(err, ErrLiveRepairPending) || !strings.Contains(err.Error(), refKey) {
		t.Fatal("lost remote RootRef went unnoticed", err)
	}
	tip := live
	tip.cut.Accepted, tip.cut.AcceptedID = post, id
	if err := tip.Publish(ctx, task); err == nil || !strings.Contains(err.Error(), refKey) {
		t.Fatal("reused a missing RootRef at the current endpoint", err)
	}
	wrong := bytes.Clone(refBytes)
	wrong[0] ^= 1
	if err := store.put(ctx, refKey, wrong, "", true); err != nil {
		t.Fatal(err)
	}
	if err := live.RetryRepairs(ctx); !errors.Is(err, ErrLiveRepairPending) || !strings.Contains(err.Error(), refKey) {
		t.Fatal("conflicting remote RootRef went unnoticed", err)
	}
	if raw, _, err := store.read(ctx, refKey, metadataLimit); err != nil || !bytes.Equal(raw, wrong) {
		t.Fatal("overwrote a conflicting RootRef", err)
	}
	if raw, _, err := store.read(ctx, livePath(a), metadataLimit); err != nil || string(raw) != "null" {
		t.Fatal("restored a dangling live pointer", err)
	}
	removeRef()
	putRef()
	restore(live.RetryRepairs)
}

// Reopen after the live PUT and rewind to a branch with no Accepted records.
func TestS3LiveRewind(t *testing.T) {
	store, ctx, dir := acceptanceStore(t), t.Context(), t.TempDir()
	open := func() *pebble.DB {
		db, err := pebble.Open(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	v, err := jsonfile.Read[struct {
		Manifest   Manifest
		Objects    map[string]hexutil.Bytes
		AcceptedID common.Hash
	}]("../../spec/testvectors/executor/staged-root.json")
	if err != nil {
		t.Fatal(err)
	}
	m := v.Manifest
	_, opening, err := bridge.DecodeRootEvidence(v.Objects[fmt.Sprintf(evidenceObjectPath, m.Evidence)])
	if err != nil {
		t.Fatal(err)
	}
	proof, err := opening.EncodeABI()
	if err != nil {
		t.Fatal(err)
	}
	if len(proof) == 0 {
		t.Fatal("missing first proof fixture")
	}
	digest := crypto.Keccak256Hash(proof)
	if err := db.Set([]byte("first-bytes/"+digest.Hex()), proof, pebble.Sync); err != nil {
		t.Fatal(err)
	}
	intent := liveIntent{Accepted: v.AcceptedID, Task: Task{Height: 10, Manifest: m}}
	// An uncertain PUT for another epoch never reached the store.
	missing := intent
	missing.Accepted[0] ^= 1
	missing.Task.Manifest.Epoch++
	missing.Task.Manifest.RootRef[0] ^= 1
	if err := missing.save(db); err != nil {
		t.Fatal(err)
	}
	if err := intent.save(db); err != nil {
		t.Fatal(err)
	}
	if err := store.publishLive(ctx, db, m, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	intent.Ready = true
	if err := intent.save(db); err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("%d/%s/%d/", m.TileFormatVersion, m.Tree, m.Epoch)
	if err := (publicationCursor{db, prefix}).set("envelopes", m.Count); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer func() { _ = db.Close() }()
	head := &types.Header{Number: big.NewInt(1), Difficulty: big.NewInt(0)}
	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("eth", canonicalHead{head}); err != nil {
		t.Fatal(err)
	}
	el := ethclient.NewClient(rpc.DialInProc(server))
	defer el.Close()
	live := Live{publisher: Publisher{Store: store, Ledger: db}, cut: settlementview.View{ExecutionHead: head}, el: el}
	if err := live.Rewind(ctx); err != nil {
		t.Fatal(err)
	}
	if raw, _, err := store.read(ctx, livePath(m), metadataLimit); err != nil || string(raw) != "null" {
		t.Fatal("withdrawal", string(raw), err)
	}
	if _, _, err := store.read(ctx, livePath(missing.Task.Manifest), metadataLimit); !code(err, "NoSuchKey", "NotFound") {
		t.Fatal("created a pointer for an unacknowledged upload", err)
	}
	if _, ok, err := taskValue[liveIntent](db, []byte("live/"+m.RootRef.Hex())); err != nil || ok {
		t.Fatal("retained branch intent", err)
	}
	if err := PromoteLive(db); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := taskValue[Task](db, jobKey(intent.Task)); err != nil || ok {
		t.Fatal("withdrawal authorized a permanent publication", err)
	}
	if material, ok, err := taskValue[liveIntent](db, []byte("material/"+m.RootRef.Hex())); err != nil || !ok || material.Task != intent.Task {
		t.Fatal("lost proof material", err)
	}
	// Even when the installed source height is unavailable for live
	// repair, rebuild must restore the independent first proof.
	idx, err := indexer.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	pub := Publisher{Index: idx, Store: store, Ledger: db}
	if err := pub.Rebuild(ctx, t.TempDir()); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatalf("missing installed history for retained live task: %v", err)
	}
	if raw, _, err := store.read(ctx, fmt.Sprintf("v1/first-proofs/%s.bin", digest), int64(len(proof))); err != nil || !bytes.Equal(raw, proof) {
		t.Fatal("wrong recovered first proof", err)
	}
	repair := publicationCursor{prefix: prefix}
	if start, err := repair.get("envelopes"); err != nil || start != 0 {
		t.Fatal(start, err)
	}
	if err := repair.set("envelopes", m.Count+1); err != nil {
		t.Fatal(err)
	}
	if n, err := (publicationCursor{db, prefix}).get("envelopes"); err != nil || n != m.Count {
		t.Fatal("changed permanent cursor", n, err)
	}
	// The same ID returns below a newer tip, so there is no second live PUT.
	// Its exact task must be frozen independently of collection.
	if err := db.Set(NativeHeightKey(intent.Task.Height), intent.Accepted[:], pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if err := PromoteLive(db); err != nil {
		t.Fatal(err)
	}
	if job, ok, err := taskValue[Task](db, jobKey(intent.Task)); err != nil || !ok || job != intent.Task {
		t.Fatal("lost withdrawn reference after native match", err)
	}
	for _, ref := range []common.Hash{m.RootRef, missing.Task.Manifest.RootRef} {
		if _, ok, err := taskValue[liveIntent](db, promotionKey(ref)); err != nil || ok {
			t.Fatal("retained settled promotion", ref, err)
		}
	}
	if _, ok, err := taskValue[Task](db, jobKey(missing.Task)); err != nil || ok {
		t.Fatal("promoted a different AcceptedID at the same height", err)
	}
	err = store.publishLive(ctx, db, m, func() error {
		_ = Stop(db, "conflict before CAS", l1source.ErrFinalityConflict)
		return nil
	})
	if !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("published after conflict", err)
	}
	if raw, _, err := store.read(ctx, livePath(m), metadataLimit); err != nil || string(raw) != "null" {
		t.Fatal("reactivated live pointer", err)
	}
}

func TestS3RejectedStageLeavesAcceptedKeyAvailable(t *testing.T) {
	work := os.Getenv("METIS_EXECUTOR_ARCHIVE")
	if work == "" || os.Getenv("M7_ORIGIN") == "" {
		t.Skip("requires an indexed bridge archive and an S3 origin")
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(work, "executor-db"))); err != nil {
		t.Fatal(err)
	}
	idx, err := indexer.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	db, err := pebble.Open(t.TempDir(), &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	store := acceptanceStore(t)
	var m Manifest
	raw, err := os.ReadFile(filepath.Join(work, "static-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(work, "static-stage")
	evidence, err := os.ReadFile(filepath.Join(stage, "v1/root-evidence", m.Evidence.Hex()+".bin"))
	if err != nil {
		t.Fatal(err)
	}
	recordKey := fmt.Sprintf(evidenceObjectPath, m.Evidence)
	_, opening, err := bridge.DecodeRootEvidence(evidence)
	if err != nil {
		t.Fatal(err)
	}
	pub := Publisher{Index: idx, Ledger: db, Store: store}
	task := Task{Height: opening.Height, Stage: stage, Manifest: m}
	deny := errors.New("frozen Accepted binding rejected")
	_, err = pub.prepare(task, func(frozenEvidence) error { return deny })
	if !errors.Is(err, deny) {
		t.Fatal(err)
	}
	messageKey := fmt.Sprintf("v1/trees/%s/epochs/%d/messages/0", m.Tree, m.Epoch)
	tileKey, err := (imt.Tile{Width: uint16(min(m.Count, imt.TileCapacity))}).Path(imt.TileSpace{TileFormatVersion: m.TileFormatVersion, Tree: m.Tree, Epoch: m.Epoch})
	if err != nil {
		t.Fatal(err)
	}
	missing := func(keys ...string) {
		t.Helper()
		for _, key := range keys {
			if _, _, err := store.read(t.Context(), key, metadataLimit); !code(err, "NoSuchKey", "NotFound") {
				t.Fatalf("unexpected object %s on denied publication: %v", key, err)
			}
		}
	}
	missing(recordKey, messageKey, tileKey)
	it, err := db.NewIter(nil)
	if err != nil {
		t.Fatal(err)
	}
	if it.First() {
		t.Errorf("unverified stage changed publication ledger: %s", it.Key())
	}
	if err = errors.Join(it.Error(), it.Close()); err != nil {
		t.Fatal(err)
	}
	// Lose the route after the store receives the authenticated dependencies.
	refKey := fmt.Sprintf("v1/rootrefs/%s.bin", m.RootRef)
	checks := 0
	upload, err := pub.prepare(task, func(frozenEvidence) error {
		checks++
		if checks == 1 {
			return nil
		}
		for _, key := range []string{recordKey, messageKey, tileKey} {
			if _, _, err := store.read(t.Context(), key, 1<<20); err != nil {
				t.Fatalf("final recheck preceded dependency %s: %v", key, err)
			}
		}
		return deny
	})
	if err != nil {
		t.Fatal(err)
	}
	err = upload.write(t.Context(), publicationCursor{ledger: db})
	if !errors.Is(err, deny) || checks != 2 {
		t.Fatalf("final route recheck: calls=%d err=%v", checks, err)
	}
	missing(refKey, catalogDirs(m)[0]+"/index.json", catalogDirs(m)[1]+"/index.json")
}
