package bridgeclient

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/protocol/bridge"
)

// Compare to cast calldata for two ranges sharing one root. The first call
// opens the tuple at H2. The second uses the cache and reverses range order.
func TestExecuteMessages(t *testing.T) {
	var fixture struct {
		Source  bridge.SourceDomain
		Next    common.Hash
		Objects map[string]hexutil.Bytes
		Batch   struct {
			AcceptedID    common.Hash
			First, Cached hexutil.Bytes
		}
	}
	raw, err := os.ReadFile("../../spec/testvectors/executor/static-discovery.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := fixture.Objects[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	defer origin.Close()
	base, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	var ranges [2]Proof
	for i := range ranges {
		ranges[i], err = BuildRange(t.Context(), origin.Client(), base, fixture.Source, fixture.Next, uint64(i), 1, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
	}
	opening := bridge.RootProof{Height: 2, AcceptedID: fixture.Batch.AcceptedID}
	open := func(Proof) (bridge.RootProof, error) { return opening, nil }
	data, err := batchCalldata(ranges[:], open)
	if err != nil || !bytes.Equal(data, fixture.Batch.First) {
		t.Fatal("first authentication calldata differs", err)
	}
	opening = bridge.RootProof{}
	data, err = batchCalldata([]Proof{ranges[1], ranges[0]}, open)
	if err != nil || !bytes.Equal(data, fixture.Batch.Cached) {
		t.Fatal("cached execution calldata differs", err)
	}
	for _, invalid := range [][]Proof{nil, {ranges[0], ranges[0]}, make([]Proof, scheduler.MaxBatchRanges+1), {{Envelopes: make([]hexutil.Bytes, scheduler.MaxBatchMessages+1)}}} {
		if _, err = batchCalldata(invalid, open); err == nil {
			t.Fatal("accepted invalid execution batch")
		}
	}
}
