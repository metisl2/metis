package bridgeclient

import (
	"bytes"

	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/internal/jsonfile"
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
	t.Run("tile format only changes offline references", func(t *testing.T) {
		type reference struct {
			Raw hexutil.Bytes
			ID  common.Hash
		}
		v, err := jsonfile.Read[struct {
			Tree, RootIdentity, Evidence   common.Hash
			Full, Partial                  string
			Valid, Unsupported, BadPadding reference
		}]("../../spec/testvectors/imt/tiles.json")
		if err != nil {
			t.Fatal(err)
		}
		if fixture.Next != v.Valid.ID || !bytes.Equal(v.Valid.Raw, fixture.Objects["v1/rootrefs/"+fixture.Next.Hex()+".bin"]) {
			t.Fatal("publication differs from V1 reference")
		}
		space := imt.TileSpace{Tree: v.Tree, TileFormatVersion: imt.TileFormatV1}
		for width, path := range map[uint16]string{256: v.Full, 2: v.Partial} {
			if key, err := (imt.Tile{Width: width}).Path(space); err != nil || key != path {
				t.Fatal(key, err)
			}
		}
		for _, ref := range []reference{v.Unsupported, v.BadPadding} {
			if ref.ID == v.Valid.ID || !bytes.Equal(ref.Raw[:128], v.Valid.Raw[:128]) || common.Hash(ref.Raw[160:]) != v.Evidence {
				t.Fatal("wrong tile isolation fixture")
			}
			fixture.Objects["v1/rootrefs/"+ref.ID.Hex()+".bin"] = ref.Raw
			if _, err := BuildRange(t.Context(), origin.Client(), base, fixture.Source, ref.ID, 0, 1, 1<<20); err == nil || !strings.Contains(err.Error(), "invalid static RootRef") {
				t.Fatal("accepted malformed or unsupported tile format", err)
			}
		}
	})
	var ranges [2]selection
	for i := range ranges {
		ranges[i].Proof, err = BuildRange(t.Context(), origin.Client(), base, fixture.Source, fixture.Next, uint64(i), 1, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
	}
	opening := bridge.RootProof{Height: 2, AcceptedID: fixture.Batch.AcceptedID}
	ranges[0].auth.opening, ranges[1].auth.opening = opening, opening
	data, err := batchCalldata(ranges[:], ExecutionOptions{})
	if err != nil || !bytes.Equal(data, fixture.Batch.First) {
		t.Fatal("first authentication calldata differs", err)
	}
	decoded, err := bridge.BatchInputs(bridge.ExecuteMessagesMethod(), data)
	if err != nil || len(decoded.Ranges) != 2 || decoded.Ranges[0].RootCount != ranges[0].Identity.RootGlobalCount || len(decoded.Ranges[0].RootProof) != 64 || len(decoded.Ranges[1].RootProof) != 0 ||
		decoded.Ranges[1].StartNonce != 1 {
		t.Fatal("dispatcher batch lost root identity or source range", err)
	}
	ranges[0].auth.opening, ranges[1].auth.opening = bridge.RootProof{}, bridge.RootProof{}
	data, err = batchCalldata([]selection{ranges[1], ranges[0]}, ExecutionOptions{})
	if err != nil || !bytes.Equal(data, fixture.Batch.Cached) {
		t.Fatal("cached execution calldata differs", err)
	}
	for _, invalid := range [][]selection{nil, {ranges[0], ranges[0]}, make([]selection, bridge.MaxBatchRanges+1), {{}}} {
		if _, err = batchCalldata(invalid, ExecutionOptions{}); err == nil {
			t.Fatal("accepted invalid execution batch")
		}
	}

	t.Run("wide epoch", func(t *testing.T) {
		epoch, err := imt.NewEpoch(300)
		if err != nil {
			t.Fatal(err)
		}
		p := Proof{Identity: ranges[0].Identity, Evidence: ranges[0].Evidence}
		p.Identity.EpochCapacity = 300
		p.Identity.EpochCount, p.Identity.RootGlobalCount = 257, 257
		var budget int64
		for i := range uint64(257) {
			raw := bytes.Clone(ranges[0].Envelopes[0])

			_, c, err := bridge.DecodeAppended(fixture.Source, i, raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := epoch.Append(c.Leaf); err != nil {
				t.Fatal(err)
			}
			p.Envelopes = append(p.Envelopes, raw)
			budget += int64(len(raw))
		}
		p.Identity.Root = epoch.Root()
		p.Aux, err = epoch.RangeProof(257, 0, 257)
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.Identity.ID()
		if err != nil {
			t.Fatal(err)
		}
		tree := imt.TreeID(p.Identity)
		r := Range{Count: 257, Proof: &p, RootRef: referenceID(imt.RootRefBytes(p.Identity, imt.TileFormatV1, p.Evidence))}
		remaining := budget - 1
		if _, err := r.verifySaved(fixture.Source, tree, &remaining); !errors.Is(err, errEnvelopeBudget) {
			t.Fatal("short envelope budget", err)
		}
		remaining = budget
		verified, err := r.verifySaved(fixture.Source, tree, &remaining)
		if err != nil || remaining != 0 {
			t.Fatal("exact envelope budget", remaining, err)
		}
		data, err := batchCalldata([]selection{{Proof: verified}}, ExecutionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := bridge.BatchInputs(bridge.ExecuteMessagesMethod(), data)
		if err != nil || len(decoded.Ranges) != 1 || len(decoded.Ranges[0].Messages) != 257 || !bytes.Equal(decoded.Ranges[0].Messages[256].Payload, p.Envelopes[256][128:]) {
			t.Fatal("atomic wide batch", err)
		}
		remaining = budget
		p.Identity.Root[0] ^= 1
		if _, err := r.verifySaved(fixture.Source, tree, &remaining); err == nil {
			t.Fatal("wrong root accepted")
		}
		p.Identity.Root[0] ^= 1
		p.Envelopes[256][223] ^= 1
		remaining = budget
		if _, err := r.verifySaved(fixture.Source, tree, &remaining); err == nil {
			t.Fatal("changed message accepted under original proof")
		}
	})
}
