package replay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/l1source"
)

func TestReplayBlobBeaconCopies(t *testing.T) {
	var wanted, wrong kzg4844.Blob
	wanted[31] = 7
	hashes, err := da.BlobHashes([]kzg4844.Blob{wanted})
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	beacon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/eth/v1/beacon/blobs/1":
			http.NotFound(w, r)
		case "/eth/v1/beacon/blobs/2":
			_ = json.NewEncoder(w).Encode(map[string][]hexutil.Bytes{"data": {wrong[:]}})
		case "/eth/v1/beacon/blobs/3":
			_ = json.NewEncoder(w).Encode(map[string][]hexutil.Bytes{"data": {wrong[:], wanted[:]}})
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer beacon.Close()
	var authority l1source.Authority
	authority.BeaconGenesis.Time = 100
	authority.SlotSeconds = 2
	positions := []publication.BeaconBlobLocation{{Timestamp: 102}, {Timestamp: 104}, {Timestamp: 106, Index: 1}}
	batch := publication.Batch{BlobVersionedHashes: []common.Hash{hashes[0]}, BeaconBlobs: [][]publication.BeaconBlobLocation{positions}}
	sources := BlobSources{Beacon: []l1source.Reference{{BeaconURL: beacon.URL}}}
	got, err := sources.read(t.Context(), authority, batch, 0)
	matched, matchErr := da.MatchBlob(wanted[:], hashes[0])
	if err != nil || matchErr != nil || got != matched || requests.Load() != 3 {
		t.Fatalf("failed to recover after missing and wrong Beacon copies: %v, %v", err, requests.Load())
	}
	batch.BeaconBlobs[0] = positions[:2]
	if _, err := sources.read(t.Context(), authority, batch, 0); err == nil || !strings.Contains(err.Error(), "blob differs from Manifest") {
		t.Fatalf("expected only unavailable or invalid copies: %v", err)
	}
}
