package state

import (
	"math"
	"slices"
	"testing"

	"github.com/metisl2/metis/protocol"
)

func TestEndBlockRewards(t *testing.T) {
	for _, tc := range []struct{ pool, bid, pay uint64 }{{0, 0, 0}, {9, 0, 0}, {10, 90, 10}, {11, 100, 10}} {
		p := BidState{HasSequencerIndex: true, Tree: *New(protocol.NetworkInstanceID{}), MinBond: 1000, MaxBondGwei: 10000, MaxBid: 200, FixedReward: 10, Validator: Address{2}, Members: map[uint64]Member{0: {Permission: true, Beneficiary: Address{1}, ActiveGwei: 1000, BidBalanceGwei: 200}}, Custody: Custody{BondGwei: 1000, BidBalanceGwei: 200, RewardPoolGwei: tc.pool}, Registered: []uint64{0}}
		if err := p.storePendingKeySequences(PendingKeySequences{}, 0); err != nil {
			t.Fatal(err)
		}
		s, w, err := p.BeginNormal(&protocol.Bid{SequencerIndex: 0, Amount: 0}, 1)
		if err != nil || len(w) != 0 {
			t.Fatal(err, w)
		}
		out, err := s.EndNormal(RequestContext{Parent: &p, Height: 1, ExecutionHeight: 1}, &protocol.Bid{SequencerIndex: 0, Amount: tc.bid}, nil)
		if err != nil || out.Rewards.BidGwei != tc.bid || out.Rewards.PaidFixedRewardGwei != tc.pay || out.Rewards.Coinbase[0] != 1 || out.Rewards.ValidatorBeneficiary[0] != 2 || s.Custody.BondGwei != 1000 || s.Members[0].ActiveGwei != 1000 || s.Custody.BidBalanceGwei != 200-tc.bid || s.Members[0].BidBalanceGwei != 200-tc.bid || s.Custody.RewardPoolGwei != tc.pool-tc.pay || p.Members[0].BidBalanceGwei != 200 {
			t.Fatal(tc, out, err)
		}
	}
}

func TestPrincipalPaymentKind(t *testing.T) {
	for _, k := range []uint8{protocol.WithdrawPrincipal, protocol.WithdrawBidBalance, 3, 4, protocol.TopUpBid} {
		s := newKeyRequestState(t)
		s.ConsumedSequence, s.Ledger.HeapSize = 1, 1
		r := RequestRecord{Sequence: 1, Kind: k, Entity: 1, Amount: 1, MatureAt: 2, Status: Reserved}
		if err := storeItem(&s.Tree, RequestRecordNamespace, 1, &r); err != nil {
			t.Fatal(err)
		}
		if err := storeItem(&s.Tree, HeapNodeNamespace, 0, &maturityNode{2, 1}); err != nil {
			t.Fatal(err)
		}
		err := s.matureParent(2, 1)
		if k == 2 || k == 17 {
			if err != nil || s.Ledger.Meta.Tail != 1 {
				t.Fatal(k, err)
			}
		} else if err == nil || err.Error() != "invalid principal payment kind" || s.Ledger.Meta.Tail != 0 {
			t.Fatal(k, err)
		}
	}
}

func TestPoolFundingAtEndBlock(t *testing.T) {
	for _, tc := range []struct {
		pool, first, second, paid, final uint64
		invalid                          bool
	}{
		{9, 1, 0, 0, 10, false},
		{10, 1, 0, 10, 1, false},
		{math.MaxUint64, 10, 0, 10, math.MaxUint64, false},
		{math.MaxUint64, 11, 0, 0, 0, true},
		{math.MaxUint64, 6, 5, 0, 0, true},
	} {
		p := newKeyRequestState(t)
		m := p.Members[1]
		m.ActiveGwei = 1
		p.Members[1] = m
		p.FixedReward, p.Custody.BondGwei, p.Custody.RewardPoolGwei = 10, 1, tc.pool
		if err := p.RestoreCommitments(); err != nil {
			t.Fatal(err)
		}
		root := p.Tree.Root()
		s, _, err := p.BeginNormal(&protocol.Bid{SequencerIndex: 1, Amount: 0}, 1)
		if err != nil {
			t.Fatal(err)
		}
		fund := protocol.HubRequest{Instance: keyRequestNetwork, Sequence: 1, Kind: protocol.FundRewards, EnqueuedHeight: 1, Applicant: protocol.TreasuryAddress(), GweiAmount: tc.first}
		prefix := []protocol.HubRequest{fund}
		if tc.second > 0 {
			fund.Sequence, fund.GweiAmount = 2, tc.second
			prefix = append(prefix, fund)
		}
		out, err := s.EndNormal(keyRequestContext(&p), &protocol.Bid{SequencerIndex: 1, Amount: 0}, prefix)
		if p.Tree.Root() != root || p.ConsumedSequence != 0 || p.Custody.RewardPoolGwei != tc.pool {
			t.Fatal("candidate changed parent")
		}
		if tc.invalid {
			if err == nil || err.Error() != "invalid reward pool funding or overflow" {
				t.Fatal(tc, err)
			}
			continue
		}
		if err != nil || out.Rewards.PaidFixedRewardGwei != tc.paid || s.Custody.RewardPoolGwei != tc.final || len(out.Deposits) != 1 || !out.Deposits[0].Accepted {
			t.Fatal(tc, out, err)
		}
	}
}

// The acceptance examples fix both per-member amounts and aggregate custody.
// Start each mixed case from the same authenticated FIFO and pending penalty.
func TestSettlementExamples(t *testing.T) {
	p := newKeyRequestState(t)
	p.MinBond, p.MaxBondGwei, p.FixedReward, p.SlashBPS = 100, 1000, 10, 2
	p.Validator = Address{4}
	p.Registered = []uint64{0, 1}
	winner, other := p.Members[1], p.Members[1]
	winner.Key.KeyID[0] = 3
	winner.ActiveGwei, winner.BidBalanceGwei = 500, 20
	other.ActiveGwei, other.PendingGwei = 500, 7
	p.Members[0], p.Members[1] = winner, other
	p.Custody = Custody{BondGwei: 1000, BidBalanceGwei: 20, RewardPoolGwei: 25, PendingPenaltyGwei: 2, UnpaidPrincipalGwei: 7}
	p.ConsumedSequence = 1
	record := RequestRecord{Sequence: 1, Entity: 1, Kind: protocol.WithdrawPrincipal, Status: Reserved, Recipient: Address(requestOwner), Amount: 7}
	must(t, p.appendPayment(&record, 1))
	must(t, storeItem(&p.Tree, RequestRecordNamespace, 1, &record))
	must(t, p.RestoreCommitments())
	root := p.Tree.Root()
	run := func(parent BidState, h, bid uint64, requests ...protocol.HubRequest) BidState {
		t.Helper()
		next, w, err := parent.BeginNormal(&protocol.Bid{SequencerIndex: 0, Amount: bid}, h)
		must(t, err)
		if h == 2 && (len(w) != 1 || w[0].Amount != 7 || w[0].Index != 0 || w[0].Validator != 1 || w[0].Address != requestOwner) || h == 3 && len(w) != 0 {
			t.Fatal(h, w)
		}
		for i := range requests {
			r := &requests[i]
			r.Sequence, r.Instance, r.EnqueuedHeight = parent.ConsumedSequence+1+uint64(i), keyRequestNetwork, h
		}
		ctx := keyRequestContext(&parent)
		ctx.Height, ctx.ExecutionHeight = h, h
		out, err := next.EndNormal(ctx, &protocol.Bid{SequencerIndex: 0, Amount: bid}, requests)
		must(t, err)
		if out.Rewards.BidGwei != bid || out.Rewards.PaidFixedRewardGwei != 10 || p.Tree.Root() != root || len(out.Identities) != 0 {
			t.Fatal(out)
		}
		return next
	}
	for _, tc := range []struct{ fund, pool uint64 }{{8, 23}, {10, 25}, {18, 33}} {
		s := run(p, 2, 3,
			protocol.HubRequest{Kind: protocol.TopUp, Applicant: requestOwner, Recipient: requestOwner, GweiAmount: 12},
			protocol.HubRequest{Kind: protocol.FundRewards, Applicant: protocol.TreasuryAddress(), GweiAmount: tc.fund},
			protocol.HubRequest{Kind: protocol.WithdrawPrincipal, Entity: 1, Applicant: requestOwner, Recipient: requestOwner, GweiAmount: 5})
		want := Custody{BondGwei: 1007, BidBalanceGwei: 17, RewardPoolGwei: tc.pool, UnpaidPrincipalGwei: 5}
		if s.Custody != want || s.Members[0].ActiveGwei != 512 || s.Members[1].ActiveGwei != 495 || s.Members[1].PendingGwei != 5 {
			t.Fatal(tc, s.Custody)
		}
	}
	top := protocol.HubRequest{Kind: protocol.TopUpBid, Applicant: requestOwner, Recipient: requestOwner, GweiAmount: 8}
	withdraw := protocol.HubRequest{Kind: protocol.WithdrawBidBalance, Applicant: requestOwner, Recipient: requestOwner, GweiAmount: 25}
	for _, tc := range []struct {
		first, second             protocol.HubRequest
		available, final, pending uint64
		firstStatus               uint8
	}{
		{top, withdraw, 25, 0, 25, Accepted}, {withdraw, top, 17, 25, 0, Rejected},
	} {
		first := run(p, 2, 3, tc.first)
		second := run(first, 3, 0, tc.second)
		if first.Custody != (Custody{BondGwei: 1000, BidBalanceGwei: tc.available, RewardPoolGwei: 15}) ||
			second.Custody != (Custody{BondGwei: 1000, BidBalanceGwei: tc.final, RewardPoolGwei: 5, UnpaidPrincipalGwei: tc.pending}) ||
			second.Members[0].BidBalanceGwei != tc.final || second.Members[0].PendingGwei != tc.pending {
			t.Fatal(tc, first.Custody, second.Custody)
		}
		assertKeyRequestStatus(t, &second, 2, tc.firstStatus)
	}
}

func TestSeparateFundingAndBid(t *testing.T) {
	p := newKeyRequestState(t)
	first, second := p.Members[1], p.Members[1]
	first.Key.KeyID[0] = 3
	first.ActiveGwei, first.BidBalanceGwei, second.ActiveGwei = 101, 2, 100
	p.Registered, p.Members[0], p.Members[1] = []uint64{0, 1}, first, second
	p.MinBond, p.MaxBondGwei, p.FixedReward = 100, 1000, 10
	p.Custody = Custody{BondGwei: 201, BidBalanceGwei: 2, RewardPoolGwei: 10}
	must(t, p.RestoreCommitments())
	root := p.Tree.Root()
	top := protocol.HubRequest{Kind: protocol.TopUp, Applicant: requestOwner, Recipient: requestOwner, GweiAmount: 10}
	fund := protocol.HubRequest{Kind: protocol.FundRewards, Applicant: protocol.TreasuryAddress(), GweiAmount: 10}
	withdraw := protocol.HubRequest{Kind: protocol.WithdrawPrincipal, Applicant: requestOwner, Recipient: requestOwner, GweiAmount: 2}
	for _, tc := range []struct {
		bid, active, pool, pending uint64
		requests                   []protocol.HubRequest
	}{
		{1, 101, 0, 0, nil},
		{1, 111, 0, 0, []protocol.HubRequest{top}},
		{1, 101, 10, 0, []protocol.HubRequest{fund}},
		{1, 111, 10, 0, []protocol.HubRequest{top, fund}},
		{1, 99, 0, 2, []protocol.HubRequest{withdraw}},
		{2, 99, 0, 2, []protocol.HubRequest{withdraw}},
	} {
		for i := range tc.requests {
			r := &tc.requests[i]
			r.Sequence, r.Instance, r.EnqueuedHeight = uint64(i)+1, keyRequestNetwork, 1
		}
		s, _, err := p.BeginNormal(&protocol.Bid{SequencerIndex: 0, Amount: tc.bid}, 1)
		must(t, err)
		ctx := keyRequestContext(&p)
		ctx.ExecutionHeight = 1
		out, err := s.EndNormal(ctx, &protocol.Bid{SequencerIndex: 0, Amount: tc.bid}, tc.requests)
		must(t, err)
		want := Custody{BondGwei: tc.active + 100, RewardPoolGwei: tc.pool, UnpaidPrincipalGwei: tc.pending, BidBalanceGwei: 2 - tc.bid}
		if s.Custody != want || s.Members[0].ActiveGwei != tc.active || s.Members[0].BidBalanceGwei != want.BidBalanceGwei || out.Rewards.PaidFixedRewardGwei != 10 || out.ConsumedSequence != uint64(len(tc.requests)) || p.Tree.Root() != root {
			t.Fatal(tc, s.Custody, out)
		}
		if tc.pending != 0 && (!s.IsRegistered(0) || !slices.Equal(s.ActiveSequencerIndices(0), []uint64{1})) {
			t.Fatal("below-threshold withdrawal", tc)
		}
	}
}
