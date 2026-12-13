package consensus

import (
	"encoding/json"
	"math/big"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

func TestTieScores(t *testing.T) {
	o := protocol.Open{Height: 100}
	a, b := protocol.SignedBid{}, protocol.SignedBid{}
	a.Bid.SequencerIndex, b.Bid.SequencerIndex = 1, 2
	for i, expected := range []string{"daae096dc57ff901b9a69a4b9132754bd32712a23fdf70be32789bbf2bd62d45", "468fbc6382d02f16f55924892ccb437f4df069e845c8c4082a4b6ab1ef93502d"} {
		if tieScore(o.Parent.BlockID, o.Height, uint64(i+1)) != common.HexToHash(expected) {
			t.Fatal("wrong tie score", i)
		}
	}
	for _, o.Attempt = range []uint64{1, 2, 33} {
		if !Better(o, b, a) || Better(o, a, b) {
			t.Fatal("tie changed on retry")
		}
	}
	score := common.Hash{1}
	if !winsTie(1, 2, score, score) || winsTie(2, 1, score, score) {
		t.Fatal("identical scores must prefer the smaller index")
	}
	a.Bid.Amount = 1
	if !Better(o, a, b) {
		t.Fatal("price must precede score")
	}
}

func TestReceiptPricing(t *testing.T) {
	parent := &state.BidState{Members: map[uint64]state.Member{1: {Permission: true, ActiveGwei: 2000}}}
	parent.MinBond, parent.MaxBid, parent.FixedReward = 1000, 200, 10
	parent.Custody.RewardPoolGwei = 10
	for _, tc := range []struct{ tips, minimum, reward, cap, want uint64 }{
		{0, 0, 10, 200, 0}, {100000000000, 0, 10, 200, 70}, {100000000000, 60, 10, 200, 50}, {100000000000, 60, 9, 200, 40}, {100000000000, 0, 10, 25, 25}, {1500000000, 0, 10, 200, 1}, {100000000000, 101, 0, 200, 0},
	} {
		p := DefaultPoolBidPrices()
		p.MinProfitGwei, p.MaxBidGwei = tc.minimum, tc.cap
		parent.Custody.RewardPoolGwei = tc.reward
		var txs types.Transactions
		var receipts types.Receipts
		for i := range 2 {
			tx := types.NewTx(&types.LegacyTx{Nonce: uint64(i), Gas: 1000000, GasPrice: new(big.Int).SetUint64(100 + tc.tips/100000)})
			txs = append(txs, tx)
			receipts = append(receipts, &types.Receipt{GasUsed: 50000, TxHash: tx.Hash(), Status: uint64(i)})
		}
		got, err := p.quote(t.Context(), parent, 1, big.NewInt(100), txs, receipts)
		if err != nil || got != tc.want {
			t.Fatalf("%+v: %d %v", tc, got, err)
		}
		receipts[0], receipts[1] = receipts[1], receipts[0]
		if _, err = p.quote(t.Context(), parent, 1, big.NewInt(100), txs, receipts); err == nil {
			t.Fatal("reordered receipts")
		}
	}
	p := PoolBidPrices{Mode: "fixed", Fixed: FixedBidPrices{EmptyGwei: 100}, BondReserveGwei: 20}
	for active, want := range map[uint64]uint64{1050: 30, 1000: 0} {
		parent.Members[1] = state.Member{Permission: true, ActiveGwei: active}
		got, err := p.quote(t.Context(), parent, 1, nil, nil, nil)
		if err != nil || got != want {
			t.Fatal(active, got, err)
		}
	}
	if parent.ValidateBid(1, 1) == nil {
		t.Fatal("positive bid at minimum bond")
	}
	parent.Members[1] = state.Member{Permission: true, ActiveGwei: 999}
	if parent.ValidateBid(1, 0) == nil {
		t.Fatal("zero bid below minimum bond")
	}
}

func TestInterleavedAccountSuffix(t *testing.T) {
	signer := types.LatestSignerForChainID(big.NewInt(1))
	var list [][]byte
	for i, id := range []byte{1, 2, 1, 2, 1} {
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{id}, 32))
		if err != nil {
			t.Fatal(err)
		}
		tx, err := types.SignNewTx(key, signer, &types.LegacyTx{Nonce: uint64(i / 2)})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, raw)
	}
	want := [][]byte{list[0], list[1], list[3]}
	got, err := skipAccountSuffix(signer, list, 2)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("interleaved sender suffix", err)
	}
}

func TestBidConfig(t *testing.T) {
	var cfg PoolBidPrices
	if err := json.Unmarshal([]byte(`{"fixed":{"funded_gwei":0}}`), &cfg); err != nil || cfg.Mode != "adaptive" || cfg.ShareBPS != 7000 || cfg.Fixed.FundedGwei != 0 {
		t.Fatal(cfg, err)
	}
	for _, raw := range []string{`{"mode":"other"}`, `{"share_bps":10001}`, `{"base_bid_gwei":-1}`, `{"fixed":{"funded":1}}`} {
		if json.Unmarshal([]byte(raw), &cfg) == nil {
			t.Fatal(raw)
		}
	}
}
