package node

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/filtermaps"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

func requireLogIndex(t *testing.T, n *Node, first uint64) {
	t.Helper()
	view := n.InstalledView()
	if n.runtime.logIndex.Load() == nil {
		t.Fatal("missing log index")
	}
	n.runtime.logIndex.Load().WaitIdle()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	matcher := view.NewLogMatcher()
	defer matcher.Close()
	want := common.NewRange(first, view.Head().E-first+1)
	coverage, err := matcher.SyncLogIndex(ctx)
	if err != nil || coverage.IndexedBlocks != want || coverage.IndexedView == nil ||
		coverage.IndexedView.HeadNumber() != view.Head().E || coverage.IndexedView.BlockId(view.Head().E) != view.Head().ExecutionHash {
		t.Fatalf("coverage %v, want %v at head %v (%v)", coverage.IndexedBlocks, want, view.Head().E, err)
	}
}

func TestLogIndexSnapshotContinuation(t *testing.T) {
	image := testgenesis.Approved(t)
	archive := installed(t, t.TempDir(), image)
	defer func() { _ = archive.Close() }()
	n := installed(t, t.TempDir(), image)
	defer func() { _ = n.Close() }()
	validator := validatorSigner(t, t.TempDir(), 1)
	sequencer := sequencerSigner(t, t.TempDir(), 2)
	t.Cleanup(func() { _ = errors.Join(validator.Close(), sequencer.Close()) })
	clock := testClock(n.Head().Time)
	install := func(transactions ...[]byte) {
		t.Helper()
		input := protocol.Input{BidGwei: 10, Transactions: transactions}
		signed, err := archive.Produce(t.Context(), &clock, validator, sequencer, input)
		if err == nil {
			err = archive.Import(t.Context(), signed)
		}
		if err == nil {
			err = n.Import(t.Context(), signed)
		}
		if err != nil || archive.Head() != n.Head() {
			t.Fatalf("signed continuation differs: %v", err)
		}
	}
	install(workload(t, archive).Transactions...)

	// At the authenticated base, the snapshot retains headers and the tip body.
	base := n.head
	n.useBase(&installedBase{Head: base, Source: n.source, Native: *n.native, OriginStorageRoot: n.frozen.OriginStorageRoot})
	n.historyBase = n.base
	if err := n.publishInstalledView(); err != nil {
		t.Fatal(err)
	}
	rawdb.DeleteReceipts(n.el, base.ExecutionHash, base.E)
	n.StartLogIndex()
	install()

	// Emit a log at the second indexed height so the RPC takes a multi-block
	// query through the snapshot-based index.
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	from := crypto.PubkeyToAddress(key.PublicKey)
	parent := n.CurrentHeader()
	db, err := n.ExecutionChain().StateAt(parent.Root, parent.Number, parent.Time)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := types.SignNewTx(key, types.LatestSigner(n.config), &types.DynamicFeeTx{
		ChainID: n.config.ChainID, Nonce: db.GetNonce(from), Data: []byte{byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.LOG0), byte(vm.STOP)},
		Gas: 250_000, GasTipCap: big.NewInt(3), GasFeeCap: big.NewInt(2_000_000_000),
	})
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	install(transaction)
	requireLogIndex(t, n, base.E+1)
	contract := crypto.CreateAddress(from, tx.Nonce())
	matcher := n.InstalledView().NewLogMatcher()
	candidates, err := filtermaps.GetPotentialMatches(t.Context(), matcher, base.E+1, n.Head().E, []common.Address{contract}, nil)
	matcher.Close()
	if err != nil || !slices.ContainsFunc(candidates, func(log *types.Log) bool { return log.TxHash == tx.Hash() }) {
		t.Fatalf("snapshot index omitted the signed transaction's log: %+v (%v)", candidates, err)
	}

	pool, err := txpool.New(n.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	server, err := metisrpc.NewServer(n.InstalledView, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	client := rpc.DialInProc(server)
	defer client.Close()
	var logs []*types.Log
	query := map[string]string{"address": contract.Hex(), "toBlock": "latest"}
	query["fromBlock"] = hexutil.EncodeUint64(base.E + 1)
	if err := client.CallContext(t.Context(), &logs, "eth_getLogs", query); err != nil || len(logs) != 1 ||
		logs[0].Address != contract || logs[0].TxHash != tx.Hash() || logs[0].BlockNumber != base.E+2 ||
		logs[0].BlockHash != n.Head().ExecutionHash || logs[0].Index != 0 || logs[0].TxIndex != 0 {
		t.Fatalf("logs after snapshot base: %+v (%v)", logs, err)
	}
	query["fromBlock"] = hexutil.EncodeUint64(base.E)
	if err := client.CallContext(t.Context(), &logs, "eth_getLogs", query); err == nil || !strings.Contains(err.Error(), "receipts unavailable") {
		t.Fatalf("missing snapshot receipts: %v", err)
	}
}
