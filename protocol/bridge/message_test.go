package bridge

import (
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

func checkRecordedDelivery(t *testing.T, direction uint8, env Envelope, id common.Hash, raw []byte) {
	t.Helper()
	got, err := DecodeRecordedDelivery(env.SourceDomain, id, raw)
	if direction != EthereumToMetis {
		if err == nil {
			t.Fatal("accepted reverse delivery for Metis settlement")
		}
		return
	}
	if err != nil || got.MessageType != env.MessageType || got.SourceFee.AmountWei.Cmp(env.SourceFee.AmountWei) != 0 {
		t.Fatal("lost settlement type or source fee", err)
	}
	other := env.SourceDomain
	other[0] ^= 1
	if _, err := DecodeRecordedDelivery(other, id, raw); err == nil {
		t.Fatal("accepted envelope from a different root domain")
	}
	id[0] ^= 1
	if _, err := DecodeRecordedDelivery(env.SourceDomain, id, raw); err == nil {
		t.Fatal("accepted a different journaled message")
	}
}

func TestGenericVectors(t *testing.T) {
	var cases []struct {
		Canonical hexutil.Bytes
		Commitments
	}
	data, err := os.ReadFile("../../spec/testvectors/bridge/generic.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) != 2 {
		t.Fatal("both directions required")
	}
	for i, v := range cases {
		d := SourceDomain{SourceChainId: big.NewInt(1), SourceNetworkInstanceId: common.BigToHash(big.NewInt(2)), TargetChainId: big.NewInt(3), TargetNetworkInstanceId: common.BigToHash(big.NewInt(4)), OutboxInstanceId: common.BigToHash(big.NewInt(5)), BridgeVersion: 1, Direction: uint8(i)}
		e, c, ids, err := DecodeGeneric(d, v.Canonical)
		if err != nil || ids != v.Commitments || e.SourceNonce != 7 || c.TargetGasLimit != 65537 {
			t.Fatalf("direction %d: %+v %v", i, ids, err)
		}
		checkRecordedDelivery(t, d.Direction, e, v.MessageID, v.Canonical)
		wrong := e
		wrong.SourceFee.ServiceGasUnits++
		wire, err := messageArgs.Pack(wrong)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := DecodeGeneric(d, wire); err == nil {
			t.Fatal("accepted wrong Generic units")
		}
		other := d
		other.BridgeVersion = 2
		if _, err := other.Hash(); err == nil {
			t.Fatal("accepted unknown bridge version")
		}
		other = d
		other.OutboxInstanceId[31]++
		if _, _, _, err := DecodeGeneric(other, v.Canonical); err == nil {
			t.Fatal("replayed envelope in another instance")
		}
		if _, _, _, err = DecodeGeneric(d, append(v.Canonical, 0)); err == nil {
			t.Fatal("accepted trailing bytes")
		}
		d.Direction = 1 - d.Direction
		if _, _, _, err = DecodeGeneric(d, v.Canonical); err == nil {
			t.Fatal("accepted other domain")
		}
	}
}

func TestAssetVectors(t *testing.T) {
	var cases []struct {
		ServiceGasUnits uint64 `json:",string"`
		Canonical       hexutil.Bytes
		Commitments
	}
	data, err := os.ReadFile("../../spec/testvectors/bridge/asset.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) != 2 {
		t.Fatal("expected both directions")
	}
	for i, v := range cases {
		d := SourceDomain{SourceChainId: big.NewInt(1), SourceNetworkInstanceId: common.BigToHash(big.NewInt(2)), TargetChainId: big.NewInt(3), TargetNetworkInstanceId: common.BigToHash(big.NewInt(4)), OutboxInstanceId: common.BigToHash(big.NewInt(5)), BridgeVersion: 1, Direction: uint8(i)}
		e, a, ids, err := DecodeAsset(d, v.Canonical)
		if err != nil || ids != v.Commitments || e.SourceFee.ServiceGasUnits != v.ServiceGasUnits || a.MappingVersion != 3 || a.Amount.String() != "79228162514264337593543950337" || a.Direction != d.Direction {
			t.Fatalf("direction %d: %+v %v", i, ids, err)
		}
		checkRecordedDelivery(t, d.Direction, e, v.MessageID, v.Canonical)
		if _, _, _, err := DecodeGeneric(d, v.Canonical); err == nil {
			t.Fatal("asset accepted as a generic call")
		}
		if _, _, _, err := DecodeAsset(d, append(v.Canonical, 0)); err == nil {
			t.Fatal("accepted trailing bytes")
		}
		other := e
		other.SourceFee.ServiceGasUnits++
		wire, err := messageArgs.Pack(other)
		if err != nil {
			t.Fatal(err)
		}
		_, _, changed, err := DecodeAsset(d, wire)
		if d.Direction == EthereumToMetis {
			if err != nil || changed.MessageID == ids.MessageID || changed.Leaf == ids.Leaf || changed.SourceKey != ids.SourceKey {
				t.Fatal("new source weight must bind a different message", err)
			}
		} else if err == nil {
			t.Fatal("accepted M2E service units")
		}
		other = e
		other.SourceFee.CanonicalMessageBytes++
		wire, err = messageArgs.Pack(other)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := DecodeAsset(d, wire); err == nil {
			t.Fatal("accepted wrong canonical length")
		}
		for _, alter := range []func(*AssetTransfer){
			func(a *AssetTransfer) { a.Direction = 1 - a.Direction },
			func(a *AssetTransfer) { a.Amount = big.NewInt(0) },
			func(a *AssetTransfer) { a.Recipient = common.Address{} },
			func(a *AssetTransfer) { a.RefundRecipient = common.Address{} },
			func(a *AssetTransfer) { a.AssetId = common.Hash{} },
		} {
			bad := a
			alter(&bad)
			e.Payload, err = assetArgs.Pack(bad)
			if err != nil {
				t.Fatal(err)
			}
			wire, err := messageArgs.Pack(e)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := DecodeAsset(d, wire); err == nil || err.Error() != "invalid asset payload" {
				t.Fatalf("bad asset accepted or wrong reason: %v", err)
			}
		}
	}
}

func TestRootIdentity(t *testing.T) {
	var v struct {
		Identity RootIdentity
		ID       common.Hash
	}
	data, err := os.ReadFile("../../spec/testvectors/bridge/root.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	id, err := v.Identity.ID()
	if err != nil || id != v.ID {
		t.Fatalf("root identity %s: %v", id, err)
	}
	for _, change := range []func(*RootIdentity){
		func(r *RootIdentity) { r.BridgeVersion = 0 },
		func(r *RootIdentity) { r.BridgeVersion = 2 },
		func(r *RootIdentity) { r.EpochCapacity = 1<<32 + 1 },
		func(r *RootIdentity) {
			r.Epoch = ^uint64(0)
			r.EpochStartNonce = r.Epoch * r.EpochCapacity
			r.RootGlobalCount = r.EpochStartNonce + r.EpochCount
		},
	} {
		other := v.Identity
		change(&other)
		raw, err := other.EncodeABI()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = DecodeRootIdentity(raw); err == nil {
			t.Fatal("accepted invalid root identity", other)
		}
	}
}
