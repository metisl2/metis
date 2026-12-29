package consensus

import (
	"encoding/json"
	"math"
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
	better := func(o protocol.Open, a, b protocol.SignedBid) bool {
		result := freezeBids(t.Context(), o, &state.BidState{MaxBondGwei: 100}, []protocol.SignedBid{a, b}, func(protocol.SignedBid) bool { return true })
		return result.winner.Bid == a.Bid
	}
	a, b := protocol.SignedBid{}, protocol.SignedBid{}
	a.Bid.SequencerIndex, b.Bid.SequencerIndex = 1, 2
	for i, expected := range []string{"daae096dc57ff901b9a69a4b9132754bd32712a23fdf70be32789bbf2bd62d45", "468fbc6382d02f16f55924892ccb437f4df069e845c8c4082a4b6ab1ef93502d"} {
		if tieScore(o.Parent.BlockID, o.Height, uint64(i+1)) != common.HexToHash(expected) {
			t.Fatal("wrong tie score", i)
		}
	}
	for _, o.Attempt = range []uint64{1, 2, 33} {
		if !better(o, b, a) || better(o, a, b) {
			t.Fatal("tie changed on retry")
		}
	}
	score := common.Hash{1}
	if !winsTie(1, 2, score, score) || winsTie(2, 1, score, score) {
		t.Fatal("identical scores must prefer the smaller index")
	}
	a.Bid.Amount = 1
	if !better(o, a, b) {
		t.Fatal("price must precede score")
	}
}

func TestReceiptPricing(t *testing.T) {
	parent := &state.BidState{Members: map[uint64]state.Member{1: {Permission: true, ActiveGwei: 2000, BidBalanceGwei: 1000}}}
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
		p.BidReserveGwei = 970
		if got, err := p.quote(t.Context(), parent, 1, big.NewInt(100), txs, receipts); err != nil || got != min(tc.want, 30) {
			t.Fatal("reserved quote", got, err)
		}
		receipts[0], receipts[1] = receipts[1], receipts[0]
		if _, err = p.quote(t.Context(), parent, 1, big.NewInt(100), txs, receipts); err == nil {
			t.Fatal("reordered receipts")
		}
	}
	p := PoolBidPrices{Mode: "fixed", Fixed: FixedBidPrices{EmptyGwei: 100}}
	for active, want := range map[uint64]uint64{30: 30, 0: 0} {
		parent.Members[1] = state.Member{Permission: true, ActiveGwei: 1000, BidBalanceGwei: active}
		got, err := p.quote(t.Context(), parent, 1, nil, nil, nil)
		if err != nil || got != want {
			t.Fatal(active, got, err)
		}
	}
	parent.Members[1] = state.Member{Permission: true, ActiveGwei: 1000, BidBalanceGwei: 1}
	if parent.ValidateBid(1, 1) != nil || parent.ValidateBid(1, 2) == nil {
		t.Fatal("bid balance at minimum bond")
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
	draft := newDraft(list, nil, signer)
	err := draft.skipAccountSuffix(2)
	got := draft.input().Transactions
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("interleaved sender suffix", err)
	}
}

func TestBidConfig(t *testing.T) {
	var cfg PoolBidPrices
	if err := json.Unmarshal([]byte(`{"fixed":{"funded_gwei":0}}`), &cfg); err != nil || cfg.Mode != "adaptive" || cfg.ShareBPS != 7000 || cfg.Fixed.FundedGwei != 0 || cfg.BidReserveGwei != 0 {
		t.Fatal(cfg, err)
	}
	for _, reserve := range []uint64{0, 30, math.MaxUint64} {
		raw, err := json.Marshal(map[string]uint64{"bid_reserve_gwei": reserve})
		if err != nil || json.Unmarshal(raw, &cfg) != nil || cfg.BidReserveGwei != reserve {
			t.Fatal(reserve, err)
		}
	}
	for _, raw := range []string{`{"bid_reserve_gwei":-1}`, `{"bid_reserve_gwei":18446744073709551616}`, `{"bond_reserve_gwei":0}`, `{"mode":"other"}`, `{"share_bps":10001}`, `{"base_bid_gwei":-1}`, `{"fixed":{"funded":1}}`} {
		if json.Unmarshal([]byte(raw), &cfg) == nil {
			t.Fatal(raw)
		}
	}
}

func TestBidReservePricing(t *testing.T) {
	for _, tc := range []struct{ balance, reserve, maximum, local, want uint64 }{
		{100, 0, 200, 0, 100}, {100, 30, 200, 0, 70}, {100, 30, 60, 50, 50}, {100, 30, 60, 0, 60},
		{100, 100, 200, 0, 0}, {100, 101, 200, 0, 0}, {0, 30, 200, 0, 0}, {math.MaxUint64, math.MaxUint64 - 1, 200, 0, 1},
	} {
		parent := &state.BidState{Members: map[uint64]state.Member{0: {Permission: true, ActiveGwei: 1000, BidBalanceGwei: tc.balance}}, MinBond: 1000, MaxBid: tc.maximum, FixedReward: 200}
		parent.Custody.RewardPoolGwei = 200
		for _, mode := range []string{"fixed", "adaptive"} {
			p := PoolBidPrices{Mode: mode, Fixed: FixedBidPrices{EmptyGwei: 200}, BaseBidGwei: 200, BidReserveGwei: tc.reserve, MaxBidGwei: tc.local}
			got, err := p.quote(t.Context(), parent, 0, nil, nil, nil)
			if err != nil || got != tc.want {
				t.Fatalf("%s %+v: got %d, %v", mode, tc, got, err)
			}
		}
	}
}
