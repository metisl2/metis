package rpc_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testarchive"
	metisnode "github.com/metisl2/metis/node"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

func openIntervalArchive(t *testing.T, archive string) (*metisnode.Node, *os.Root) {
	t.Helper()
	if path := os.Getenv("METIS_WITNESS_FIXTURE_ARCHIVE"); path != "" {
		archive = path
	}
	dir := t.TempDir()
	testarchive.Extract(t, archive, dir)
	image, err := genesis.BuildApproved(dir, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	datadir := t.TempDir()
	if err := image.Install(datadir); err != nil {
		t.Fatal(err)
	}
	n, err := metisnode.OpenNode(datadir, image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.Close() })
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return n, root
}

func equalIntervalJSON(t *testing.T, path string, raw []byte) {
	t.Helper()
	var formatted bytes.Buffer
	if err := json.Indent(&formatted, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	formatted.WriteByte('\n')
	got := formatted.Bytes()
	if export := os.Getenv("METIS_WITNESS_FIXTURE_EXPORT"); export != "" {
		target := filepath.Join(export, filepath.Base(filepath.Dir(path)), filepath.Base(path))
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, got, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, got) {
		t.Fatalf("interval JSON differs from %s", path)
	}
}

func TestArchivedWitnessRPC(t *testing.T) {
	for _, sample := range []struct {
		name          string
		height, count uint64
	}{
		{"wallet-interval", 8, 1},
		{"full-block-interval", 6, 4},
		{"state-block-interval", 6, 2},
	} {
		t.Run(sample.name, func(t *testing.T) {
			dir := filepath.Join("../spec/testvectors", sample.name)
			n, archive := openIntervalArchive(t, filepath.Join(dir, "history.tar.gz"))
			if err := n.ReplayDirectory(t.Context(), archive.Name(), sample.height, nil); err != nil {
				t.Fatal(err)
			}
			pool, err := txpool.New(n.InstalledView, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pool.Close() })
			server, err := metisrpc.NewServer(n.InstalledView, pool, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(server.Stop)
			client := rpc.DialInProc(server)
			t.Cleanup(client.Close)
			h := n.CurrentHeader()
			head := n.Head()
			var witness stateless.ExtWitness
			ref := rpc.BlockNumberOrHashWithHash(h.Hash(), true)
			if err := client.CallContext(t.Context(), &witness, "debug_executionWitness", ref); err != nil {
				t.Fatal(err)
			}
			if len(witness.State) == 0 || len(witness.Headers) == 0 || witness.Headers[len(witness.Headers)-1].Hash() != h.ParentHash {
				t.Fatal("RPC witness differs from installed execution parent")
			}
			var prefix json.RawMessage
			number := rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(h.Number.Int64()))
			if err := client.CallContext(t.Context(), &prefix, "debug_transactionPrefixWitness", number, hexutil.Uint64(sample.count)); err != nil {
				t.Fatal(err)
			}
			if n.Head() != head || n.CurrentHeader().Root != h.Root {
				t.Fatal("interval export changed the installed head")
			}
			var interval execution.TransactionInterval
			if err := json.Unmarshal(prefix, &interval); err != nil {
				t.Fatal(err)
			}
			if len(interval.Headers) == 0 || len(interval.Public.Results) != int(sample.count) {
				t.Fatal("incomplete interval witness")
			}
			intervalPath := filepath.Join(dir, "interval.json")
			equalIntervalJSON(t, intervalPath, prefix)
			public, err := json.Marshal(interval.Public)
			if err != nil {
				t.Fatal(err)
			}
			equalIntervalJSON(t, filepath.Join(dir, "public.json"), public)
			if sample.name == "wallet-interval" && os.Getenv("METIS_WITNESS_FIXTURE_EXPORT") != "" {
				var full execution.TransactionInterval
				if err := client.CallContext(t.Context(), &full, "debug_transactionPrefixWitness", number, hexutil.Uint64(2)); err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(full.Public)
				if err != nil {
					t.Fatal(err)
				}
				equalIntervalJSON(t, filepath.Join(dir, "normal-public.json"), raw)
			}

			var code rpc.Error
			if err := client.CallContext(t.Context(), nil, "debug_transactionPrefixWitness", ref, hexutil.Uint64(0)); !errors.As(err, &code) || code.ErrorCode() != -32602 {
				t.Fatalf("invalid prefix count: %v", err)
			}
			if sample.name != "wallet-interval" {
				a, err := n.ExportArchive(t.Context(), sample.height)
				if err != nil {
					t.Fatal(err)
				}
				block := n.ExecutionChain().GetBlock(h.Hash(), h.Number.Uint64())
				requests, err := n.InstalledView().ExecutionRequests(h.Hash())
				if err != nil {
					t.Fatal(err)
				}
				encodedRequests := make([]hexutil.Bytes, len(requests))
				for i, request := range requests {
					encodedRequests[i] = request
				}
				raw, err := json.Marshal(struct {
					Header, AccessList hexutil.Bytes
					Withdrawals        types.Withdrawals
					Requests           []hexutil.Bytes
				}{a.Header, a.BAL, block.Withdrawals(), encodedRequests})
				if err != nil {
					t.Fatal(err)
				}
				equalIntervalJSON(t, filepath.Join(dir, "normal.json"), raw)
			}
		})
	}
}

func TestArchivedSystemIntervals(t *testing.T) {
	for _, sample := range []struct {
		name   string
		height uint64
	}{
		{"origin-genesis", 1},
		{"origin", 4},
		{"queue", 4},
	} {
		t.Run(sample.name, func(t *testing.T) {
			n, archive := openIntervalArchive(t, "../spec/testvectors/source-history.tar.gz")
			if err := n.ReplayDirectory(t.Context(), archive.Name(), sample.height-1, nil); err != nil {
				t.Fatal(err)
			}
			bundle, err := storage.ReadReplayBundle(archive, sample.height)
			if err != nil {
				t.Fatal(err)
			}
			if sample.name == "queue" {
				interval, err := n.ReplayQueueTransition(t.Context(), bundle)
				if err != nil {
					t.Fatal(err)
				}

				if len(interval.Calls) != 1 || interval.PostRoot != n.Head().ExecutionRoot {
					t.Fatalf("queue interval differs from signed reference: %s", interval.PostRoot)
				}
				return
			}
			interval, err := n.ReplayOriginTransition(t.Context(), bundle)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(interval)
			if err != nil {
				t.Fatal(err)
			}
			name := "4.json"
			if sample.height == 1 {
				name = "1.json"
			}
			equalIntervalJSON(t, filepath.Join("../spec/testvectors/origin-interval", name), raw)
			public, err := json.Marshal(interval.Public)
			if err != nil {
				t.Fatal(err)
			}
			equalIntervalJSON(t, filepath.Join("../spec/testvectors/origin-interval", strings.TrimSuffix(name, ".json")+".public.json"), public)
		})
	}
}
