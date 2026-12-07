package dastore

import (
	"bytes"
	"crypto/sha256"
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

func TestArchiveConfigurationRejectsUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archives.json")
	if err := os.WriteFile(path, []byte(`[{"Bucket":"archive","Region":"us-east-1","Preffix":"official"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), path); err == nil || !strings.Contains(err.Error(), `unknown field "Preffix"`) {
		t.Fatalf("expected the invalid archive prefix field to be rejected: %v", err)
	}
}

func TestArchiveRequiresEveryReplica(t *testing.T) {
	var blobs [2]kzg4844.Blob
	blobs[1][31] = 1
	m := da.BatchManifest{NetworkInstanceID: common.Hash{1}}
	for _, blob := range blobs {
		c, err := kzg4844.BlobToCommitment(&blob)
		if err != nil {
			t.Fatal(err)
		}
		m.BlobVersionedHashes = append(m.BlobVersionedHashes, kzg4844.CalcBlobHashV1(sha256.New(), &c))
	}
	id := common.Hash{2}
	key := "/second/" + BlobKey(m.NetworkInstanceID, id, 1)
	manifestKey := "/second/" + ManifestKey(m.NetworkInstanceID, id)
	var lock sync.Mutex
	objects := make(map[string][]byte)
	failSecond, loseReply := true, true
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
		if failSecond && r.URL.Path == key {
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
	set := Archives{{client, Target{Bucket: "first"}}, {client, Target{Bucket: "second"}}}
	if err := set.Archive(t.Context(), m, id, blobs[:]); err == nil || !strings.Contains(err.Error(), "second") || !strings.Contains(err.Error(), "Blob 1") {
		t.Fatal("required replica failure must block the Batch", err)
	}
	lock.Lock()
	_, committed := objects[manifestKey]
	failSecond = false
	lock.Unlock()
	if committed {
		t.Fatal("manifest written to incomplete replica")
	}
	if err := set.Archive(t.Context(), m, id, blobs[:]); err != nil {
		t.Fatal("retry after uncertain write/partial replica", err)
	}
	lock.Lock()
	objects[key] = bytes.Repeat([]byte{0xff}, len(blobs[1]))
	lock.Unlock()
	if err := set.Archive(t.Context(), m, id, blobs[:]); err == nil || !strings.Contains(err.Error(), "immutable object") {
		t.Fatal("conflicting immutable bytes must block the Batch", err)
	}
	got, err := (Archives{set[1], set[0]}).ReadBlob(t.Context(), m, id, 1)
	if err != nil || got != blobs[1] {
		t.Fatal("corrupt first replica prevented verified fallback", err)
	}
}
