package rpc_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

func TestRecoveredSettlementRPC(t *testing.T) {
	dir := os.Getenv("METIS_RECOVERED_SETTLEMENT")
	if dir == "" {
		t.Skip("requires recovered settlement archive")
	}
	n, err := metisnode.OpenNode(filepath.Join(dir, "recovered"), testgenesis.Approved(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	producer, err := metisnode.OpenNode(filepath.Join(dir, "producer"), testgenesis.Approved(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = producer.Close() }()
	for h := uint64(1); h <= producer.Head().H; h++ {
		want, err := producer.Records().InstalledHeadAt(h)
		if err != nil {
			t.Fatal(err)
		}
		got, err := n.Records().InstalledHeadAt(h)
		if err != nil || got != want {
			t.Fatalf("recovered joint commit at %d differs: %+v, %v", h, got, err)
		}
	}
	opened, err := jsonfile.Read[publication.Settlement](filepath.Join(dir, "next.verified-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	route, err := jsonfile.Read[struct{ Network, Instance common.Hash }](filepath.Join(dir, "route.json"))
	if err != nil {
		t.Fatal(err)
	}
	replayed := n.Head()
	// StateAnchor has no timestamp. Replay recovers it from the records.
	if opened.Accepted.BlockAnchor != replayed.BlockAnchor() {
		t.Fatal("publication endpoint differs from recovered head")
	}
	labels := protocol.SettlementFacts{Network: route.Network, Instance: route.Instance, Genesis: n.Records().GenesisHead().BlockID,
		Finalized: new(replayed.BlockAnchor()), Accepted: new(replayed.BlockAnchor()), AcceptedID: opened.AcceptedID, FinalizedID: opened.AcceptedID, AcceptedOutbox: &opened.Accepted.Outbox,
		FinalizedRecords: []protocol.FinalizedRange{{Head: replayed.BlockAnchor(), ID: opened.AcceptedID, Outbox: &opened.Accepted.Outbox}}}

	if err := n.PublishSettlement(labels); err != nil {
		t.Fatal(err)
	}
	p, err := txpool.New(n.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	s, err := metisrpc.NewServer(n.InstalledView, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	client := rpc.DialInProc(s)
	defer client.Close()
	for h := uint64(1); h <= replayed.H; h++ {
		want, err := producer.Records().InstalledReplay(h)
		if err != nil {
			t.Fatal(err)
		}
		expected, err := protocol.MarshalSSZ(&want)
		if err != nil {
			t.Fatal(err)
		}
		var got hexutil.Bytes
		local, err := n.Records().InstalledReplay(h)
		if err != nil || !local.EqualPublic(&want) {
			t.Fatal("public projection", h, err)
		}
		err = client.CallContext(t.Context(), &got, "metis_getReplayRecord", hexutil.Uint64(h))
		if protocol.CommitResult(want.Header.Kind) == protocol.InvalidPayload {
			if !local.PublicOnly() || err == nil || err.Error() != protocol.ErrMissingCandidate.Error() || len(got) > 0 {
				t.Fatal("advertised unavailable native replay", h, err)
			}
		} else if err != nil || !bytes.Equal(got, expected) {
			t.Fatalf("unsigned replay RPC differs at H%d: %v", h, err)
		}
		if err := client.CallContext(t.Context(), &got, "metis_getSignedRecord", hexutil.Uint64(h)); err == nil {
			t.Fatalf("signed record RPC fabricated a result at H%d", h)
		}
		control, err := producer.InstalledView().SystemCalls(t.Context(), h)
		if err != nil || control == nil || (len(control.Calls) > 0) != (protocol.CommitResult(want.Header.Kind) == protocol.Normal) {
			t.Fatalf("invalid signed system call control at H%d: %v", h, err)
		}
		wantCalls, err := json.Marshal(control)
		if err != nil {
			t.Fatal(err)
		}
		var calls json.RawMessage
		if err := client.CallContext(t.Context(), &calls, "metis_getSystemCalls", hexutil.Uint64(h)); err != nil || !bytes.Equal(calls, wantCalls) {
			t.Errorf("recovered system calls differ at H%d: %v", h, err)
		}
	}

	var view metisrpc.SettlementHeads
	if err = client.CallContext(t.Context(), &view, "metis_getSettlementHeads"); err != nil {
		t.Fatal(err)
	}
	head := n.Head()
	if view.Local != head || view.Finalized == nil || view.Accepted == nil || view.Finalized.BlockID != head.BlockID || view.Accepted.BlockID != head.BlockID || view.FinalizedID != view.AcceptedID || view.AcceptedID != opened.AcceptedID {
		t.Fatalf("incorrect settlement view %+v", view)
	}
	for _, tag := range []string{"safe", "finalized"} {
		var vaults metisrpc.FeeVaults
		if err := client.CallContext(t.Context(), &vaults, "metis_getFeeVaults", tag); err != nil || vaults.BlockHash != head.ExecutionHash || !vaults.Safe || !vaults.Accepted || !vaults.Finalized {
			t.Fatalf("%s vault settlement coverage %+v: %v", tag, vaults, err)
		}
		var block struct{ Hash common.Hash }
		if err = client.CallContext(t.Context(), &block, "eth_getBlockByNumber", tag, false); err != nil || block.Hash != head.ExecutionHash {
			t.Fatalf("%s block %v: %v", tag, block, err)
		}
		var history struct {
			OldestBlock hexutil.Uint64
			BaseFee     []*hexutil.Big `json:"baseFeePerGas"`
		}
		if err := client.CallContext(t.Context(), &history, "eth_feeHistory", "0x1", tag, []float64{}); err != nil {
			t.Fatal(err)
		}
		if uint64(history.OldestBlock) != head.E || len(history.BaseFee) != 2 || history.BaseFee[0].ToInt().Cmp(n.CurrentHeader().BaseFee) != 0 {
			t.Fatalf("%s fee history disagrees with settled execution header: %+v", tag, history)
		}
		var logs, want []*types.Log
		if err = client.CallContext(t.Context(), &logs, "eth_getLogs", map[string]string{"fromBlock": tag, "toBlock": tag}); err != nil {
			t.Fatal(err)
		}
		if err = client.CallContext(t.Context(), &want, "eth_getLogs", map[string]string{"blockHash": head.ExecutionHash.Hex()}); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(logs, want) {
			t.Fatalf("%s logs disagree with execution identity", tag)
		}
	}
}

func TestSettlementExecutionTags(t *testing.T) {
	image := testgenesis.Approved(t)
	dir := t.TempDir()
	if err := image.Install(dir); err != nil {
		t.Fatal(err)
	}
	node, err := metisnode.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = node.Close() }()
	history := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/consensus-history.tar.gz", history)
	heads := []*protocol.Head{nil}
	for i := 1; i <= 4; i++ {
		raw, err := os.ReadFile(filepath.Join(history, strconv.Itoa(i)+".ssz"))
		if err != nil {
			t.Fatal(err)
		}
		if err := node.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		h := node.Head()
		heads = append(heads, &h)
	}
	heads = append(heads, &protocol.Head{H: 5})
	anchors := make([]*protocol.BlockAnchor, len(heads))
	for i, h := range heads {
		if h != nil {
			anchors[i] = new(h.BlockAnchor())
		}
	}
	pool, err := txpool.New(node.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	server, err := metisrpc.NewServer(node.InstalledView, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	client := rpc.DialInProc(server)
	defer client.Close()
	// Check the exact key set and explicit null values without requiring
	// an object member order. All fields of these objects are scalars.
	fields := func(raw json.RawMessage) map[string]json.RawMessage {
		t.Helper()
		var values map[string]json.RawMessage
		if err := json.Unmarshal(raw, &values); err != nil {
			t.Fatalf("invalid or missing JSON field %q: %v", raw, err)
		}
		return values
	}
	for _, tc := range []struct {
		enabled                bool
		published, final, want int
	}{
		{false, 0, 0, 0}, {false, 0, 2, 0}, {true, 0, 0, 0}, {true, 0, 2, 2}, {true, 3, 2, 3}, {true, 4, 0, 4},
	} {
		v := protocol.SettlementFacts{Network: image.NetworkInstanceID(), Genesis: image.Commitments.GenesisBlockID, Instance: common.Hash{1}, DATracking: tc.enabled, DAFinalized: heads[tc.published], Finalized: anchors[tc.final]}
		if tc.final != 0 {
			v.FinalizedID = common.Hash{4}
		}
		if err := node.PublishSettlement(v); err != nil {
			t.Fatal(err)
		}
		var raw map[string]json.RawMessage
		if err := client.Call(&raw, "metis_getSettlementHeads"); err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(heads[tc.want])
		if err != nil || !reflect.DeepEqual(fields(raw["daFinalized"]), fields(want)) || raw["DATracking"] != nil {
			t.Fatalf("wrong DA JSON %s, want %s: %v", raw["daFinalized"], want, err)
		}
		if tc.final == 0 {
			tags := fields(raw["executionTags"])
			if len(tags) != 2 || string(tags["safe"]) != "null" || string(tags["finalized"]) != "null" {
				t.Fatalf("DA changed execution tags: %s", raw["executionTags"])
			}
		}
	}
	for _, tc := range []struct {
		da, final, safe, wantFinal int
		source                     string
	}{
		{0, 0, 0, 0, ""}, {1, 0, 1, 0, "safeSettlement"}, {0, 2, 2, 2, "finalizedSettlement"},
		{3, 1, 3, 1, "safeSettlement"}, {1, 3, 3, 3, "finalizedSettlement"}, {2, 2, 2, 2, "finalizedSettlement"},
		{4, 1, 4, 1, "safeSettlement"}, {1, 4, 4, 4, "finalizedSettlement"},
		{5, 1, 1, 1, "finalizedSettlement"}, {2, 5, 2, 0, "safeSettlement"},
	} {
		t.Run(fmt.Sprintf("Safe%d_Final%d", tc.da, tc.final), func(t *testing.T) {
			v := protocol.SettlementFacts{Network: image.NetworkInstanceID(), Genesis: image.Commitments.GenesisBlockID, Instance: common.Hash{1}, SafeView: common.Hash{2}, CanonicalView: common.Hash{3}, Safe: anchors[tc.da], Finalized: anchors[tc.final]}
			if tc.da != 0 {
				v.SafeID = common.Hash{5}
			}
			if tc.final != 0 {
				v.FinalizedID = common.Hash{4}
			}
			if err := node.PublishSettlement(v); err != nil {
				t.Fatal(err)
			}
			var result metisrpc.SettlementHeads
			if err := client.Call(&result, "metis_getSettlementHeads"); err != nil {
				t.Fatal(err)
			}
			for _, x := range []struct {
				name   string
				tag    *metisrpc.ExecutionTag
				want   int
				source string
			}{{"safe", result.ExecutionTags.Safe, tc.safe, tc.source}, {"finalized", result.ExecutionTags.Finalized, tc.wantFinal, ""}} {
				var block metisrpc.ExecutionTag
				err := client.Call(&block, "eth_getBlockByNumber", x.name, false)
				if x.want == 0 {
					if x.tag != nil || err == nil || !strings.Contains(err.Error(), "execution anchor not reached") {
						t.Fatalf("%s: %+v, %v", x.name, x.tag, err)
					}
					continue
				}
				h := heads[x.want]
				if err != nil || x.tag == nil || x.tag.Source != x.source || uint64(x.tag.Number) != h.E || x.tag.Hash != h.ExecutionHash || block.Number != x.tag.Number || block.Hash != x.tag.Hash {
					t.Fatalf("%s: %+v, block %+v, want %+v (%s), %v", x.name, x.tag, block, h, x.source, err)
				}
			}
		})
	}
}
