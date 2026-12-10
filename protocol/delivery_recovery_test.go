package protocol_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"

	dynssz "github.com/pk910/dynamic-ssz"

	"github.com/metisl2/metis/protocol"
)

type decisionCase struct {
	Name, Notice, SSZ, Root string
	Round                   uint64
}

func TestDeliveryRecovery(t *testing.T) {
	var vectors struct {
		Valid        []decisionCase
		InvalidPairs []decisionCase                 `json:"invalid_pairs"`
		InvalidWire  map[string]invalidRecoveryWire `json:"invalid_wire"`
	}
	data, err := os.ReadFile("../spec/testvectors/delivery-recovery.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	raw := func(t *testing.T, s string) []byte {
		t.Helper()
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	codec := dynssz.NewDynSsz(nil)
	value := func(t *testing.T, v decisionCase) protocol.DeliveryRecovery {
		t.Helper()
		d := protocol.DeliveryRecovery{RecoveryRound: v.Round}
		if v.Notice != "" {
			d.Notice = new(protocol.SignedRecoveryNotice)
			if err := codec.UnmarshalSSZ(d.Notice, raw(t, v.Notice)); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	for _, v := range vectors.Valid {
		t.Run(v.Name, func(t *testing.T) {
			want := value(t, v)
			wire := raw(t, v.SSZ)
			buf, err := codec.MarshalSSZ(&want)
			if err != nil || !bytes.Equal(buf, wire) {
				t.Fatalf("encode: got %x, %v; want %x", buf, err, wire)
			}
			var got protocol.DeliveryRecovery
			if err := codec.UnmarshalSSZ(&got, wire); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatal("decoded recovery fields differ")
			}
			root, err := codec.HashTreeRoot(&want)
			if err != nil || hex.EncodeToString(root[:]) != v.Root {
				t.Fatalf("root: got %x, %v; want %s", root, err, v.Root)
			}
		})
	}
	for _, v := range vectors.InvalidPairs {
		t.Run(v.Name, func(t *testing.T) {
			d := value(t, v)
			if _, err := codec.MarshalSSZ(&d); !errors.Is(err, protocol.ErrDeliveryRecovery) {
				t.Errorf("marshal: %v", err)
			}
			if _, err := codec.HashTreeRoot(&d); !errors.Is(err, protocol.ErrDeliveryRecovery) {
				t.Errorf("root: %v", err)
			}
			var got protocol.DeliveryRecovery
			if err := codec.UnmarshalSSZ(&got, raw(t, v.SSZ)); !errors.Is(err, protocol.ErrDeliveryRecovery) {
				t.Errorf("decode: %v", err)
			}
		})
	}
	for name, s := range vectors.InvalidWire {
		t.Run(name, func(t *testing.T) {
			s.check(t, codec.UnmarshalSSZ(new(protocol.DeliveryRecovery), raw(t, s.SSZ)))
		})
	}
}
