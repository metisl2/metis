package bridgeclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/bridgeview"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

// The wallet normally selects the live head. Present the canonical Ethereum
// parent of the archived payment as that head and forward all reads to the EL.
type paymentParent uint64

func (p paymentParent) RoundTrip(req *http.Request) (*http.Response, error) {
	defer func() { _ = req.Body.Close() }()
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var call struct {
		Method string
		Params []json.RawMessage
	}
	if err := json.Unmarshal(raw, &call); err != nil {
		return nil, err
	}
	switch call.Method {
	case "eth_getBlockByNumber":
		if len(call.Params) == 2 && string(call.Params[0]) == `"latest"` {
			raw = bytes.Replace(raw, call.Params[0], []byte(`"`+hexutil.EncodeUint64(uint64(p))+`"`), 1)
		}
	case "eth_getProof", "eth_getBlockByHash", "eth_getCode", "eth_getBalance", "eth_getTransactionCount", "eth_chainId", "eth_call":
	default:
		return nil, errors.New("unexpected wallet RPC " + call.Method)
	}
	next := req.Clone(req.Context())
	next.Body = io.NopCloser(bytes.NewReader(raw))
	next.ContentLength = int64(len(raw))
	return http.DefaultTransport.RoundTrip(next)
}

type refundClock uint64

func (c refundClock) Now() uint64 { return uint64(c) }

// TestUnindexedWalletRefund builds both payments with the public wallet API.
// The only message inputs are the original send receipts and a selected ID.
// No refund index, eligibility event or current owner permission is available.
func TestUnindexedWalletRefund(t *testing.T) {
	work := os.Getenv("METIS_BRIDGE_RUN")
	if work == "" {
		t.Skip("requires a signed asset archive with a live Ethereum EL")
	}
	ctx := t.Context()
	read := func(name string) string { return filepath.Join(work, name) }
	config, err := jsonfile.Read[struct{ EL1 string }](read("sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	image, err := genesis.BuildApproved(read("source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := jsonfile.Read[struct {
		Height     uint64
		AcceptedID common.Hash
	}](read("asset-return.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	locked, err := jsonfile.Read[struct {
		Sends []struct{ Hash, MessageID common.Hash }
	}](read("asset-locked.json"))
	if err != nil || len(locked.Sends) != 2 {
		t.Fatal("missing source deposits", err)
	}
	burn, err := jsonfile.Read[struct {
		SourceTransaction, MessageID common.Hash
		Recipient                    common.Address
	}](read("asset-refund-l2.json"))
	if err != nil {
		t.Fatal(err)
	}
	paid, err := jsonfile.Read[struct {
		Original, MessageID common.Hash
		Recipient           common.Address
	}](read("refund-wallet-result.json"))
	if err != nil || paid.MessageID != locked.Sends[1].MessageID {
		t.Fatal("wrong source deposit", err)
	}
	payments, err := jsonfile.Read[[]struct {
		Receipt types.Receipt
		DAFee   *big.Int
	}](read("asset-refund-l2.receipts.json"))
	if err != nil || len(payments) == 0 {
		t.Fatal("missing Metis payment", err)
	}
	eth, err := ethclient.DialContext(ctx, config.EL1)
	if err != nil {
		t.Fatal(err)
	}
	defer eth.Close()
	included, err := eth.TransactionReceipt(ctx, paid.Original)
	if err != nil || included.Status != 1 || included.BlockNumber.Sign() == 0 {
		t.Fatal("missing Ethereum payment", err)
	}
	ethPayment, pending, err := eth.TransactionByHash(ctx, paid.Original)
	if err != nil || pending {
		t.Fatal("unconfirmed payment", err)
	}
	el, err := rpc.DialOptions(ctx, config.EL1, rpc.WithHTTPClient(&http.Client{Transport: paymentParent(included.BlockNumber.Uint64() - 1)}))
	if err != nil {
		t.Fatal(err)
	}
	defer el.Close()
	history, err := os.OpenRoot(read("history"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = history.Close() }()
	dir := t.TempDir()
	if err := image.Install(dir); err != nil {
		t.Fatal(err)
	}
	n, err := metisnode.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	payment := payments[0].Receipt
	var metisPayment types.Transaction
	var clock refundClock
	for h := n.Head().H + 1; ; h++ {
		b, err := storage.ReadReplayBundle(history, h)
		if err != nil {
			t.Fatal(err)
		}
		record, err := protocol.DecodeRecord(b.Record)
		if err != nil {
			t.Fatal(err)
		}
		if record.Header.Kind != uint8(protocol.Normal) || record.Header.ExecutionHash != payment.BlockHash {
			continue
		}
		var input protocol.CandidateInput
		if err := protocol.UnmarshalSSZ(&input, record.OriginalInput); err != nil || payment.TransactionIndex != 0 || len(input.Transactions) == 0 {
			t.Fatal("missing first Metis payment", err)
		}
		if err := metisPayment.UnmarshalBinary(input.Transactions[0]); err != nil || metisPayment.Hash() != payment.TxHash {
			t.Fatal("Metis refund is not the recorded payment", err)
		}
		if err := n.ReplayDirectory(ctx, read("history"), h-1, nil); err != nil {
			t.Fatal(err)
		}
		clock = refundClock(record.Open.OpenTime)
		break
	}
	pool, err := txpool.New(n.InstalledView, new(uint64))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	srv, err := metisrpc.NewServer(n.InstalledView, pool, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	metis := ethclient.NewClient(rpc.DialInProc(srv))
	defer metis.Close()
	wallet := Wallet{Network: image, Ethereum: ethclient.NewClient(el), Metis: metis}
	hub, deposit, _, _ := image.HubProfile()
	withdrawal, _, _ := image.OutboxProfile()
	for _, tc := range []struct {
		domain    bridge.SourceDomain
		source    bridgeview.OutboxView
		sent, id  common.Hash
		recipient common.Address
		tx        *types.Transaction
	}{
		{deposit, bridgeview.OutboxView{Client: eth, Outbox: hub.Account}, locked.Sends[1].Hash, paid.MessageID, paid.Recipient, ethPayment},
		{withdrawal, bridgeview.OutboxView{Client: metis, Outbox: genesis.OutboxAddress()}, burn.SourceTransaction, burn.MessageID, burn.Recipient, &metisPayment},
	} {
		msgs, err := tc.source.Messages(ctx, tc.domain, tc.sent)
		if err != nil {
			t.Fatal(err)
		}
		var msg bridge.Message
		for _, m := range msgs {
			if m.Message.ID == tc.id {
				msg = m.Message
			}
		}
		if msg.ID != tc.id || msg.MessageType != bridge.AssetTransferKind || msg.Asset.RefundRecipient != tc.recipient {
			t.Fatal("wrong source transfer", tc.id)
		}
		raw, err := msg.Archive()
		if err != nil {
			t.Fatal(err)
		}
		request := RefundRequest{Direction: tc.domain.Direction, SourceNonce: msg.SourceNonce, MessageID: msg.ID, Envelope: raw}
		if request.Direction == bridge.EthereumToMetis {
			request.Height, request.AcceptedID = accepted.Height, accepted.AcceptedID
		}
		signer := types.LatestSignerForChainID(tc.tx.ChainId())
		payer, err := types.Sender(signer, tc.tx)
		if err != nil {
			t.Fatal(err)
		}
		terms := Terms{Gas: tc.tx.Gas(), MaxFeePerGas: tc.tx.GasFeeCap(), MaxPriorityFeePerGas: tc.tx.GasTipCap()}
		changed := request
		changed.SourceNonce++
		if _, err := wallet.PrepareRefund(ctx, payer, terms, changed); err == nil || err.Error() != "wrong original asset or source position" {
			t.Fatal("accepted changed refund position", err)
		}
		plan, err := wallet.PrepareRefund(ctx, payer, terms, request)
		if err != nil {
			t.Fatal(tc.id, err)
		}
		if plan.Payer != payer || plan.Recipient != tc.recipient || plan.Amount.Cmp(msg.Asset.Amount) != 0 || !plan.Cancellation.Code.IsCancelled() || plan.Quote != nil || plan.Transaction.Value().Sign() != 0 || signer.Hash(plan.Transaction) != signer.Hash(tc.tx) || plan.ExecutionBudget.Cmp(tc.tx.Cost()) != 0 {
			t.Fatal("refund changed payer, recipient, amount, proof or transaction", tc.id)
		}
		if request.Direction == bridge.EthereumToMetis {
			if plan.DAFee != nil {
				t.Fatal("Ethereum refund charged a Metis DA fee")
			}
		} else if plan.DAFee == nil || plan.DAFee.Cmp(payments[0].DAFee) != 0 {
			t.Fatal("Metis refund DA mismatch", plan.DAFee, payments[0].DAFee)
		}
		t.Logf("source transaction %s, payment %s amount %s, execution cap %s, DA %v", tc.sent, tc.tx.Hash(), plan.Amount, plan.ExecutionBudget, plan.DAFee)
	}
}
