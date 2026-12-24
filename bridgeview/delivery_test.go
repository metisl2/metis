package bridgeview

import (
	"bytes"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol/bridge"
)

type controlRead struct {
	To    common.Address
	Input hexutil.Bytes
}

type controlRPC struct {
	dispatcher, outbox common.Address
	id, domain, asset  common.Hash
}

// The first byte of the selected block identifies the fixture's status,
// followed by the pause bit, the exclusive retirement cutoff and the debit status.
func (r controlRPC) Call(call controlRead, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	block, ok := at.Hash()
	if !ok || !at.RequireCanonical {
		return nil, fmt.Errorf("missing canonical block hash")
	}
	word := func(n byte) hexutil.Bytes { return common.LeftPadBytes([]byte{n}, 32) }
	// Selectors from cast sig against the public contract ABI.
	if call.To == r.outbox && call.Input.String() == "0x5c975abb" {
		return word(1), nil
	}
	if call.To == r.outbox && call.Input.String() == fmt.Sprintf("0xc1b740e5%x", r.id[:]) {
		return word(block[3]), nil
	}
	if call.To == r.dispatcher {
		switch call.Input.String() {
		case fmt.Sprintf("0x39a926c4%x", r.id[:]):
			return append(word(block[0]), word(block[4])...), nil
		case "0x5c975abb":
			return word(block[1]), nil
		case fmt.Sprintf("0xbcc6432c%x%x", r.domain[:], r.asset[:]):
			if block[2] == 0 {
				return append(word(1), word(0)...), nil
			}
			return append(word(2), word(block[2])...), nil
		}
	}

	return nil, fmt.Errorf("unexpected control query %v", call)
}

func fixtureDomain(direction uint8) bridge.SourceDomain {
	if direction == bridge.EthereumToMetis {
		return bridge.SourceDomain{SourceChainId: big.NewInt(1), SourceNetworkInstanceId: common.Hash{31: 2}, TargetChainId: big.NewInt(3), TargetNetworkInstanceId: common.Hash{31: 4}, OutboxInstanceId: common.Hash{31: 5}, BridgeVersion: 1}
	}
	return bridge.SourceDomain{SourceChainId: big.NewInt(3), SourceNetworkInstanceId: common.Hash{31: 4}, TargetChainId: big.NewInt(1), TargetNetworkInstanceId: common.Hash{31: 2}, OutboxInstanceId: common.Hash{31: 6}, BridgeVersion: 1, Direction: direction}
}

func TestDeliveryControls(t *testing.T) {
	for _, kind := range []string{"asset", "generic"} {
		vectors, err := jsonfile.Read[[]struct {
			Descriptor struct{ Direction uint8 }
			Canonical  hexutil.Bytes
			MessageID  common.Hash
		}]("../spec/testvectors/bridge/" + kind + ".json")
		if err != nil || len(vectors) != 2 {
			t.Fatal(err, len(vectors))
		}
		for _, v := range vectors {
			domain := fixtureDomain(v.Descriptor.Direction)
			msg, _, err := bridge.DecodeMessage(domain, 7, v.Canonical)

			if err != nil {
				t.Fatal(err)
			}
			t.Run(fmt.Sprintf("%s-%d", kind, domain.Direction), func(t *testing.T) {
				api := controlRPC{dispatcher: common.Address{1}, outbox: common.Address{2}, id: v.MessageID, domain: msg.SourceDomain, asset: msg.Asset.MappingCommitment}
				server := rpc.NewServer()
				defer server.Stop()
				if err := server.RegisterName("eth", api); err != nil {
					t.Fatal(err)
				}
				client := ethclient.NewClient(rpc.DialInProc(server))
				defer client.Close()
				ctx := t.Context()
				view := DispatcherView{Client: client, Dispatcher: api.dispatcher}
				for _, tc := range []struct {
					block common.Hash
					want  DeliveryState
				}{
					{common.Hash{4, 1, 0}, DeliveryState{Status: bridge.StatusDisabled}},
					{common.Hash{0, 1, 0}, DeliveryState{Paused: true}},
					{common.Hash{4, 1, 8}, DeliveryState{Status: bridge.StatusDisabled, Retirement: kind == "asset"}},
					{common.Hash{2, 1, 8}, DeliveryState{Status: bridge.StatusCancelledByRecipient}},
					{common.Hash{1, 1, 8}, DeliveryState{Status: bridge.StatusSucceeded}},
				} {
					view.Block = tc.block
					got, err := view.Delivery(ctx, msg)
					if kind == "generic" && tc.want.Status.IsCancelled() {
						if err == nil {
							t.Fatal("accepted Generic cancellation")
						}
						continue
					}
					if err != nil || got != tc.want {
						t.Fatalf("block %x: got %+v, want %+v, error %v", tc.block, got, tc.want, err)
					}
				}
				if paid, err := (OutboxView{client, api.outbox, view.Block}).Debit(ctx, msg.ID); err != nil || paid != bridge.DebitNone {
					t.Fatal(paid, err)
				}
				if paused, err := SendingPaused(ctx, client, api.outbox, view.Block); err != nil || !paused {
					t.Fatal(paused, err)
				}
				view.Block = common.Hash{5}
				if _, err := view.Delivery(ctx, msg); err == nil {
					t.Fatal("accepted an unknown status")
				}
			})
		}
	}
}

func TestInspectRefund(t *testing.T) {
	vectors, err := jsonfile.Read[[]struct {
		Descriptor              struct{ Direction uint8 }
		Canonical               hexutil.Bytes
		MessageID, SourceDomain common.Hash
	}]("../spec/testvectors/bridge/asset.json")
	if err != nil || len(vectors) != 2 {
		t.Fatal(err, len(vectors))
	}
	for _, v := range vectors {
		t.Run(fmt.Sprint(v.Descriptor.Direction), func(t *testing.T) {

			word := func(n byte) []byte { return common.LeftPadBytes([]byte{n}, 32) }
			amount := word(1)
			amount[19] = 1
			data := bytes.Join([][]byte{word(2), word(0)}, nil)
			api := controlRPC{dispatcher: common.Address{1}, outbox: common.Address{2}, id: v.MessageID}
			block := common.Hash{2}

			server := rpc.NewServer()
			defer server.Stop()
			if err := server.RegisterName("eth", api); err != nil {
				t.Fatal(err)
			}
			client := ethclient.NewClient(rpc.DialInProc(server))
			defer client.Close()
			source := OutboxView{Client: client, Outbox: api.outbox, Block: common.Hash{1}}
			target := DispatcherView{Client: client, Dispatcher: api.dispatcher, Block: block}
			c := bridge.RefundCandidate{MessageID: v.MessageID, Dispatcher: api.dispatcher, Envelope: v.Canonical, EventData: data, SourceNonce: 7}
			dir := v.Descriptor.Direction
			for _, paid := range []byte{0, 1} {
				source.Block[3] = paid + 1
				got, err := target.InspectRefund(t.Context(), source, fixtureDomain(dir), v.MessageID, c)
				if err != nil || got.Paid != (paid == 1) || got.Terms.Amount.Cmp(new(big.Int).SetBytes(amount)) != 0 || got.Terms.RefundRecipient != common.BytesToAddress(word(12)) {
					t.Fatal("incorrect refund state", got, err)
				}
			}
			reject := func(block common.Hash, direction uint8) {
				t.Helper()
				target.Block = block
				if _, err := target.InspectRefund(t.Context(), source, fixtureDomain(direction), v.MessageID, c); err == nil {
					t.Fatal("accepted inconsistent cancellation", block, direction)
				}
			}
			source.Block[3] = 0
			reject(block, dir)
			source.Block[3] = 1
			reject(common.Hash{4}, dir)
			reject(common.Hash{1}, dir)
			reject(common.Hash{}, dir)
			reject(common.Hash{3, 0, 0, 0, 8}, dir)

			reject(block, 1-dir)
			c.EventData[len(data)-1] ^= 1 // Different retirement boundary.
			reject(block, dir)
		})
	}
}

func TestBatchControlScope(t *testing.T) {
	api := controlRPC{dispatcher: common.Address{1}, domain: common.Hash{2}, asset: common.Hash{3}, id: common.Hash{4}}
	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("eth", api); err != nil {
		t.Fatal(err)
	}
	client := ethclient.NewClient(rpc.DialInProc(server))
	defer client.Close()
	ctx := t.Context()
	msg := bridge.Message{ID: api.id, SourceNonce: 7, SourceDomain: api.domain, MessageType: bridge.AssetTransferKind, Asset: bridge.AssetTransfer{MappingCommitment: api.asset}}
	v := DispatcherView{Client: client, Dispatcher: api.dispatcher, Block: common.Hash{0, 1}}
	paused := v.NewDeliveryBatch()
	if state, err := paused.Delivery(ctx, msg); err != nil || !state.Paused {
		t.Fatal(state, err)
	}
	for _, mutate := range []func(*bridge.Message){
		func(m *bridge.Message) { m.SourceDomain[0]++ },
		func(m *bridge.Message) { m.Asset.MappingCommitment[0]++ },
		func(m *bridge.Message) { m.ID[0]++ },
	} {
		other := msg
		mutate(&other)
		if _, err := paused.Delivery(ctx, other); err == nil {
			t.Fatal("reused route or result across source, mapping or ID", other)
		}
	}
	v.Block = common.Hash{0, 0, 8}
	retired := v.NewDeliveryBatch()
	if state, err := retired.Delivery(ctx, msg); err != nil || !state.Retirement {
		t.Fatal("missed new retirement", state, err)
	}
	msg.SourceNonce = 8
	if _, err := retired.Delivery(ctx, msg); err == nil {
		t.Fatal("cached eligibility across the exclusive cutoff")
	}
	v.Block = common.Hash{0, 0, 0, 1}
	if state, err := v.NewDeliveryBatch().Delivery(ctx, msg); err != nil || state.Paused || state.Retirement {
		t.Fatal("old control leaked into new inspection", state, err)
	}
	if state, err := paused.Delivery(ctx, msg); err != nil || !state.Paused {
		t.Fatal("pinned inspection changed head", state, err)
	}
}
