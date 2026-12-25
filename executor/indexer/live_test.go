package indexer

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

func TestInstalledBridgeArchive(t *testing.T) {
	archiveDir := os.Getenv("METIS_INDEX_ARCHIVE")
	if archiveDir == "" {
		t.Skip("requires a signed bridge archive and its Full snapshot")
	}
	work, fullDir := os.Getenv("METIS_BRIDGE_RUN"), os.Getenv("METIS_INDEX_SNAPSHOT")
	if work == "" || fullDir == "" {
		t.Fatal("METIS_BRIDGE_RUN and METIS_INDEX_SNAPSHOT are required with METIS_INDEX_ARCHIVE")
	}
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	serve := func(dir string) (*metisnode.Node, *gethrpc.Client) {
		n, err := metisnode.OpenNode(dir, image)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = n.Close() })
		pool, err := txpool.New(n.InstalledView, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		s, err := metisrpc.NewServer(n.InstalledView, pool, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Stop)
		c := gethrpc.DialInProc(s)
		t.Cleanup(c.Close)
		return n, c
	}
	_, archive := serve(archiveDir)
	n, client := serve(fullDir)
	if _, err = n.Records().InstalledHeadAt(0); err == nil {
		t.Fatal("expected source history to be absent before snapshot")
	}
	dir := t.TempDir()
	var prev Snapshot
	for i := range 2 {
		x, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if _, err = x.Sync(t.Context(), image, client, nil); err == nil || err.Error() != "consensus history before snapshot unavailable" {
				t.Fatalf("index without pre-snapshot history: %v", err)
			}
		}
		var cancel context.CancelFunc
		var stalled chan error
		if i == 0 {
			// Hold the Ethereum source at its first authenticated header read.
			entered := make(chan struct{})
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				<-release
			}))
			defer server.Close()
			defer close(release)
			ctx, stop := context.WithCancel(t.Context())
			cancel = stop
			defer stop()
			stalled = make(chan error, 1)
			go func() {
				_, err := x.SyncEthereum(ctx, image, l1source.Reference{ExecutionURL: server.URL})
				stalled <- err
			}()
			select {
			case <-entered:
			case err := <-stalled:
				t.Fatalf("Ethereum sync exited before the first header read: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		result, err := x.Sync(t.Context(), image, client, archive)
		if i == 0 {
			select {
			case e := <-stalled:
				t.Fatal("source failure delayed the other direction", e)
			default:
			}
			cancel()
			if e := <-stalled; e == nil {
				t.Fatal("Ethereum index advanced through a stalled request")
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		want, err := n.InstalledOutbox(n.Head())
		if err != nil || !want.Present || want.Count == 0 || result.Checkpoint != want || result.Head != n.Head() {
			t.Fatal(result, want, err)
		}
		domain, capacity, _ := image.OutboxProfile()
		epoch, err := imt.NewEpoch(capacity)
		if err != nil {
			t.Fatal(err)
		}
		for nonce := result.Root.EpochStartNonce; nonce < want.Count; nonce++ {
			raw, err := x.Envelope(want.Identity, nonce)
			if err != nil {
				t.Fatal(err)
			}
			_, _, ids, err := bridge.DecodeGeneric(domain, nonce, raw)
			if err != nil {
				_, _, ids, err = bridge.DecodeAsset(domain, nonce, raw)
			}
			if err != nil {
				t.Fatal(nonce, err)
			}
			message, err := x.Message(ids.MessageID)
			if err != nil || message.SourceNonce != nonce || !bytes.Equal(message.Envelope, raw) || message.SourceDomain != want.Identity || message.Receipt.FeeVersion == 0 {
				t.Fatal("missing source receipt after archive recovery", nonce, err)
			}
			if err = epoch.Append(ids.Leaf); err != nil {
				t.Fatal(err)
			}
		}
		if epoch.Root() != want.Root {
			t.Fatal("durable envelope root mismatch")
		}
		count := result.Root.EpochCount
		wantTile, err := epoch.Bytes(imt.Tile{Width: uint16(min(imt.TileCapacity, count))})
		if err != nil {
			t.Fatal(err)
		}
		tile, err := x.Tile(want.Identity, result.Root.Epoch, count, 0, 0)
		if err != nil || !bytes.Equal(tile, wantTile) {
			t.Fatalf("durable tile differs from reconstructed epoch: %v", err)
		}
		if err = x.Close(); err != nil {
			t.Fatal(err)
		}
		if i != 0 && result != prev {
			t.Fatal("reopen changed cursor")
		}
		prev = result
	}
	t.Logf("indexed H%d/E%d Outbox %s count %d", prev.Head.H, prev.Head.E, prev.Checkpoint.Root, prev.Checkpoint.Count)
}

// TestEthereumSealedOpening runs on an indexed fresh ETH/METIS bridge with K=1.
func TestEthereumSealedOpening(t *testing.T) {
	work := os.Getenv("METIS_INDEX_SEALED")
	if work == "" {
		t.Skip("requires a live archived ETH/METIS settlement run")
	}
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	_, ref, err := l1source.ReadReferences(filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	x, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := x.SyncEthereum(t.Context(), image, ref)
	if err = errors.Join(err, x.Close()); err != nil {
		t.Fatal(err)
	}
	if s.Root.EpochCapacity != 1 || s.Root.Epoch < 1 {
		t.Fatal("sealed root required", s)
	}
	client, err := ethclient.DialContext(t.Context(), ref.ExecutionURL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	preview, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	checkLockedSources(t, work, preview, client)
	want, proof, err := preview.HistoricalEthereumOpening(t.Context(), client, image, s.Number, s.Root.SourceDomain, 0)
	if err = errors.Join(err, preview.Close()); err != nil {
		t.Fatal(err)
	}
	x, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	if _, err = x.EthereumOpening(s.Number, s.Root.SourceDomain, 0); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("preview populated the historical proof cache", err)
	}
	root, opening, err := x.HistoricalEthereumOpening(t.Context(), client, image, s.Number, s.Root.SourceDomain, 0)
	if err != nil {
		t.Fatal(err)
	}
	if root != want || !reflect.DeepEqual(opening, proof) {
		t.Fatal("preview and persisted opening differ")
	}
	if root.Epoch != 0 || root.RootGlobalCount != 1 || root.Root == s.Root.Root || len(opening.CountProof) == 0 || len(opening.RootProof) == 0 {
		t.Fatal(root)
	}
	offline, again, err := x.HistoricalEthereumOpening(t.Context(), nil, image, s.Number, s.Root.SourceDomain, 0)
	if err != nil || offline != root || !reflect.DeepEqual(opening, again) {
		t.Fatal("sealed opening after archive offline", err)
	}
	t.Logf("finalized header %d epoch 0 count 1 root %s", s.Number, root.Root)
}

// Compare the index to the wallet's recorded source transactions. Query the
// original receipts independently to locate the exact log in each block.
func checkLockedSources(t *testing.T, work string, index *Index, client *ethclient.Client) {
	t.Helper()
	wallet, err := jsonfile.Read[struct {
		Sends []struct {
			Hash, MessageID common.Hash
			Envelope        hexutil.Bytes
			FeeVersion      uint64 `json:"feeVersion,string"`
			FeeAmount       string
		}
	}](filepath.Join(work, "asset-locked.json"))
	if err != nil || len(wallet.Sends) != 2 {
		t.Fatal("missing wallet deposits", err)
	}
	for _, send := range wallet.Sends {
		msg, err := index.Message(send.MessageID)
		if err != nil || !bytes.Equal(msg.Envelope, send.Envelope) {
			t.Fatal("wallet source bytes", send.MessageID, err)
		}
		at := msg.Receipt
		if at.TransactionHash != send.Hash || at.FeeVersion != send.FeeVersion || at.FeeAmount.String() != send.FeeAmount {
			t.Fatal("wallet source charge", at, send)
		}
		r, err := client.TransactionReceipt(t.Context(), send.Hash)
		if err != nil || r.BlockHash != at.BlockHash || uint64(r.TransactionIndex) != at.TransactionIndex {
			t.Fatal("wallet source block", send.Hash, err)
		}
		found := false
		for _, l := range r.Logs {
			if uint64(l.Index) == at.LogIndex && len(l.Topics) == 4 && l.Topics[0] == bridge.MessageAppendedID && l.Topics[1] == send.MessageID {
				found = true
			}
		}
		if !found {
			t.Fatal("wallet source log", send.Hash, at)
		}
		t.Logf("source nonce %d, transaction %s, log %d, service fee v%d %s", msg.SourceNonce, at.TransactionHash, at.LogIndex, at.FeeVersion, at.FeeAmount)
	}
}
