package node

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	gethnode "github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
)

// The same installed prefix, mixed CL/EL suffix and final marker must produce
// the same event stream, regardless of the evidence used to install the suffix.
func TestInstalledRangeSubscriptions(t *testing.T) {
	img := testgenesis.Approved(t)
	f := newRequestNodes(t, img)
	address := crypto.CreateAddress(fixtureAddress(f.other), 0)
	// Deploy a contract that emits the execution block number on each call.
	init := common.FromHex("0x6007600a5f3960075ff3435f5260205fa0")
	call := func(nonce uint64) []byte { return f.resourceTx(nonce, 5_000_000, &address, nil) }
	f.normal(f.resourceTx(0, 5_000_000, nil, init), call(1))
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1}, Deliver: func(ctx context.Context, s protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
		return consensus.Delivery{WindowClosed: true}, f.clock.WaitUntil(ctx, s.Selection.RevealDeadline)
	}})
	f.normal(call(2))
	f.normal(call(3))
	head := f.n.Head()
	if head.H != 4 || head.E != 3 {
		t.Fatalf("expected one CL-only height, got %+v", head)
	}
	verifier, proof, load := installedTestRange(t, f.n, 1, 4)
	var raw [][]byte
	for _, step := range f.steps {
		raw = append(raw, step.Record)
	}
	manifest, _, err := da.BuildBatch(raw, img.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	settled := da.SettledManifests{manifest}
	id, err := settled.ID()
	if err != nil {
		t.Fatal(err)
	}
	box, err := f.n.InstalledOutbox(head)
	if err != nil {
		t.Fatal(err)
	}
	record := protocol.FinalizedRange{Head: head.BlockAnchor(), ID: common.Hash{1}, BatchCommitment: id, RegisteredID: common.Hash{2}, HistoryVersion: 1, Outbox: &box}
	view := protocol.SettlementFacts{Network: img.NetworkInstanceID(), Genesis: img.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: new(head.BlockAnchor()), FinalizedID: record.ID, FinalizedRecords: []protocol.FinalizedRange{record}}
	f.normal(call(4))
	t.Run("restart", func(t *testing.T) {
		path := t.TempDir()
		n := installed(t, path, img)
		if err := n.InstallSignatureRange(t.Context(), verifier, &proof, load); err != nil {
			t.Fatal(err)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		n, err := OpenNode(path, img)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = n.Close() })
		if n.History().Head() != head {
			t.Fatal("restart lost installed range")
		}
		check := watchExecution(t, n, address)
		if err := n.InstallSignatureRange(t.Context(), verifier, &proof, nil); err != nil {
			t.Fatal(err)
		}
		if err := n.Import(t.Context(), f.steps[4].Record); err != nil {
			t.Fatal(err)
		}
		check()
	})
	for _, mode := range []string{"individual", "signature", "finalized"} {
		t.Run(mode, func(t *testing.T) {
			n := installed(t, t.TempDir(), img)
			t.Cleanup(func() { _ = n.Close() })
			check := watchExecution(t, n, address)
			ctx := t.Context()
			if err := n.Import(ctx, raw[0]); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "individual":
				for _, b := range raw[1:] {
					if err := n.Import(ctx, b); err != nil {
						t.Fatal(err)
					}
				}
			case "signature":
				bad := proof
				bad.Proof = []byte{0}
				if err := n.InstallSignatureRange(ctx, verifier, &bad, load); err == nil || n.History().Head().H != 1 {
					t.Fatal("accepted bad proof")
				}
				if err := n.InstallSignatureRange(ctx, verifier, &proof, load); err != nil {
					t.Fatal(err)
				}
				if err := n.InstallSignatureRange(ctx, verifier, &proof, nil); err != nil {
					t.Fatal(err)
				}
			case "finalized":
				n.coordinator.VerifyFinality = fixtureFinality
				if err := n.PublishSettlement(view); err != nil {
					t.Fatal(err)
				}
				if err := n.InstallFinalizedRange(ctx, settled, load, false); err != nil {
					t.Fatal(err)
				}
				if err := n.InstallFinalizedRange(ctx, settled, nil, false); err != nil {
					t.Fatal(err)
				}
			}
			if n.History().Head() != head {
				t.Fatal("installed head differs")
			}
			// A later ordinary block bounds the check for duplicate notifications.
			if err := n.Import(ctx, f.steps[4].Record); err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}

func watchExecution(t *testing.T, n *Node, address common.Address) func() {
	t.Helper()
	first := n.History().Head().E + 1
	var events metisrpc.Subscriptions
	t.Cleanup(events.Wait)
	open := func(context.Context) (metisrpc.InstalledView, func(), error) {
		return n.InstalledView(), func() {}, nil
	}
	apis := metisrpc.APIs(n.InstalledView, open, nil, nil, &events)
	n.OnExecutionHead = events.Publish
	ws := rpc.NewServer()
	if err := gethnode.RegisterApis(apis, nil, ws); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ws.Stop)
	httpd := httptest.NewServer(ws.WebsocketHandler(nil))
	t.Cleanup(httpd.Close)
	// Keep the socket below the platform's Unix path limit.
	dir, err := os.MkdirTemp("", "rpc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	ln, ipc, err := rpc.StartIPCEndpoint(socket, apis)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ipc.Stop)
	t.Cleanup(func() { _ = ln.Close() })
	type stream struct {
		client *rpc.Client
		heads  chan *types.Header
		logs   chan types.Log
	}
	var streams []stream
	for _, url := range []string{"ws" + strings.TrimPrefix(httpd.URL, "http"), socket} {
		client, err := rpc.DialContext(t.Context(), url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)
		s := stream{client, make(chan *types.Header, 8), make(chan types.Log, 8)}
		if _, err := client.EthSubscribe(t.Context(), s.heads, "newHeads"); err != nil {
			t.Fatal(err)
		}
		if _, err := client.EthSubscribe(t.Context(), s.logs, "logs", map[string]common.Address{"address": address}); err != nil {
			t.Fatal(err)
		}
		streams = append(streams, s)
	}
	return func() {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for i, s := range streams {
			transport := []string{"ws", "ipc"}[i]
			var logs []types.Log
			if err := s.client.CallContext(ctx, &logs, "eth_getLogs", map[string]any{"address": address, "fromBlock": hexutil.Uint64(first), "toBlock": "0x4"}); err != nil || uint64(len(logs)) != 5-first {
				t.Fatalf("%s history %v: %v", transport, logs, err)
			}
			for j, want := range logs {
				h := receiveRPCResult(t, ctx, s.heads)
				l := receiveRPCResult(t, ctx, s.logs)
				if want.BlockNumber != first+uint64(j) || h.Hash() != want.BlockHash || !reflect.DeepEqual(l, want) {
					t.Errorf("%s expected E%d, got head E%d log E%d", transport, first+uint64(j), h.Number, l.BlockNumber)
					break
				}
			}
		}
	}
}
