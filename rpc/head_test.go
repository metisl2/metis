package rpc

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/protocol"
)

type sampleHistory struct {
	historyView
	head protocol.Head
}

func (s sampleHistory) Head() protocol.Head { return s.head }
func (s sampleHistory) InstalledHeadAt(h uint64) (protocol.Head, error) {
	return s.head, nil
}

// The SDK reads the same hand-written wire responses. Decoding them directly
// into Go structs would mask case changes in Head/head and lost nulls.
func TestNativeHeadWire(t *testing.T) {
	head := protocol.Head{H: 7, E: 6, Time: 120, BlockID: common.Hash{31: 12}, ConsensusRoot: common.Hash{31: 15}, ExecutionHash: common.Hash{31: 16}, ExecutionRoot: common.Hash{31: 17}}
	api := newNativeAPI(func(context.Context) historyView { return sampleHistory{head: head} }, nil)
	flat, err := api.GetCommonHead(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(map[string]any{
		"metis_getCommonHead":   flat,
		"metis_getRequestQueue": RequestQueue{Head: head, Hub: common.HexToAddress("0x1100"), Owner: common.Address{19: 3}, Allocated: 3, Exported: 2, Consumed: 2},
		"metis_getKeyUsage":     KeyUsage{Head: head, KeyID: common.Hash{31: 11}, InUse: true, Role: new("sequencer"), SequencerIndex: new(hexutil.Uint64)},
	})
	if err != nil {
		t.Fatal(err)
	}
	sample, err := os.ReadFile("../spec/testvectors/native-rpc.json")
	if err != nil {
		t.Fatal(err)
	}
	var got, want map[string]any
	if err := json.Unmarshal(sample, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(wire, &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("native RPC differs from SDK samples: %s (%v)", wire, err)
	}
}
