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

func TestDecisionRecovery(t *testing.T) {
	var vectors struct {
		Valid          []decisionCase
		InvalidPairs   []decisionCase                 `json:"invalid_pairs"`
		InvalidWire    map[string]invalidRecoveryWire `json:"invalid_wire"`
		KeyRevealFault struct {
			protocol.KeyRevealFaultLocator
			SSZ, Root string
		} `json:"key_reveal_fault"`
	}
	data, err := os.ReadFile("../spec/testvectors/decision_recovery.json")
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
	value := func(t *testing.T, v decisionCase) protocol.DecisionRecovery {
		t.Helper()
		d := protocol.DecisionRecovery{DecisionRecoveryRound: v.Round}
		if v.Notice != "" {
			d.ActualRecoveryNotice = new(protocol.SignedRecoveryNotice)
			if err := codec.UnmarshalSSZ(d.ActualRecoveryNotice, raw(t, v.Notice)); err != nil {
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
			var got protocol.DecisionRecovery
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
			if _, err := codec.MarshalSSZ(&d); !errors.Is(err, protocol.ErrDecisionRecovery) {
				t.Errorf("marshal: %v", err)
			}
			if _, err := codec.HashTreeRoot(&d); !errors.Is(err, protocol.ErrDecisionRecovery) {
				t.Errorf("root: %v", err)
			}
			var got protocol.DecisionRecovery
			if err := codec.UnmarshalSSZ(&got, raw(t, v.SSZ)); !errors.Is(err, protocol.ErrDecisionRecovery) {
				t.Errorf("decode: %v", err)
			}
		})
	}
	for name, s := range vectors.InvalidWire {
		t.Run(name, func(t *testing.T) {
			s.check(t, codec.UnmarshalSSZ(new(protocol.DecisionRecovery), raw(t, s.SSZ)))
		})
	}
	f := vectors.KeyRevealFault
	decision := protocol.DecisionRecovery{KeyRevealFault: &f.KeyRevealFaultLocator}
	encoded, err := codec.MarshalSSZ(&decision)
	if err != nil || !bytes.Equal(encoded, raw(t, f.SSZ)) {
		t.Fatalf("fault decision encoding %x: %v", encoded, err)
	}
	root, err := codec.HashTreeRoot(&decision)
	if err != nil || hex.EncodeToString(root[:]) != f.Root {
		t.Fatalf("fault decision root %x: %v", root, err)
	}
	for _, body := range []protocol.ResultBody{{Predicate: protocol.InvalidKeyRevealPredicate}, {Recovery: decision}} {
		if _, err := body.BodyRoot(); !errors.Is(err, protocol.ErrKeyRevealFaultLocator) {
			t.Fatalf("accepted locator outside the predicate 3 schema: %v", err)
		}
	}
}
