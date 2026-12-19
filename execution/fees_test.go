package execution_test

import (
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
)

func TestFeeVectors(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/da-fees.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Meter []struct {
			Name     string
			Envelope hexutil.Bytes
			Units    uint64
		}
		Price []struct {
			Weights               [2]uint64
			Rate, Min, Max, Price uint64
			Execution, Blob       string
		}
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	for _, tc := range v.Meter {
		t.Run(tc.Name, func(t *testing.T) {
			var tx types.Transaction
			if err := tx.UnmarshalBinary(tc.Envelope); err != nil {
				t.Fatal(err)
			}
			got, err := execution.MeterDA(&tx, protocol.V1Rules().DAEnvelopeUnits)
			if err != nil || got != tc.Units {
				t.Fatalf("%d != %d: %v", got, tc.Units, err)
			}
		})
	}
	for _, tc := range v.Price {
		exec, ok := new(big.Int).SetString(tc.Execution, 10)
		if !ok {
			t.Fatal(tc.Execution)
		}
		blob, ok := new(big.Int).SetString(tc.Blob, 10)
		if !ok {
			t.Fatal(tc.Blob)
		}
		params := protocol.DAParameters{BlobWeight: tc.Weights[0], ExecutionWeight: tc.Weights[1], Rate: tc.Rate, Minimum: tc.Min, Maximum: tc.Max}
		if price := params.Price(exec, blob); price != tc.Price {
			t.Fatalf("price %d want %d", price, tc.Price)
		}
	}
}
