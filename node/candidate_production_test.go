package node

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/metisl2/metis/consensus"
	sample "github.com/metisl2/metis/internal/testcandidate"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
)

var productionCases = []string{"delivery", "direct", "prepared", "fields", "bid", "raise", "expired", "resume", "cold-resume", "wal-resume", "wal-cold-resume", "wal-only", "unsigned", "reserved"}
var draftCases = []string{"trim", "retry", "fallback"}

func candidateProduction(t testing.TB, id string) {
	img := testgenesis.Approved(t)
	if id == "fallback" {
		img, _ = auctionGenesis(t, 0)
	}
	n := installed(t, t.TempDir(), img)
	dir := t.TempDir()
	v, s := validatorSigner(t, dir, 1), sequencerSigner(t, t.TempDir(), 2)
	defer func() { sample.Check(t, errors.Join(v.Close(), s.Close(), n.Close())) }()
	ctx := t.Context()
	clock := testClock(n.Head().Time + 1)
	input := workload(t, n)
	var wire []byte
	var err error
	switch id {
	case "bid", "raise", "expired", "trim", "retry":
		o, sig, e := n.auction().SignOpen(ctx, &clock, v, 1)
		sample.Check(t, e)
		prices := consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{EmptyGwei: 1, FundedGwei: 1}}
		pool := fixedSelection{transactions: input.Transactions}
		if id == "trim" || id == "retry" {
			valid := input.Transactions
			pool.transactions = [][]byte{valid[0], transferEnvelope(t, n, 9, 0), valid[1], transferEnvelope(t, n, 9, 1), valid[2], valid[3]}
			if id == "retry" {
				pool.transactions = append(pool.transactions, transferEnvelope(t, n, 10, 0), transferEnvelope(t, n, 10, 1))
			}
		}
		build := func() (protocol.SignedBid, error) { return n.BuildPoolBid(ctx, &clock, s, pool, o, sig, 0, prices) }
		var bid, prior protocol.SignedBid
		if id != "trim" && id != "retry" {
			prior, err = build()
			sample.Check(t, err)
		}
		if id == "expired" {
			s.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == protocol.BidSigning && stage == "intent" {
					clock = testClock(o.BidDeadline + 1)
				}
			}
		}
		err = measureCandidate(t, id, func() error {
			var e error
			switch id {
			case "bid":
				bid, e = n.BuildPoolBid(ctx, &clock, s, nil, o, sig, 0, prices)
			case "trim", "retry":
				bid, e = build()
			default:
				bid, e = n.RaisePoolBid(ctx, &clock, s, protocol.SignedOpen{Open: o, Signature: sig}, prior, 2, prices)
			}
			return e
		})
		amount := uint64(1)
		if id == "raise" || id == "expired" {
			amount = 2
		}
		if id == "expired" {
			sample.RejectionText(t, id, err, protocol.BidSigning.String()+" signing deadline passed")
			if len(bid.Signature) != 0 {
				t.Fatal("signed after deadline")
			}
		} else {
			sample.Check(t, err)
			expected, e := protocol.MarshalSSZ(&input.CandidateInput)
			sample.Check(t, e)
			if bid.Descriptor != protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, expected) || bid.Bid.Amount != amount || id == "bid" && !reflect.DeepEqual(bid, prior) || id == "raise" && bid.Bid.ExecutionHash == prior.Bid.ExecutionHash {
				t.Fatal("incorrect retained bid")
			}
			input.BidGwei = amount
			ref, e := n.round().PreExecuteNormal(ctx, &o, 0, &input)
			sample.Check(t, e)
			if ref.Execution.Rewards.BidGwei != amount || ref.Execution.Block.Hash() != bid.Bid.ExecutionHash {
				t.Fatal("wrong payment or execution hash")
			}
		}
		header, material, e := s.Intent(1, protocol.BidSigning, 1, amount)
		sample.Check(t, e)
		if len(header) == 0 || len(material) == 0 {
			t.Fatal("missing reserved bid")
		}
		sample.Save(t, id, []any{bid, header, material, n.Halted(), err != nil})
		return
	case "delivery", "fields", "direct", "prepared", "fallback":
		offer := consensus.Offer{Signer: s, Input: input}
		if id == "fields" || id == "prepared" {
			raw, e := protocol.MarshalSSZ(&input.CandidateInput)
			sample.Check(t, e)
			offer.Deliver = func(_ context.Context, sel protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
				if id == "prepared" {
					clock = testClock(sel.Selection.RevealDeadline + 1)
				}
				return consensus.Delivery{OriginalInput: raw}, nil
			}
		}
		if id == "direct" {
			offer = consensus.Offer{Direct: &interruptDirect{n: n, s: s, clock: &clock}}
		}
		p := Production{Offers: []consensus.Offer{offer}}
		if id == "prepared" {
			if _, e := n.ProduceBlock(ctx, &clock, v, p); e == nil || e.Error() != "delivery outside frozen window" {
				t.Fatal("setup", e)
			}
			p = Production{}
		}
		if id == "fallback" {
			var txs [][]byte
			for k := byte(10); k < 17; k++ {
				txs = append(txs, transferEnvelope(t, n, k, 0))
			}
			p = Production{Pool: fixedSelection{transactions: append(txs, input.Transactions[0])}}
		}
		err = measureCandidate(t, id, func() error {
			var e error
			wire, e = n.ProduceBlock(ctx, &clock, v, p)
			return e
		})
	default:
		var expected []byte
		switch id {
		case "wal-only", "unsigned":
			expected = candidateBundle(t).Record
		case "reserved":
			child, cancel := context.WithCancel(ctx)
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == protocol.ResultSigning && stage == "intent" {
					cancel()
				}
			}
			_, e := n.Produce(child, &clock, v, s, input)
			cancel()
			if !errors.Is(e, context.Canceled) {
				t.Fatal("missing interrupted reservation", e)
			}
			v.OnSigningStage = nil
			expected = candidateBundle(t).Record
			if out, e := n.ResumeSignedResult(ctx, v); e != nil || out != nil {
				t.Fatal("unsigned resume", e)
			}
		default:
			expected, err = n.Produce(ctx, &clock, v, s, input)
			sample.Check(t, err)
		}
		if strings.HasPrefix(id, "wal-") || id == "unsigned" {
			r, e := protocol.DecodeRecord(expected)
			sample.Check(t, e)
			result, e := n.round().Verify(ctx, r)
			sample.Check(t, e)
			sample.Check(t, n.prepareRecord(expected, r.Open.PublicationPlan, result.Head.ExecutionRoot))
		}
		if strings.Contains(id, "cold") {
			sample.Check(t, v.Close())
			v = validatorSigner(t, dir, 1)
		}
		err = measureCandidate(t, id, func() error {
			var e error
			if id == "reserved" || id == "wal-only" {
				wire, e = n.ProduceBlock(ctx, &clock, v, Production{BeforeOpen: func() error { t.Fatal("reopened auction"); return nil }})
			} else {
				wire, e = n.ResumeSignedResult(ctx, v)
			}
			return e
		})
		sample.Check(t, err)
		if id == "unsigned" {
			if wire != nil {
				t.Fatal("unsigned result returned")
			}
			sample.Save(t, id, n.Head())
			return
		}
		if !bytes.Equal(wire, expected) {
			t.Fatal("recovery changed bytes")
		}
	}
	sample.Check(t, err)
	r, e := protocol.DecodeRecord(wire)
	sample.Check(t, e)
	if id == "fallback" && !bytes.Equal(r.OriginalInput, []byte{8, 0, 0, 0, 8, 0, 0, 0}) {
		t.Fatal("unexpected ordinary transactions")
	}
	verified, e := n.round().Verify(ctx, r)
	sample.Check(t, e)
	header, frozen, e := v.Intent(1, protocol.ResultSigning)
	sample.Check(t, e)
	x := verified.Execution.Block()
	sample.Save(t, id, []any{wire, verified.Head, x.Outbox, x.Header.GasUsed, x.Header.ReceiptHash, x.ExecutionRequests, header, frozen, n.Halted()})
}
func TestCandidateDeliveryReuse(t *testing.T) {
	for _, id := range productionCases[:4] {
		t.Run(id, func(t *testing.T) { candidateProduction(t, id) })
	}
}
func TestCandidateRecoveryPaths(t *testing.T) {
	for _, id := range productionCases[4:7] {
		t.Run(id, func(t *testing.T) { candidateProduction(t, id) })
	}
}
func TestProductionResultReuse(t *testing.T) {
	for _, id := range productionCases[7:] {
		t.Run(id, func(t *testing.T) { candidateProduction(t, id) })
	}
}
func TestCandidateDraftTrace(t *testing.T) {
	for _, id := range draftCases {
		t.Run(id, func(t *testing.T) { candidateProduction(t, id) })
	}
}
func BenchmarkCandidateRecovery(b *testing.B) {
	candidateBenchmarks(b, productionCases, candidateProduction)
}
func BenchmarkCandidateDraft(b *testing.B) { candidateBenchmarks(b, draftCases, candidateProduction) }
