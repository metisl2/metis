package bridge

import (
	"bytes"
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/protocol"
)

type reference struct {
	Canonical    hexutil.Bytes
	SourceDomain common.Hash
	Commitments
	Event struct {
		Topics []common.Hash
		Data   hexutil.Bytes
	}
}

func vectors(t *testing.T, name string) []reference {
	t.Helper()
	data, err := os.ReadFile("../../spec/testvectors/bridge/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var v []reference
	if err = json.Unmarshal(data, &v); err != nil || len(v) != 2 {
		t.Fatal(err)
	}
	return v
}
func descriptor(direction uint8) SourceDomain {
	n := int64(direction)
	word := func(n int64) common.Hash { return common.BigToHash(big.NewInt(n)) }
	return SourceDomain{SourceChainId: big.NewInt(1 + 2*n), TargetChainId: big.NewInt(3 - 2*n), SourceNetworkInstanceId: word(2 + 2*n), TargetNetworkInstanceId: word(4 - 2*n), OutboxInstanceId: word(5 + n), BridgeVersion: 1, Direction: direction}
}
func TestOriginalTokenRouteDirections(t *testing.T) {
	// Six independent ABI words for underlying, original token, kind, precision,
	// generation and direction mask. One-way routes remain valid for Standard.
	for _, kind := range []byte{3, 4} {
		for _, mask := range []byte{1, 2, 3} {
			var raw []byte
			for _, field := range []byte{7, 8, kind, 6, 1, mask} {
				raw = append(raw, common.Hash{31: field}.Bytes()...)
			}
			for _, direction := range []byte{EthereumToMetis, MetisToEthereum} {
				route, err := DecodeRoute(raw, direction)
				want := mask == 3 || (kind == 3 && mask == 1<<direction)
				if (err == nil) != want || (want && (route.Representation != (common.Address{19: 8}) || route.Directions != mask)) {
					t.Fatalf("kind %d mask %d direction %d returned %+v, %v", kind, mask, direction, route, err)
				}
			}
		}
	}
}

func TestMessageVectors(t *testing.T) {
	for _, kind := range []string{"asset", "generic"} {
		for i, v := range vectors(t, kind) {
			d := descriptor(uint8(i))
			e, c, raw, err := DecodeAppendLog(d, v.Event.Topics, v.Event.Data)
			if err != nil || e.SourceDomain != v.SourceDomain || c != v.Commitments || !bytes.Equal(raw, v.Canonical) || e.SourceNonce != 7 || e.FeeVersion != 9 || e.FeeAmount.Cmp(big.NewInt(10)) != 0 {
				t.Fatal(kind, i, c, err)
			}
			if kind == "generic" {
				call, err := e.Generic()
				if err != nil || call.TargetGas != 65537 || !bytes.Equal(call.Data, []byte{0xaa, 0xbb, 0xcc}) {
					t.Fatal(call, err)
				}
				if _, err = e.Asset(); err == nil {
					t.Fatal("generic accepted as asset")
				}
			} else {
				a, err := e.Asset()
				if err != nil || a.Amount.String() != "79228162514264337593543950337" {
					t.Fatal(a, err)
				}
				if _, err = e.Generic(); err == nil {
					t.Fatal("asset accepted as generic")
				}
				a.Recipient, a.RefundRecipient = a.RefundRecipient, a.Recipient
				payload, _ := assetArgs.Pack(a)
				swapped := e.Envelope
				swapped.Payload = payload
				if swapped.Commitments(v.SourceDomain, 7).MessageID == c.MessageID {
					t.Fatal("payees not bound")
				}
			}
			if _, err = DecodeRecordedDelivery(v.SourceDomain, 7, c.MessageID, raw); err != nil {
				t.Fatal(err)
			}
			if _, err = DecodeRecordedDelivery(v.SourceDomain, 8, c.MessageID, raw); err == nil {
				t.Fatal("wrong nonce")
			}
			next := e.Commitments(v.SourceDomain, 8)
			if next.SourceKey != c.SourceKey || next.MessageID == c.MessageID {
				t.Fatal("wrong position binding")
			}
			other := v.SourceDomain
			other[0] ^= 1
			if _, err = DecodeRecordedDelivery(other, 7, c.MessageID, raw); err == nil {
				t.Fatal("wrong domain")
			}
			for _, version := range []uint32{0, 2} {
				bad := d
				bad.BridgeVersion = protocol.BridgeVersion(version)
				if _, _, err := DecodeAppended(bad, 7, raw); err == nil {
					t.Fatal("unsupported version")
				}
			}
			for j := range v.Event.Topics {
				v.Event.Topics[j][0] ^= 1
				if _, _, _, err = DecodeAppendLog(d, v.Event.Topics, v.Event.Data); err == nil {
					t.Fatal("bad topic", j)
				}
				v.Event.Topics[j][0] ^= 1
			}
			v.Event.Data[127] ^= 1
			if m, got, _, err := DecodeAppendLog(d, v.Event.Topics, v.Event.Data); err != nil || got != c || m.FeeAmount.Cmp(e.FeeAmount) == 0 {
				t.Fatal("fee altered identity", err)
			}
		}
	}
}
func TestBadArchives(t *testing.T) {
	data, err := os.ReadFile("../../spec/testvectors/bridge/wire.json")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Bad []struct {
			Reason string
			Raw    hexutil.Bytes
		}
		MaxNonce reference
	}
	if err = json.Unmarshal(data, &w); err != nil || len(w.Bad) == 0 {
		t.Fatal(err)
	}
	for _, v := range w.Bad {
		if _, err = DecodeEnvelope(v.Raw); err == nil {
			t.Fatal(v.Reason)
		}
	}
	if _, c, err := DecodeAppended(descriptor(0), ^uint64(0), w.MaxNonce.Canonical); err != nil || c != w.MaxNonce.Commitments {
		t.Fatal(c, err)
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
		if _, err := other.ID(); err == nil {

			t.Fatal("accepted invalid root identity", other)
		}
	}
}
