package publication

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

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
	if err = s.Immutable(ctx, obj, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err = s.Immutable(ctx, obj, []byte("other")); err == nil {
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
	h := crypto.Keccak256Hash(tree[:])
	uncertain := Manifest{Tree: h, Count: 1, RootIdentity: h, RootRef: h}
	if err = transient.Discover(ctx, ledger, uncertain); err == nil || !fault.dropped {
		t.Fatal("expected lost catalog acknowledgment", err)
	}
	if err = s.Discover(ctx, ledger, uncertain); err != nil {
		t.Fatal(err)
	}
	uDir := "v1/trees/" + h.Hex() + "/epochs/0/roots"
	rawHead, _, err := s.read(ctx, uDir+"/index.json", metadataLimit)
	var recovered catalogHead
	if err != nil || json.Unmarshal(rawHead, &recovered) != nil {
		t.Fatal("missing recovered head", err)
	}
	rawPage, _, err := s.read(ctx, uDir+"/pages/"+recovered.Page.Hex()+".json", metadataLimit)
	var pageAfterRetry catalogPage
	if err != nil || crypto.Keccak256Hash(rawPage) != recovered.Page || json.Unmarshal(rawPage, &pageAfterRetry) != nil || pageAfterRetry.RootRef != h || pageAfterRetry.Previous != nil {
		t.Fatal("retry failed to recover the single public append", err)
	}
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
	if err = s.repairCatalog(ctx, ledger, uDir, h); err != nil {
		t.Fatal(err)
	}
	restored, _, err := s.read(ctx, pagePath, metadataLimit)
	if err != nil || !bytes.Equal(restored, rawPage) {
		t.Fatal("page repair changed history", err)
	}
	const n = 5
	var wg sync.WaitGroup
	m := make([]Manifest, n)
	for i := range n {
		h := crypto.Keccak256Hash([]byte{byte(i)})
		m[i] = Manifest{Tree: tree, Count: uint64(i + 1), RootIdentity: h, RootRef: h}
		wg.Go(func() {
			if err := s.Discover(ctx, ledger, m[i]); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	if err = s.Discover(ctx, ledger, m[0]); err != nil {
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
		if err := s.SetLive(ctx, *m, m, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetLive(ctx, b, nil, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	raw, _, err := s.read(ctx, livePath(c), metadataLimit)
	var got Manifest
	if err != nil || json.Unmarshal(raw, &got) != nil || got != c {
		t.Fatal("stale withdrawal replaced a newer pointer", err)
	}
	// Replace a displaced endpoint with the surviving lower count. Repeat
	// the old request after a new publication to exercise the CAS guard.
	if err := s.SetLive(ctx, a, &a, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceLive(ctx, a, &b, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceLive(ctx, a, &c, func() error { t.Fatal("obsolete rollback"); return nil }); err != nil {
		t.Fatal(err)
	}
	raw, _, err = s.read(ctx, livePath(b), metadataLimit)
	if err != nil || json.Unmarshal(raw, &got) != nil || got != b {
		t.Fatal("lower reference not restored", err)
	}
	if err = s.SetLive(ctx, b, nil, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	raw, _, err = s.read(ctx, livePath(c), metadataLimit)
	if err != nil || string(raw) != "null" {
		t.Fatal("failed withdrawal", err)
	}
	for _, key := range []string{catalogDirs(c)[0] + "/index.json", catalogDirs(c)[1] + "/index.json", fmt.Sprintf("v1/trees/%s/epochs/0/latest.json", seed), fmt.Sprintf("v1/trees/%s/epochs/0/counts/100", seed)} {
		if _, _, err = s.read(ctx, key, metadataLimit); !code(err, "NoSuchKey", "NotFound") {
			t.Fatal("live publication contaminated archive", err)
		}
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
	evidence, err := os.ReadFile(filepath.Join(stage, "v1/root-evidence", m.RootIdentity.Hex(), m.Evidence.Hex()+".bin"))
	if err != nil {
		t.Fatal(err)
	}
	recordKey := "v1/accepted/" + common.Hash(evidence[64:96]).Hex() + "/record.bin"
	deny := errors.New("frozen Accepted binding rejected")
	err = Publish(t.Context(), idx, binary.BigEndian.Uint64(evidence[56:64]), stage, m, db, store, false, func(context.Context, FrozenEvidence) error { return deny })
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
	err = Publish(t.Context(), idx, binary.BigEndian.Uint64(evidence[56:64]), stage, m, db, store, false, func(context.Context, FrozenEvidence) error {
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
	if !errors.Is(err, deny) || checks != 2 {
		t.Fatalf("final route recheck: calls=%d err=%v", checks, err)
	}
	missing(refKey, catalogDirs(m)[0]+"/index.json", catalogDirs(m)[1]+"/index.json")
}
