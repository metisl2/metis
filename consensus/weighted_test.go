package consensus

import (
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

func TestWeightedBidArithmetic(t *testing.T) {
	ids := []uint64{0, 2, 17, 64}
	var bids []protocol.SignedBid
	p := &state.BidState{MinBond: 1000, Members: map[uint64]state.Member{}}
	for j, i := range ids {
		p.Members[i] = state.Member{ActiveGwei: []uint64{1000, 3000, 5000, 10000}[j]}
		bids = append(bids, protocol.SignedBid{Bid: protocol.Bid{SequencerIndex: i, Amount: []uint64{100, 98, 95, 90}[j]}})
	}
	for _, tc := range []struct {
		cap, boost, winner uint64
		scores             []uint64
	}{
		{10000, 2000, 64, []uint64{9000000000, 9212000000, 9310000000, 9720000000}},
		{20000, 2000, 2, []uint64{19000000000, 19012000000, 18810000000, 18720000000}},
		{10000, 0, 0, []uint64{9000000000, 8820000000, 8550000000, 8100000000}},
	} {
		p.MaxBondGwei, p.MaxBondBoostBPS = tc.cap, tc.boost
		for j, b := range bids {
			score := weightedScore(p, b.Bid)
			if !score.IsUint64() || score.Uint64() != tc.scores[j] {
				t.Fatal(tc, j, score)
			}
		}
		got := freezeBids(t.Context(), protocol.Open{}, p, bids, func(protocol.SignedBid) bool { return true })
		if !got.found || got.winner.Bid.SequencerIndex != tc.winner || got.comparisons != 3 || got.scoreCount != 1 {
			t.Fatal(tc, got)
		}
	}
	p.MaxBondGwei, p.MaxBondBoostBPS = 10000, 2000
	bids[0].Bid.Amount = 108
	got := freezeBids(t.Context(), protocol.Open{}, p, bids, func(protocol.SignedBid) bool { return true })
	if !got.found || got.winner.Bid.SequencerIndex != 0 || got.scoreCount != 2 || got.amountCount != 1 {
		t.Fatal(got)
	}
	p.MaxBondGwei, p.MinBond = math.MaxUint64, 1
	p.Members[64] = state.Member{ActiveGwei: math.MaxUint64}
	max := new(big.Int).SetUint64(math.MaxUint64)
	want := new(big.Int).Mul(new(big.Int).Sub(max, big.NewInt(1)), max)
	want.Mul(want, big.NewInt(12000))
	score := weightedScore(p, protocol.Bid{Amount: math.MaxUint64, SequencerIndex: 64})
	if score.ToBig().Cmp(want) != 0 {
		t.Fatal(score, want)
	}
}

func TestWeightedSelectionReplay(t *testing.T) {
	vectors, err := jsonfile.Read[[]struct {
		Name                                                  string
		ParentBlockID                                         common.Hash
		Height, MinBond, MaxBid, MaxBondGwei, MaxBondBoostBPS uint64
		Bids                                                  []struct {
			Index, Active, BidBalance, Amount uint64
			Valid                             bool
			Score                             string
			TieHash                           common.Hash
		}
		Found                                bool
		Winner, Paid                         uint64
		Comparisons, ScoreCount, AmountCount int
	}]("../spec/testvectors/weighted-bids.json")
	if err != nil || len(vectors) == 0 {
		t.Fatal(err)
	}
	for _, v := range vectors {
		t.Run(v.Name, func(t *testing.T) {
			p := &state.BidState{MinBond: v.MinBond, MaxBid: v.MaxBid, MaxBondGwei: v.MaxBondGwei, MaxBondBoostBPS: v.MaxBondBoostBPS, Members: map[uint64]state.Member{}}
			var o protocol.Open
			o.Height, o.Parent.BlockID = v.Height, v.ParentBlockID
			var entries []protocol.SignedBid
			for _, b := range v.Bids {
				p.Members[b.Index] = state.Member{Permission: true, ActiveGwei: b.Active, BidBalanceGwei: b.BidBalance}
				bid := protocol.Bid{SequencerIndex: b.Index, Amount: b.Amount}
				score := weightedScore(p, bid)
				if (p.ValidateBid(b.Index, b.Amount) == nil) != b.Valid || b.Valid && score.Dec() != b.Score || tieScore(v.ParentBlockID, v.Height, b.Index) != b.TieHash {
					t.Fatal(b, score.Dec())
				}
				entries = append(entries, protocol.SignedBid{Bid: bid})
			}
			got := freezeBids(t.Context(), o, p, entries, func(b protocol.SignedBid) bool { return p.ValidateBid(b.Bid.SequencerIndex, b.Bid.Amount) == nil })
			if got.found != v.Found || got.winner.Bid.SequencerIndex != v.Winner || got.winner.Bid.Amount != v.Paid || got.comparisons != v.Comparisons || got.scoreCount != v.ScoreCount || got.amountCount != v.AmountCount {
				t.Fatal(got)
			}
		})
	}
}
