package node

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/metisl2/metis/consensus"
	sample "github.com/metisl2/metis/internal/testcandidate"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/txpool"
)

// The transport owns its callback arguments and reuses each frame after ACK.
type candidateTransport struct {
	f    *requestHistory
	q    protocol.Quote
	mode string
}

func (d candidateTransport) PrepareRecovery(context.Context) error { return nil }

func (d candidateTransport) submit(ctx context.Context, open protocol.Open, sig protocol.NativeSignature) (protocol.SignedBid, error) {
	r := protocol.AuctionRecord{Open: open, OpenSignature: sig}
	err := d.f.n.auction().SignBid(ctx, &d.f.clock, d.f.seq, &r, 0, d.q)
	clear(sig)
	return r.Winner, err
}

func (d candidateTransport) Bid(ctx context.Context, open protocol.Open, sig protocol.NativeSignature, receive consensus.BidReceiver) error {
	bid, err := d.submit(ctx, open, sig)
	if err != nil {
		return err
	}
	err = receive("winner", func(complete func() uint64) (protocol.SignedBid, error) { complete(); return bid, nil })
	clear(bid.Signature)
	return err
}

func (d candidateTransport) Reveal(_ context.Context, delivery consensus.DirectDelivery) (*protocol.CircuitWindow, error) {
	r := delivery.Record
	// Only a recovery notice has a lead time before its window. Interrupt
	// the first circuit so the same signed selection enters that path.
	if d.mode == "direct-early" && r.Recovery.Notice == nil {
		d.f.clock = testClock(delivery.Deadline + 1)
		return nil, context.Canceled
	}
	raw, err := d.f.n.SelectedInput(d.f.seq, r, delivery.Plan, 0)
	if err != nil {
		return nil, err
	}
	clear(r.OpenSignature)
	clear(r.SelectionSignature)
	clear(r.Winner.Signature)
	clear(delivery.Plan)
	r.Winner.Descriptor = protocol.ObjectDescriptor{}
	switch d.mode {
	case "direct-early":
		d.f.clock = testClock(r.Recovery.Notice.Notice.NoticeTime)
		clear(r.Recovery.Notice.OriginalHeightValidatorSignature)
	case "direct-late":
		d.f.clock = testClock(delivery.Deadline + 1)
	default:
		d.f.clock = testClock(delivery.Deadline)
	}
	frame := bytes.Clone(raw)
	send := func() error {
		copy(frame, raw)
		err := delivery.Receive(func() ([]byte, error) { return frame, nil })
		clear(frame)
		return err
	}
	err = send()
	if err == nil && d.mode == "direct-ack" {
		err = send()
	}
	return nil, err
}

func TestCandidateTransport(t *testing.T) {
	for _, id := range []string{"direct-full", "direct-ack", "direct-late", "direct-early", "submit"} {
		t.Run(id, func(t *testing.T) {
			f := newRequestNodes(t, testgenesis.Approved(t))
			f.clock++
			d := candidateTransport{f: f, q: workload(t, f.n), mode: id}
			offer := consensus.Offer{Direct: d}
			if id == "submit" {
				offer = consensus.Offer{Submit: d.submit, Signer: f.seq}
			}
			announcements := 0
			publish := func(a protocol.PublicAuction) {
				announcements++
				clear(a.OpenSignature)
				clear(a.SelectionSignature)
				clear(a.Plan)
				if a.Winner != nil {
					clear(a.Winner.Signature)
				}
				if a.Recovery.Notice != nil {
					clear(a.Recovery.Notice.OriginalHeightValidatorSignature)
					a.Recovery.Notice.Notice.RecoveryRound++
				}
			}
			p := Production{Offers: []consensus.Offer{offer}, OnPublicAuction: publish}
			ctx := t.Context()
			if id == "direct-early" {
				if wire, err := f.n.ProduceBlock(ctx, &f.clock, f.val, p); !errors.Is(err, context.Canceled) || len(wire) != 0 {
					t.Fatal("uninterrupted first window", err)
				}
			}
			sample.Begin(id)
			wire, err := f.n.ProduceBlock(ctx, &f.clock, f.val, p)
			sample.End()
			if id == "direct-late" {
				sample.RejectionText(t, id, err, "delivery outside frozen window")
				if len(wire) != 0 {
					t.Fatal("late delivery", err)
				}
				at, raw, err := f.val.PreparedDelivery(1)
				sample.Check(t, err)
				_, judged, err := f.val.ReceivedDelivery(1, 0)
				sample.Check(t, err)
				if at != f.clock.Now() || len(raw) == 0 || judged != nil {
					t.Fatal("late receipt promoted or lost")
				}
				sample.Save(t, id, []any{at, raw, judged})
				sample.Begin("direct-promote")
				wire, err = f.n.ProduceBlock(ctx, &f.clock, f.val, Production{OnPublicAuction: publish})
				sample.End()
				sample.Check(t, err)
				id = "direct-promote"
			} else {
				sample.Check(t, err)
			}
			r, err := protocol.DecodeRecord(wire)
			sample.Check(t, err)
			if id == "direct-early" {
				received, prepared, err := f.val.PreparedDelivery(1)
				sample.Check(t, err)
				at, judged, err := f.val.ReceivedDelivery(1, 1)
				sample.Check(t, err)
				if received+protocol.NoticeLeadSeconds != at || at != r.Decision.DecisionWindowStart || len(prepared) == 0 || !bytes.Equal(judged, prepared) {
					t.Fatal("early frame or judgment lost", received, at)
				}
			}
			want, err := protocol.MarshalSSZ(&d.q.CandidateInput)
			sample.Check(t, err)
			recovered := id == "direct-early" || id == "direct-promote"
			if !bytes.Equal(r.OriginalInput, want) || announcements < 2 || recovered && announcements < 3 {
				t.Fatal("changed candidate or missed announcement", announcements)
			}
			sample.Check(t, f.replica.Import(ctx, wire))
			sample.Save(t, id, []any{wire, f.replica.Head(), announcements})
		})
	}
}

func TestPoolSelectionOwnership(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	p, err := txpool.New(f.n.InstalledView, new(uint64(0)))
	sample.Check(t, err)
	defer func() { sample.Check(t, p.Close()) }()
	q := workload(t, f.n)
	for _, raw := range q.Transactions {
		_, err := p.Submit(raw)
		sample.Check(t, err)
	}
	o, sig, err := f.n.auction().SignOpen(t.Context(), &f.clock, f.val, 1)
	sample.Check(t, err)
	_, header, err := f.n.round().CandidateHeaders(o, 0)
	sample.Check(t, err)
	selectAll := func() [][]byte {
		selected, err := p.Select(o.Parent, header, o.MaxCandidateBytes)
		sample.Check(t, err)
		if !slices.EqualFunc(selected, q.Transactions, bytes.Equal) {
			t.Fatal("selection differs")
		}
		return selected
	}
	first := selectAll()
	second := selectAll()
	for _, raw := range first {
		clear(raw)
	}
	clear(first)
	if !slices.EqualFunc(second, selectAll(), bytes.Equal) {
		t.Fatal("shared envelopes")
	}
	prices := consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{EmptyGwei: 1, FundedGwei: 1}}
	sample.Begin("pool")
	bid, err := f.n.BuildPoolBid(t.Context(), &f.clock, f.seq, p, o, sig, 0, prices)
	sample.End()
	sample.Check(t, err)
	raw, err := protocol.MarshalSSZ(&q.CandidateInput)
	sample.Check(t, err)
	if bid.Descriptor != protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, raw) {
		t.Fatal("pool bid changed")
	}
	sample.Save(t, "pool", bid)
}
