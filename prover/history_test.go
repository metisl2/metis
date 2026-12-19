package prover

import (
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
)

func TestHistoryFacts(t *testing.T) {
	v, err := jsonfile.Read[struct {
		Network, EthereumGenesis, Union common.Hash
		Batches                         []struct {
			Facts          []HistoryFact
			Authentication common.Hash
		}
	}]("../spec/testvectors/da/history-facts.json")
	if err != nil {
		t.Fatal(err)
	}
	var union []HistoryFact
	for _, b := range v.Batches {
		if got, err := HistoryFactsDigest(v.Network, v.EthereumGenesis, b.Facts); err != nil || got != b.Authentication {
			t.Fatal("batch facts", got, err)
		}
		union = append(union, b.Facts...)
	}
	slices.Reverse(union)
	if got, err := HistoryFactsDigest(v.Network, v.EthereumGenesis, union); err != nil || got != v.Union {
		t.Fatal("union", got, err)
	}
	bad := union[0]
	bad.ExecutionHash[0] ^= 1
	if _, err := HistoryFactsDigest(v.Network, v.EthereumGenesis, append(union, bad)); err == nil {
		t.Fatal("conflicting facts")
	}
	if _, err := HistoryFactsDigest(v.Network, v.EthereumGenesis, nil); err == nil {
		t.Fatal("omitted parent")
	}
	if _, err := HistoryFactsDigest(common.Hash{}, v.EthereumGenesis, union); err == nil {
		t.Fatal("omitted Metis network")
	}
	if _, err := HistoryFactsDigest(v.Network, common.Hash{}, union); err == nil {
		t.Fatal("omitted Ethereum genesis")
	}
}
