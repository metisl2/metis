package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
)

func TestFetchBlobFromMirrors(t *testing.T) {
	root := "../../spec/testvectors/da/segment/"
	v, err := jsonfile.Read[struct{ BlobVersionedHashes []common.Hash }](root + "manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(root + "blob.bin")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/good" {
			_, _ = w.Write(raw)
			return
		}
		_, _ = w.Write(make([]byte, len(raw)))
	}))
	defer server.Close()
	args := []string{v.BlobVersionedHashes[0].Hex(), server.URL + "/bad"}
	var dst bytes.Buffer
	if err := fetchBlob(t.Context(), args, &dst); !errors.Is(err, errInvalidMirrorBlob) || dst.Len() != 0 {
		t.Fatalf("corrupt mirror diagnosis: %v", err)
	}
	if err := fetchBlob(t.Context(), append(args, server.URL+"/good"), &dst); err != nil || !bytes.Equal(dst.Bytes(), raw) {
		t.Fatal("failed to recover authenticated Blob", err)
	}
}
