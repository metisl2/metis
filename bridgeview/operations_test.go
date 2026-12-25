package bridgeview

import (
	"bytes"
	"errors"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestReceiptAttribution(t *testing.T) {
	dispatcher := common.Address{1}
	msg := bridge.Message{MessageType: bridge.AssetTransferKind, ID: common.Hash{2}, SourceNonce: 7, Asset: bridge.AssetTransfer{Amount: big.NewInt(19), RefundRecipient: common.Address{3}}}
	r := &types.Receipt{TxHash: common.Hash{4}, BlockHash: common.Hash{5}, Status: 1}
	event := &types.Log{Address: dispatcher, BlockHash: r.BlockHash, TxHash: r.TxHash, Topics: []common.Hash{bridge.ExecutedEvent, msg.ID}}
	r.Logs = []*types.Log{event}
	a, err := Attribute(r, dispatcher, msg)
	if err != nil || a.Outcome == nil || a.Outcome.Code != bridge.StatusSucceeded {
		t.Fatal(a, err)
	}
	// Another caller's transaction may have succeeded in the same block.
	event.Topics[1] = common.Hash{8}
	if a, err := Attribute(r, dispatcher, msg); err != nil || a.Outcome != nil {
		t.Fatal("attributed a skip", a, err)
	}
	event.Topics[1] = msg.ID
	if a, err := Attribute(r, common.Address{9}, msg); err != nil || a.Outcome != nil {
		t.Fatal("trusted another address", a, err)
	}
	event.TxHash = common.Hash{7}
	if _, err := Attribute(r, dispatcher, msg); err == nil {
		t.Fatal("accepted another transaction")
	}
	event.TxHash = r.TxHash
	event.TxIndex++
	if _, err := Attribute(r, dispatcher, msg); err == nil {
		t.Fatal("accepted a different transaction position")
	}
	event.TxIndex = r.TransactionIndex
	event.Topics[0] = bridge.CancelledEvent
	event.Data = bytes.Join([][]byte{common.LeftPadBytes([]byte{3}, 32), common.LeftPadBytes([]byte{8}, 32)}, nil)
	if a, err := Attribute(r, dispatcher, msg); err != nil || a.Outcome == nil || a.Outcome.Cutoff != 8 {
		t.Fatal(a, err)
	}
	event.Data[63] = 7
	if _, err := Attribute(r, dispatcher, msg); err == nil {
		t.Fatal("retirement includes its exclusive cutoff")
	}
	event.Topics = []common.Hash{refundedEvent, msg.ID, common.BytesToHash(msg.Asset.RefundRecipient[:])}
	event.Data = common.LeftPadBytes([]byte{19}, 32)
	if a, err := Attribute(r, dispatcher, msg); err != nil || !a.Refunded {
		t.Fatal(a, err)
	}
	event.Data[31]++
	if _, err := Attribute(r, dispatcher, msg); err == nil {
		t.Fatal("accepted a changed principal")
	}
}

func TestAvailableActions(t *testing.T) {
	recipient := common.Address{1}
	asset := bridge.Message{MessageType: bridge.AssetTransferKind, Asset: bridge.AssetTransfer{Recipient: recipient}}
	member := ProofReadiness{Member: true}
	recorded, refunded := bridge.DebitRecorded, bridge.DebitRefunded
	for _, tc := range []struct {
		state         DeliveryState
		caller        common.Address
		ready         ProofReadiness
		debit         *bridge.DebitStatus
		actions, wait []string
	}{
		{DeliveryState{}, recipient, member, &recorded, []string{"cancel", "execute"}, nil},
		{DeliveryState{Paused: true}, recipient, member, &recorded, []string{"cancel"}, []string{"paused"}},
		{DeliveryState{Status: bridge.StatusDisabled}, recipient, member, &recorded, []string{"cancel"}, []string{"disabled"}},
		{DeliveryState{Status: bridge.StatusDisabled, Retirement: true}, common.Address{2}, member, &recorded, []string{"cancel"}, nil},
		{DeliveryState{Status: bridge.StatusCancelledByRecipient}, recipient, member, &recorded, nil, []string{"refund-anchor"}},
		{DeliveryState{Status: bridge.StatusCancelledByRecipient}, recipient, ProofReadiness{CancellationCovered: true}, &recorded, nil, []string{"refund-proof"}},
		{DeliveryState{Status: bridge.StatusCancelledByRecipient}, common.Address{2}, ProofReadiness{CancellationCovered: true, RefundOpening: true}, &recorded, []string{"refund"}, nil},
		{DeliveryState{Status: bridge.StatusCancelledByRecipient}, recipient, member, &refunded, nil, nil},
	} {
		o := Operations{Message: asset, Debit: tc.debit}
		o.derive(tc.state, tc.caller, tc.ready)
		if !slices.Equal(o.AvailableActions, tc.actions) || !slices.Equal(o.WaitingReasons, tc.wait) {
			t.Fatalf("%+v: %+v", tc, o)
		}
	}
}

func TestRepeatedSourceMessages(t *testing.T) {
	vectors, err := jsonfile.Read[[]struct {
		Canonical hexutil.Bytes
		Event     struct {
			Topics []common.Hash
			Data   hexutil.Bytes
		}
	}]("../spec/testvectors/bridge/asset.json")
	if err != nil {
		t.Fatal(err)
	}
	v := vectors[0]
	domain := fixtureDomain(bridge.EthereumToMetis)
	outbox := common.Address{6}
	r := &types.Receipt{TxHash: common.Hash{3}, BlockHash: common.Hash{4}, TransactionIndex: 2, Status: 1}
	first := &types.Log{Address: outbox, Topics: v.Event.Topics, Data: v.Event.Data, TxHash: r.TxHash, BlockHash: r.BlockHash, TxIndex: 2, Index: 11}
	second := *first
	second.Topics = slices.Clone(first.Topics)
	_, ids, err := bridge.DecodeAppended(domain, 8, v.Canonical)
	if err != nil {
		t.Fatal(err)
	}
	second.Index = 14
	second.Topics[1] = ids.MessageID
	second.Topics[2] = common.BigToHash(big.NewInt(8))
	second.Data = bytes.Clone(first.Data)
	clear(second.Data[96:128])
	r.Logs = []*types.Log{first, {Address: common.Address{7}, Topics: first.Topics}, &second}
	got, err := sourceMessages(r, outbox, domain)
	if err != nil || len(got) != 2 || got[0].Message.ID != first.Topics[1] || got[1].Message.ID != ids.MessageID || got[0].TransactionIndex != 2 || got[1].TransactionIndex != 2 || got[0].LogIndex != 11 || got[1].LogIndex != 14 || got[0].FeeVersion != 9 || got[0].FeeAmount.Uint64() != 10 || got[1].FeeAmount.Sign() != 0 {
		t.Fatal("wrong receipt positions or fees", got, err)
	}
	second.Removed = true
	if _, err := sourceMessages(r, outbox, domain); err == nil {
		t.Fatal("accepted orphaned occurrence")
	}
	second.Removed = false
	second.TxIndex++
	if _, err := sourceMessages(r, outbox, domain); err == nil {
		t.Fatal("accepted an inconsistent append transaction position")
	}
	second.TxIndex = r.TransactionIndex
	r.Logs = []*types.Log{first, first}
	if _, err := sourceMessages(r, outbox, domain); err == nil {
		t.Fatal("accepted duplicate occurrence")
	}
}

type attemptRPC struct {
	receipt *types.Receipt
	header  *types.Header
}

func (r *attemptRPC) GetBlockByNumber(_ string, _ bool) *types.Header       { return r.header }
func (r *attemptRPC) GetTransactionReceipt(hash common.Hash) *types.Receipt { return r.receipt }
func (r *attemptRPC) Call(call controlRead, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if !at.RequireCanonical || at.BlockHash == nil || *at.BlockHash != r.receipt.BlockHash {
		return nil, errors.New("unbound historical call")
	}
	raw := make([]byte, 64)
	raw[31] = 1
	return raw, nil
}

func TestConfirmedSkipAndReorg(t *testing.T) {
	h := &types.Header{Number: big.NewInt(3), Difficulty: new(big.Int)}
	r := &types.Receipt{TxHash: common.Hash{3}, BlockHash: h.Hash(), BlockNumber: h.Number, Status: 1, Logs: []*types.Log{}}
	rpcAPI := &attemptRPC{receipt: r, header: h}
	s := rpc.NewServer()
	defer s.Stop()
	if err := s.RegisterName("eth", rpcAPI); err != nil {
		t.Fatal(err)
	}
	c := ethclient.NewClient(rpc.DialInProc(s))
	defer c.Close()
	view := DispatcherView{Client: c, Dispatcher: common.Address{1}, Block: common.Hash{9}}
	msg := bridge.Message{ID: common.Hash{4}, MessageType: bridge.GenericCallKind}
	a, err := view.ConfirmedAttempt(t.Context(), r.TxHash, msg)
	if err != nil || a.Outcome != nil || a.BlockEndResult == nil || a.BlockEndResult.Code != bridge.StatusSucceeded {
		t.Fatal("receipt skip with another inclusion in the same block", a, err)
	}
	rpcAPI.header = types.CopyHeader(h)
	rpcAPI.header.Time++
	if _, err := view.ConfirmedAttempt(t.Context(), r.TxHash, msg); err == nil {
		t.Fatal("accepted replaced receipt")
	}
}
