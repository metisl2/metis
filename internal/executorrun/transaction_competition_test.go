package executorrun

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	rolesigner "github.com/metisl2/metis/signer"
)

func (c *auctionClock) WaitUntil(ctx context.Context, when uint64) error {
	*c = max(*c, auctionClock(when))
	return ctx.Err()
}

// Install just the public transaction on an isolated devnet branch. The signed
// worker batch remains at its original nonce when the worker restarts.
func headAfterPublicDelivery(t *testing.T, img *genesis.Image, history string, delivery *protocol.Record, publicTx []byte, publicHash common.Hash) *metisnode.Node {
	t.Helper()
	branch, install := deliveryFork(t, img, history, delivery)
	install(publicTx)
	priced, err := branch.ExecutionChain().BlockFeeReceipts(t.Context(), branch.CurrentHeader())
	if err != nil || len(priced) != 1 || priced[0].Receipt.TxHash != publicHash {
		t.Fatal("expected only the public delivery at restart", err)
	}
	return branch
}

// Start at the real archived parent. Install independently signed intervening
// transactions without changing the worker's pending nonce or the source roots.
func deliveryFork(t *testing.T, img *genesis.Image, history string, delivery *protocol.Record) (*metisnode.Node, func(...[]byte)) {
	t.Helper()
	ctx := t.Context()
	branchDir := t.TempDir()
	if err := img.Install(branchDir); err != nil {
		t.Fatal(err)
	}
	restartNode, err := metisnode.OpenNode(branchDir, img)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restartNode.Close() })
	if err := restartNode.ReplayDirectory(ctx, history, delivery.Open.Parent.H, nil); err != nil {
		t.Fatal(err)
	}
	anchor, _ := restartNode.PublishedL1Anchor()
	facts := l1source.ArchivedFacts{anchor.Finality: anchor}
	role := func(seed byte) *rolesigner.Signer {
		t.Helper()
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{seed}, 32))
		if err != nil {
			t.Fatal(err)
		}
		signer, err := testkeys.Open(t.TempDir(), key, facts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = signer.Close() })
		return signer
	}
	clock := auctionClock(delivery.Open.OpenTime)
	validator, sequencer := role(1), role(2)
	return restartNode, func(transactions ...[]byte) {
		t.Helper()
		clock = max(clock, auctionClock(restartNode.Head().Time+1))
		block, err := restartNode.Produce(ctx, &clock, validator, sequencer, protocol.Quote{BidGwei: delivery.Winner.Bid.Amount, Transactions: transactions})
		if err != nil {
			t.Fatal(err)
		}
		if err = restartNode.Import(ctx, block); err != nil {
			t.Fatal(err)
		}
		priced, err := restartNode.ExecutionChain().BlockFeeReceipts(t.Context(), restartNode.CurrentHeader())
		if err != nil || len(priced) != len(transactions) {
			t.Fatal("missing delivery receipts", err)
		}
		for _, r := range priced {
			if r.Receipt.Status != types.ReceiptStatusSuccessful {
				t.Fatal("intervening transaction reverted", r.Receipt.TxHash)
			}
		}
	}
}

// Compare a fresh mixed batch against the combined contract effects of the two competing receipts.
func checkFreshMixedReceipt(t *testing.T, cfg scheduler.Configuration, fresh *types.Receipt, envelopes [][]byte, split ...*types.Receipt) {
	t.Helper()
	if fresh.Status != types.ReceiptStatusSuccessful {
		t.Fatal("fresh asset and Generic batch reverted")
	}
	rootAuthenticated := crypto.Keccak256Hash([]byte("RootAuthenticated(uint64,bytes32,bytes32)"))

	isRoot := func(l *types.Log) bool {
		return l.Address == cfg.Dispatcher && len(l.Topics) > 0 && l.Topics[0] == rootAuthenticated
	}
	var expected []*types.Log
	for _, r := range split {
		for _, l := range r.Logs {
			if !isRoot(l) {
				expected = append(expected, l)
			}
		}
	}
	var outcomes int
	for _, l := range fresh.Logs {
		if isRoot(l) {
			continue
		}
		if l.Address == cfg.Dispatcher && len(l.Topics) == 2 && l.Topics[0] == bridge.ExecutedEvent {
			outcomes++
		}

		if len(expected) == 0 || expected[0].Address != l.Address || !slices.Equal(expected[0].Topics, l.Topics) || !bytes.Equal(expected[0].Data, l.Data) {
			t.Fatal("fresh mixed batch effects differ from the split deliveries", l)
		}
		expected = expected[1:]
	}
	if len(expected) != 0 || outcomes != len(envelopes) {
		t.Fatal("missing mixed delivery event", len(expected), outcomes)
	}
}
