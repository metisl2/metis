package bridgeclient

import (
	"bytes"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/metisl2/metis/bridgeview"
	"github.com/metisl2/metis/internal/settlementview"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

// Rebuild the actual refund sent on Ethereum from the independent replay.
// Compare all calldata bytes, including the historical MPT nodes.
func TestArchivedEthereumRefund(t *testing.T) {
	work := os.Getenv("METIS_BRIDGE_RUN")
	if work == "" {
		t.Skip("requires the archived asset run and its Ethereum EL")
	}
	ctx := t.Context()
	sources, err := jsonfile.Read[struct{ EL1 string }](filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := jsonfile.Read[struct {
		MessageID, Original common.Hash
		Recipient           common.Address
		Amount              string
	}](filepath.Join(work, "refund-wallet-result.json"))
	if err != nil {
		t.Fatal(err)
	}
	el, err := ethclient.DialContext(ctx, sources.EL1)
	if err != nil {
		t.Fatal(err)
	}
	defer el.Close()
	original, _, err := el.TransactionByHash(ctx, receipt.Original)
	if err != nil {
		t.Fatal(err)
	}
	included, err := el.TransactionReceipt(ctx, receipt.Original)
	if err != nil {
		t.Fatal(err)
	}
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	index, err := indexer.OpenReadOnly(filepath.Join(work, "refund-index"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = index.Close() }()
	candidate, err := index.RefundCandidate(receipt.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	n, err := metisnode.OpenNode(filepath.Join(work, "independent"), image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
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
	l2 := ethclient.NewClient(rpc.DialInProc(server))
	defer l2.Close()
	at := func(number *big.Int) *ExecutionView {
		h, err := el.HeaderByNumber(ctx, number)
		if err != nil {
			t.Fatal(err)
		}
		route, _ := image.AcceptedRoute()
		cut := settlementview.View{AcceptedRoute: route, ExecutionHead: h}
		if err := cut.VerifyDispatcher(ctx, el, image, h.Hash()); err != nil {
			t.Fatal(err)
		}
		receiver, _ := image.RefundDispatchers()
		return &ExecutionView{image, cut, el, receiver.Account}
	}
	before := at(new(big.Int).Sub(included.BlockNumber, big.NewInt(1)))
	type endpoint struct {
		Height     uint64
		AcceptedID common.Hash
	}
	early, err := jsonfile.Read[endpoint](filepath.Join(work, "asset-minted.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := jsonfile.Read[endpoint](filepath.Join(work, "asset-return.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	build := func(v *ExecutionView, a endpoint) (Refund, error) {
		return v.PrepareRefund(ctx, l2, a.Height, a.AcceptedID, receipt.MessageID, candidate)
	}
	if _, err := build(before, early); err == nil || !strings.Contains(err.Error(), "precedes") {
		t.Fatal("accepted a refund before cancellation", err)
	}
	wrong := accepted
	wrong.AcceptedID[0] ^= 1
	if _, err := build(before, wrong); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatal("accepted a replaced endpoint", err)
	}
	plan, err := build(before, accepted)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Amount.String() != receipt.Amount || plan.Recipient != receipt.Recipient || plan.To != *original.To() || !bytes.Equal(plan.Data, original.Data()) {
		t.Fatal("reconstructed refund differs from payment", receipt.Original)
	}
	if _, err := build(at(included.BlockNumber), accepted); err == nil || !strings.Contains(err.Error(), "simulate Ethereum refund") {
		t.Fatal("allowed a second payment", err)
	}
	t.Logf("payment %s, Accepted H%d, %s to %s", receipt.Original, accepted.Height, plan.Amount, plan.Recipient)

	// Compare both directions to the actual payments built by the TypeScript
	// wallet. Use the same destination block before and after each payment.
	result, err := jsonfile.Read[struct {
		Kind            string
		RestoredMessage common.Hash
		Restored        string
	}](filepath.Join(work, "asset-result.json"))
	if err != nil {
		t.Fatal(err)
	}
	payments, err := jsonfile.Read[[]struct{ Receipt types.Receipt }](filepath.Join(work, "asset-refund-l2.receipts.json"))
	if err != nil || len(payments) == 0 {
		t.Fatal("missing Metis payment", err)
	}
	locked, err := jsonfile.Read[struct {
		Sends []struct{ Hash, MessageID common.Hash }
	}](filepath.Join(work, "asset-locked.json"))
	if err != nil || len(locked.Sends) != 2 || locked.Sends[1].MessageID != receipt.MessageID {
		t.Fatal("missing original deposit", err)
	}
	burn, err := jsonfile.Read[struct {
		SourceTransaction, MessageID common.Hash
	}](filepath.Join(work, "asset-refund-l2.json"))
	if err != nil || burn.MessageID != result.RestoredMessage {
		t.Fatal("missing original withdrawal", err)
	}
	l1Dispatcher, l2Dispatcher := image.RefundDispatchers()
	eth := bridgeview.DispatcherView{Client: el, Dispatcher: l1Dispatcher.Account}
	metis := bridgeview.DispatcherView{Client: l2, Dispatcher: l2Dispatcher}
	hub, ethDomain, _, _ := image.HubProfile()
	metisDomain, _, _ := image.OutboxProfile()
	for _, tc := range []struct {
		name         string
		outbox       common.Address
		domain       bridge.SourceDomain
		src, dst     bridgeview.DispatcherView
		id, sourceTx common.Hash
		payment      *types.Receipt
		amount       string
	}{
		{"ethereum", hub.Account, ethDomain, eth, metis, receipt.MessageID, locked.Sends[1].Hash, included, receipt.Amount},
		{"metis", genesis.OutboxAddress(), metisDomain, metis, eth, result.RestoredMessage, burn.SourceTransaction, &payments[0].Receipt, result.Restored},
	} {
		candidate, err := index.RefundCandidate(tc.id)
		if err != nil {
			t.Fatal(err)
		}
		tc.dst.Block = candidate.TargetBlockHash
		msg, _, err := bridge.DecodeMessage(tc.domain, candidate.SourceNonce, candidate.Envelope)
		if err != nil || msg.ID != tc.id {
			t.Fatal("unexpected refund message", err)
		}
		cancellation, err := tc.dst.ConfirmedAttempt(ctx, candidate.TransactionHash, msg)
		if err != nil || cancellation.Outcome == nil || !cancellation.Outcome.Code.IsCancelled() || cancellation.BlockEndResult == nil || *cancellation.Outcome != *cancellation.BlockEndResult {
			t.Fatal("cancellation event disagrees with result", tc.id, err)
		}
		source := bridgeview.OutboxView{Client: tc.src.Client, Outbox: tc.outbox}
		indexed, err := index.Message(tc.id)
		if err != nil || indexed.SourceNonce != msg.SourceNonce || !bytes.Equal(indexed.Envelope, candidate.Envelope) || indexed.Receipt.TransactionHash != tc.sourceTx {
			t.Fatal("refund differs from indexed source deposit or withdrawal", tc.id, err)
		}
		appends, err := source.Messages(ctx, tc.domain, tc.sourceTx)
		if err != nil {
			t.Fatal("missing original source transaction", tc.sourceTx, err)
		}
		var matches int
		for _, event := range appends {
			if event.Message.ID != tc.id {
				continue
			}
			raw, err := event.Message.Archive()
			if err != nil || !bytes.Equal(raw, candidate.Envelope) {
				t.Fatal("indexed refund differs from source envelope", tc.id, err)
			}
			at := indexed.Receipt
			if event.Block != at.BlockHash || uint64(event.TransactionIndex) != at.TransactionIndex || uint64(event.LogIndex) != at.LogIndex || event.FeeVersion != at.FeeVersion || event.FeeAmount.Cmp(at.FeeAmount) != 0 {
				t.Fatal("source receipt differs from indexed fee or location", tc.id, at)
			}
			matches++
		}
		if matches != 1 {
			t.Fatalf("found %d matching source appends for %s", matches, tc.id)
		}
		t.Logf("%s source transaction %s, log %d, message %s, service fee v%d %s", tc.name, tc.sourceTx, indexed.Receipt.LogIndex, tc.id, indexed.Receipt.FeeVersion, indexed.Receipt.FeeAmount)
		payment, err := source.ConfirmedRefund(ctx, tc.src.Dispatcher, tc.payment.TxHash, msg)
		if err != nil || !payment.Refunded || payment.BlockEndDebit == nil || *payment.BlockEndDebit != bridge.DebitRefunded {
			t.Fatal("refund event disagrees with source debit", tc.id, err)
		}
		header, err := tc.src.Client.HeaderByHash(ctx, tc.payment.BlockHash)
		if err != nil {
			t.Fatal(err)
		}
		var recipient common.Address
		if result.Kind == "asset" {
			// Bind the wallet's balance deltas to the original ERC20 append,
			// independently of the index that supplied the refund candidate.
			delta, err := jsonfile.Read[struct {
				ID, SourceTransaction common.Hash
				Recipient             common.Address
			}](filepath.Join(work, "refund-"+tc.name+".json"))
			if err != nil || delta.ID != tc.id || delta.SourceTransaction != tc.sourceTx {
				t.Fatal("refund balance sample differs from payment", tc.id, err)
			}

			recipient = delta.Recipient
		}
		for _, paid := range []bool{false, true} {
			tc.src.Block = header.ParentHash
			if paid {
				tc.src.Block = tc.payment.BlockHash
			}
			observed, err := tc.dst.InspectRefund(ctx, bridgeview.OutboxView{Client: tc.src.Client, Block: tc.src.Block, Outbox: tc.outbox}, tc.domain, tc.id, candidate)
			if err != nil || observed.Paid != paid || observed.Terms.Amount.String() != tc.amount {
				t.Fatal("wallet and historical refund state differ", tc.id, paid, observed, err)
			}
			if result.Kind == "asset" && recipient != observed.Terms.RefundRecipient {
				t.Fatal("refund recipient differs from the balance sample", tc.id, recipient)
			}
			recipient = observed.Terms.RefundRecipient
		}
		tx, pending, err := tc.src.Client.TransactionByHash(ctx, tc.payment.TxHash)
		if err != nil || pending || tx.To() == nil || *tx.To() != tc.src.Dispatcher || tc.payment.Status != types.ReceiptStatusSuccessful {
			t.Fatal("missing successful refund transaction", tc.id, err)
		}
		// Re-execute the exact wallet calldata at the paid source block. Only a
		// Dispatcher rejection proves that an unrelated RPC failure did not mask it.
		_, err = tc.src.Client.CallContractAtHash(ctx, ethereum.CallMsg{To: tx.To(), Data: tx.Data(), Gas: tx.Gas()}, tc.payment.BlockHash)
		data, ok := ethclient.RevertErrorData(err)
		if !ok || !bytes.Equal(data, crypto.Keccak256([]byte("InvalidRefund()"))[:4]) {
			t.Fatalf("duplicate refund %s: %x %v", tc.id, data, err)
		}
		t.Logf("refund %s target %s cancellation tx %s parent %s paid block %s payment tx %s recipient %s amount %s unpaid -> paid duplicate rejected %x",
			tc.id, tc.dst.Block, candidate.TransactionHash, header.ParentHash, tc.payment.BlockHash, tx.Hash(), recipient, tc.amount, data)
	}
}
