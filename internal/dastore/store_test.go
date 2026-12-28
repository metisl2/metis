package dastore

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
)

func TestArchiveConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.json")
	if err := os.WriteFile(path, []byte(`{"Bucket":"archive","Region":"us-east-1","Preffix":"official"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), path); err == nil || !strings.Contains(err.Error(), `unknown field "Preffix"`) {
		t.Fatalf("expected the invalid archive prefix field to be rejected: %v", err)
	}
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	for _, raw := range []string{
		"null", "[]", "{}", `[{"Bucket":"archive","Region":"us-east-1"}]`,
		`{"Bucket":"archive","Region":"us-east-1","Endpoint":"https://"}`,
		`{"Bucket":"archive","Region":"us-east-1","Endpoint":"http://:9000"}`,
		`{"Bucket":"archive","Region":"us-east-1","Endpoint":"https://s3.example?x=1"}`,
		`{"Bucket":"archive","Region":"us-east-1","Endpoint":"https://user@s3.example"}`,
		`{"Bucket":"archive","Region":"us-east-1","Endpoint":"https://s3.example/#fragment"}`,
		`{"Bucket":"archive","Region":"us-east-1","Prefix":"a/../b"}`,
	} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(t.Context(), path); err == nil {
			t.Fatal("accepted invalid config", raw)
		}
	}
	for _, raw := range []string{
		`{"Bucket":"archive","Region":"us-east-1","Prefix":"official"}`,
		`{"Bucket":"archive","Region":"us-east-1","Endpoint":"http://[::1]:9000/s3","Prefix":"/v1..2/"}`,
	} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(t.Context(), path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestArchiveRequiresCompleteBatch(t *testing.T) {
	var blobs [2]kzg4844.Blob
	blobs[1][31] = 1
	hashes, err := da.BlobHashes(blobs[:])
	if err != nil {
		t.Fatal(err)
	}
	m := da.BatchManifest{
		NetworkInstanceID: common.Hash{1}, EncodedLength: da.BlobCapacity + 1,
		BlobHashesRoot: da.BlobHashRoot(hashes),
	}
	id := common.Hash{2}
	key := "/archive/" + BlobKey(m.NetworkInstanceID, id, 1)
	manifestKey := "/archive/" + ManifestKey(m.NetworkInstanceID, id)
	var lock sync.Mutex
	objects := make(map[string][]byte)
	failBlob, loseReply := true, true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		if r.Method == http.MethodGet {
			data, ok := objects[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
			return
		}
		if r.Method != http.MethodPut || r.Header.Get("If-None-Match") != "*" {
			t.Error("expected a conditional PUT")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if failBlob && r.URL.Path == key {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if _, exists := objects[r.URL.Path]; exists {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		objects[r.URL.Path] = data
		if loseReply {
			loseReply = false
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client := s3.NewFromConfig(aws.Config{
		Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
		Retryer: func() aws.Retryer { return aws.NopRetryer{} },
	}, func(o *s3.Options) {
		o.UsePathStyle = true
		o.BaseEndpoint = &server.URL
	})
	store := Store{client, Target{Bucket: "archive"}}
	load := func(_ context.Context, i int) ([]byte, error) { return blobs[i][:], nil }
	if err := store.Archive(t.Context(), m, id, hashes, load); err == nil || !strings.Contains(err.Error(), "archive") || !strings.Contains(err.Error(), "Blob 1") {
		t.Fatal("failed Blob write must block the Batch", err)
	}
	lock.Lock()
	_, committed := objects[manifestKey]
	failBlob = false
	lock.Unlock()
	if committed {
		t.Fatal("manifest written before all Blobs")
	}
	load = func(_ context.Context, i int) ([]byte, error) {
		if i != 1 {
			t.Errorf("retry ignored verified Blob %d", i)
		}
		return blobs[i][:], nil
	}
	if err := store.Archive(t.Context(), m, id, hashes, load); err != nil {
		t.Fatal("retry after uncertain write and missing Blob", err)
	}
	got, err := store.ReadBlob(t.Context(), m, id, 1, hashes[1])
	matched, matchErr := da.MatchBlob(blobs[1][:], hashes[1])
	if err != nil || matchErr != nil || got != matched {
		t.Fatal("verified archive read failed", err)
	}
	lock.Lock()
	objects[key] = bytes.Repeat([]byte{0xff}, len(blobs[1]))
	lock.Unlock()
	if err := store.Archive(t.Context(), m, id, hashes, load); err == nil || !strings.Contains(err.Error(), "immutable object") {
		t.Fatal("conflicting immutable bytes must block the Batch", err)
	}
	if _, err = store.ReadBlob(t.Context(), m, id, 1, hashes[1]); err == nil {
		t.Fatal("corrupt archive accepted")
	}
}
