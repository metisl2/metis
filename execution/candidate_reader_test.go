package execution_test

import (
	"errors"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/execution"
	sample "github.com/metisl2/metis/internal/testcandidate"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	cl "github.com/metisl2/metis/state"
)

type trackedReader struct {
	protocol.CandidateView
	calls []int
	fail  error
	empty bool
	count int
}

func (r *trackedReader) TransactionCount() (int, error) {
	if r.count != 0 {
		return r.count, nil
	}
	return r.CandidateView.TransactionCount()
}
func (r *trackedReader) DecodeTransaction(i int) (*types.Transaction, error) {
	r.calls = append(r.calls, i)
	if r.fail != nil || r.empty {
		return nil, r.fail
	}
	return r.CandidateView.DecodeTransaction(i)
}

func transactionView(t *testing.T, txs [][]byte) protocol.CandidateView {
	t.Helper()
	raw, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: txs})
	sample.Check(t, err)
	input, err := protocol.TakeCandidate(raw)
	sample.Check(t, err)
	view, err := input.View()
	sample.Check(t, err)
	return view
}

func TestCandidateDecodeTrace(t *testing.T)        { checkReader(t, false) }
func TestAdmissionWitnessDecodeTrace(t *testing.T) { checkReader(t, true) }

func checkReader(t *testing.T, collect bool) {
	img := testgenesis.Approved(t)
	bc := candidateChain(t, img)
	parent := bc.CurrentHeader()
	db, err := bc.StateAt(parent.Root, parent.Number, parent.Time)
	sample.Check(t, err)
	native, err := img.BidState()
	sample.Check(t, err)
	to := common.Address{1}
	h, err := execution.NormalHeader(bc.Config(), parent, 7, img.Commitments.GenesisBlockID, parent.Time+1, to, native.Execution)
	sample.Check(t, err)
	frozen := img.FrozenExecution()
	frozen.Consume = func(cl.BidPayment, []protocol.HubRequest) (cl.EndBlockResolution, error) {
		return cl.EndBlockResolution{Rewards: cl.Rewards{Coinbase: to}}, nil
	}
	source := execution.ReplayFrom(func(common.Hash) (*state.StateDB, error) { return db, nil })
	if collect {
		source = execution.CollectFrom(db.Database(), nil)
	}
	run := func(reader execution.TransactionReader) error {
		_, e := execution.ExecuteInput(t.Context(), bc, parent, source, h, reader, frozen)
		return e
	}
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	sample.Check(t, err)
	encode := func(n uint64) []byte {
		tx, e := types.SignNewTx(key, types.LatestSigner(bc.Config()), &types.DynamicFeeTx{ChainID: bc.Config().ChainID, Nonce: n, Gas: 50000, GasFeeCap: big.NewInt(2000000000), GasTipCap: big.NewInt(1), To: &to})
		sample.Check(t, e)
		raw, e := tx.MarshalBinary()
		sample.Check(t, e)
		return raw
	}
	good := encode(0)
	blob, err := types.NewTx(&types.BlobTx{To: to, BlobHashes: []common.Hash{{1}}}).MarshalBinary()
	sample.Check(t, err)
	for _, tc := range []struct {
		name  string
		raw   []byte
		retry bool
	}{{"empty", nil, true}, {"unknown", []byte{0x7f}, true}, {"nonce", encode(2), false}, {"blob", blob, false}} {
		t.Run(tc.name, func(t *testing.T) {
			r := &trackedReader{CandidateView: transactionView(t, [][]byte{good, tc.raw, good})}
			err := run(r)
			fault, ok := errors.AsType[*execution.AdmissionFailure](err)
			if !ok || fault.Index != 1 || collect != (fault.Witness != nil) {
				t.Fatal(err)
			}
			expected := []int{0, 1}
			if collect && tc.retry {
				expected = append(expected, 1)
			}
			if !slices.Equal(expected, r.calls) {
				t.Fatal(r.calls)
			}
		})
	}
	failure := errors.New("reader unavailable")
	for _, r := range []*trackedReader{{count: -1}, {count: protocol.MaxCandidateTransactions + 1}, {count: 1, empty: true}, {count: 1, fail: failure}, {}} {
		e := run(r)
		if _, fault := errors.AsType[*execution.TransactionError](e); e == nil || fault || r.fail != nil && !errors.Is(e, failure) {
			t.Fatal("misattributed error", e)
		}
	}
	if e := run(nil); e == nil {
		t.Fatal("missing reader")
	}
	if _, e := execution.ExecuteNormal(t.Context(), bc, parent, source, h, types.Transactions{nil}, frozen); e == nil {
		t.Fatal("empty decoded slot")
	}
}
