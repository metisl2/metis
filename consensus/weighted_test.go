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
	p := &state.BidState{
		MinBond: 1, MaxBondGwei: math.MaxUint64, MaxBondBoostBPS: 2000,
		Members: map[uint64]state.Member{64: {ActiveGwei: math.MaxUint64}},
	}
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
