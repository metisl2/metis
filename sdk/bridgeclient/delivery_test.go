package bridgeclient

import (
	"bytes"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol/bridge"
)

type controlRead struct {
	To    common.Address
	Input hexutil.Bytes
}

type controlRPC struct {
	dispatcher, outbox common.Address
	id, asset, version common.Hash
}

// The first byte of the selected block identifies the fixture's status,
// followed by the pause bit, the exclusive retirement cutoff and the paid bit.
func (r controlRPC) Call(call controlRead, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	block, ok := at.Hash()
	if !ok {
		return nil, fmt.Errorf("missing block hash")
	}
	word := func(n byte) hexutil.Bytes { return common.LeftPadBytes([]byte{n}, 32) }
	// Selectors from cast sig against the public contract ABI.
	if call.To == r.outbox && call.Input.String() == "0x34fa029a" {
		return word(1), nil
	}
	if call.To == r.dispatcher {
		switch call.Input.String() {
		case fmt.Sprintf("0x3c6cf473%x", r.id[:]):
			return word(block[0]), nil
		case "0x0c457a41":
			return word(block[1]), nil
		case fmt.Sprintf("0x07096a24%x%x", r.asset[:], r.version[:]):
			return word(block[2]), nil
		case fmt.Sprintf("0x5c5aa4e0%x", r.id[:]):
			return word(block[3]), nil
		}
	}
	return nil, fmt.Errorf("unexpected control query %v", call)
}

func TestDeliveryControls(t *testing.T) {
	for _, kind := range []string{"asset", "generic"} {
		vectors, err := jsonfile.Read[[]struct {
			Descriptor             struct{ Direction uint8 }
			Canonical              hexutil.Bytes
			MappingServiceGasUnits uint64 `json:",string"`
			MessageID              common.Hash
		}]("../../spec/testvectors/bridge/" + kind + ".json")
		if err != nil || len(vectors) != 2 {
			t.Fatal(err, len(vectors))
		}
		for _, v := range vectors {
			domain := bridge.SourceDomain{SourceChainId: big.NewInt(1), SourceNetworkInstanceId: common.Hash{31: 2}, TargetChainId: big.NewInt(3), TargetNetworkInstanceId: common.Hash{31: 4}, OutboxInstanceId: common.Hash{31: 5}, BridgeVersion: 1, Direction: v.Descriptor.Direction}
			msg, _, err := scheduler.DecodeMessage(domain, v.Canonical, v.MappingServiceGasUnits)
			if err != nil {
				t.Fatal(err)
			}
			t.Run(fmt.Sprintf("%s-%d", kind, domain.Direction), func(t *testing.T) {
				api := controlRPC{dispatcher: common.Address{1}, outbox: common.Address{2}, id: v.MessageID, asset: msg.Asset.AssetId, version: common.BigToHash(new(big.Int).SetUint64(uint64(msg.Asset.MappingVersion)))}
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
					{common.Hash{3, 1, 7}, DeliveryState{Status: bridge.StatusDisabled}},
					{common.Hash{0, 1, 7}, DeliveryState{Paused: true}},
					{common.Hash{3, 1, 8}, DeliveryState{Status: bridge.StatusDisabled, Retirement: kind == "asset"}},
					{common.Hash{2, 1, 8}, DeliveryState{Status: bridge.StatusFailed}},
					{common.Hash{1, 1, 8}, DeliveryState{Status: bridge.StatusSucceeded}},
				} {
					view.Block = tc.block
					got, err := view.Delivery(ctx, msg)
					if err != nil || got != tc.want {
						t.Fatalf("block %x: got %+v, want %+v, error %v", tc.block, got, tc.want, err)
					}
				}
				if paid, err := view.RefundPaid(ctx, msg.ID); err != nil || paid {
					t.Fatal(paid, err)
				}
				if paused, err := SendingPaused(ctx, client, api.outbox, view.Block); err != nil || !paused {
					t.Fatal(paused, err)
				}
				view.Block = common.Hash{4}
				if _, err := view.Delivery(ctx, msg); err == nil {
					t.Fatal("accepted an unknown status")
				}
			})
		}
	}
}

type refundRPC struct {
	controlRPC
	block, commitment common.Hash
}

func (r refundRPC) GetStorageAt(addr common.Address, slot common.Hash, at rpc.BlockNumberOrHash) (common.Hash, error) {
	block, ok := at.Hash()
	key := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_REFUND_ENTITLEMENT_SLOT_V1")), r.id[:])
	if !ok || slot != key || addr != r.dispatcher {
		return common.Hash{}, fmt.Errorf("unexpected refund lookup at %v", at)
	}
	// Keep the entitlement constant while varying the destination status.
	if block[1] != r.block[1] {
		return common.Hash{}, nil
	}
	return r.commitment, nil
}

func TestInspectRefund(t *testing.T) {
	vectors, err := jsonfile.Read[[]struct {
		Descriptor              struct{ Direction uint8 }
		Canonical               hexutil.Bytes
		MessageID, SourceDomain common.Hash
	}]("../../spec/testvectors/bridge/asset.json")
	if err != nil || len(vectors) != 2 {
		t.Fatal(err, len(vectors))
	}
	for _, v := range vectors {
		t.Run(fmt.Sprint(v.Descriptor.Direction), func(t *testing.T) {
			// The vector transfers 2^96+1 base units of asset 5, version 3,
			// with refund recipient 0x0c. Append two fixed commitment words.
			word := func(n byte) []byte { return common.LeftPadBytes([]byte{n}, 32) }
			amount := word(1)
			amount[19] = 1
			data := bytes.Join([][]byte{v.SourceDomain[:], v.MessageID[:], word(5), word(3), amount, word(12), word(13), word(14)}, nil)
			api := refundRPC{controlRPC{dispatcher: common.Address{1}, id: v.MessageID}, common.Hash{2, 1}, crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_REFUND_ENTITLEMENT_V1")), data)}
			server := rpc.NewServer()
			defer server.Stop()
			if err := server.RegisterName("eth", api); err != nil {
				t.Fatal(err)
			}
			client := ethclient.NewClient(rpc.DialInProc(server))
			defer client.Close()
			source := DispatcherView{Client: client, Dispatcher: api.dispatcher, Block: common.Hash{1}}
			target := DispatcherView{Client: client, Dispatcher: api.dispatcher, Block: api.block}
			c := indexer.RefundCandidate{MessageID: v.MessageID, Dispatcher: api.dispatcher, Envelope: v.Canonical, EventData: data}
			dir := v.Descriptor.Direction
			for _, paid := range []byte{0, 1} {
				source.Block[3] = paid
				got, err := target.InspectRefund(t.Context(), source, dir, v.MessageID, c)
				if err != nil || got.Paid != (paid == 1) || got.Terms.Amount.Cmp(new(big.Int).SetBytes(amount)) != 0 || got.Terms.RefundRecipient != common.BytesToAddress(word(12)) {
					t.Fatal("incorrect refund state", got, err)
				}
			}
			reject := func(block common.Hash, direction uint8) {
				t.Helper()
				target.Block = block
				if _, err := target.InspectRefund(t.Context(), source, direction, v.MessageID, c); err == nil {
					t.Fatal("accepted invalid entitlement", block, direction)
				}
			}
			source.Block[3] = 0
			reject(common.Hash{3, 1}, dir) // Disabled even with a matching commitment.
			reject(common.Hash{1, 1}, dir)
			reject(common.Hash{0, 1}, dir)
			reject(common.Hash{2}, dir) // Failed without an entitlement.
			reject(api.block, 1-dir)
			c.EventData[len(data)-1] ^= 1 // Different retirement boundary.
			reject(api.block, dir)
		})
	}
}
