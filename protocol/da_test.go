package protocol

import (
	"bytes"
	"encoding/json"
	"math/big"
	"testing"
)

func TestPrice(t *testing.T) {
	tests := []struct {
		name       string
		p          DAParameters
		exec, blob *big.Int
		want       uint64
	}{
		{"round once", DAParameters{500000, 500000, 1000000, 0, 100}, big.NewInt(1), big.NewInt(1), 1},
		{"ceil", DAParameters{1, 1, 1, 0, 100}, big.NewInt(1), big.NewInt(0), 1},
		{"floor", DAParameters{1, 1, 1, 3, 100}, big.NewInt(1), big.NewInt(0), 3},
		{"wide before clamp", DAParameters{1, 1, 1, 0, 100}, new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(1), 100},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.Price(tc.exec, tc.blob); got != tc.want {
				t.Fatalf("got %d want %d", got, tc.want)
			}
		})
	}
}

func TestZeroPriceJSON(t *testing.T) {
	params := DAParameters{BlobWeight: 1, Rate: 1}
	quote := DAQuote{Parameters: params, PriceWei: new(params.Price(big.NewInt(5), big.NewInt(1))), ProtocolVersion: 1, ExecutionTime: 100}
	config := DAFeeConfig{DAQuote: quote, Charged: &quote}
	for _, unsupported := range []bool{false, true} {
		if unsupported {
			config.DAQuote = DAQuote{Predicted: true, PredictionError: "unsupported version"}
		}
		raw, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			PriceWei json.RawMessage
			Charged  struct{ PriceWei json.RawMessage }
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(decoded.Charged.PriceWei, []byte("0")) || unsupported && decoded.PriceWei != nil || !unsupported && string(decoded.PriceWei) != "0" {
			t.Fatalf("incorrect zero or unavailable price: %s", raw)
		}
	}
}
