package consensus

import (
	"bytes"
	"errors"
	"testing"

	sample "github.com/metisl2/metis/internal/testcandidate"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

func TestCandidateEvaluationOrder(t *testing.T) {
	img := testgenesis.Approved(t)
	parent, err := img.BidState()
	sample.Check(t, err)
	n := Round{Native: &parent, Image: img}
	count := int(parent.Execution.MaxTransactions) + 1
	c := protocol.CandidateInput{Transactions: make([][]byte, count), KeyReveals: []protocol.KeyRevealCommitment{{}}}
	c.Transactions[0] = []byte{0xff}
	encode := func() []byte { raw, e := protocol.MarshalSSZ(&c); sample.Check(t, e); return raw }
	raw := encode()
	broken := bytes.Clone(raw)
	clear(broken[8+4*(count-1) : 8+4*count])
	c.Transactions = c.Transactions[:count-1]
	within := encode()
	for _, tc := range []struct {
		id        string
		raw       []byte
		predicate uint8
	}{{"layout", broken, 1}, {"count", raw, 4}, {"reveal", within, 3}} {
		t.Run(tc.id, func(t *testing.T) {
			r := protocol.Record{OriginalInput: tc.raw}
			r.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, tc.raw)
			production := protocol.AuctionBuild{Winner: protocol.ReplayBid{Descriptor: r.Winner.Descriptor}}
			check := func(_ *state.RequestContext, keys []protocol.KeyRevealCommitment, _ *protocol.KeyRevealFaultLocator) error {
				if tc.predicate != 3 || len(keys) != 1 {
					t.Fatal("unexpected reveal evaluation")
				}
				return &state.KeyRevealFault{Locator: protocol.KeyRevealFaultLocator{Stage: protocol.KeyRevealFaultSequence}}
			}
			c, e := r.SnapshotCandidate()
			sample.Check(t, e)
			_, p, fault, e := n.checkCandidate(t.Context(), production, c, check)
			if e != nil || p != tc.predicate || (fault != nil) != (p == 3) {
				t.Fatal(p, fault, e)
			}
			r.Winner.Descriptor.OriginalByteLength++
			if _, p, e := n.CheckCandidate(t.Context(), &r); e == nil || p != 0 {
				t.Fatal("unattributable input", p, e)
			}
		})
	}
	if _, p, e := n.inspectCandidate(protocol.Candidate{}); p != 0 || !errors.Is(e, protocol.ErrMissingCandidate) {
		t.Fatal("missing delivery", p, e)
	}
}
