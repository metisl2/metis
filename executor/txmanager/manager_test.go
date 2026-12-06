package txmanager

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/cockroachdb/pebble/v2"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/params"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/signer"
	"github.com/metisl2/metis/internal/signing"
)

type lostResponse struct {
	Chain
	lose          bool
	finalOverride *types.Header
}

func (l *lostResponse) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if n != nil && n.IsInt64() && n.Int64() == int64(gethrpc.FinalizedBlockNumber) && l.finalOverride != nil {
		return l.finalOverride, nil
	}
	return l.Chain.HeaderByNumber(ctx, n)
}

func (l *lostResponse) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	err := l.Chain.SendTransaction(ctx, tx)
	if err == nil && l.lose {
		l.lose = false
		return errors.New("lost response")
	}
	return err
}

type observedSigner struct {
	backend Backend
	onSign  func()
	calls   int
}

func (s *observedSigner) SignTx(ctx context.Context, tx *types.Transaction, signer types.Signer) (*types.Transaction, error) {
	s.calls++
	if s.onSign != nil {
		s.onSign()
	}
	return s.backend.SignTx(ctx, tx, signer)
}

func TestJournalOnGeth(t *testing.T) {
	ctx := t.Context()
	fixture, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := signing.NewLocalKey(fixture)
	if err != nil {
		t.Fatal(err)
	}
	sender := crypto.PubkeyToAddress(fixture.PublicKey)
	funds := big.NewInt(params.Ether)
	to := common.HexToAddress("0x2000")
	// The second call below targets a contract that always reverts.
	reverter := common.HexToAddress("0x3000")
	node := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: funds}, reverter: {Code: common.FromHex("0x60006000fd")}})
	defer func() { _ = node.Close() }()
	client := node.Client()
	view := func() View {
		h, err := client.HeaderByNumber(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return View{h}
	}
	chainID, err := client.ChainID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	genesis := view()
	d := Domain{Genesis: genesis.Block.Hash(), ChainID: chainID, Sender: sender, AllowReorg: true}
	dir := t.TempDir()
	chain := &lostResponse{Chain: client.(Chain), lose: true}
	worker := &observedSigner{backend: signer.Transaction{Key: key}}
	revoked := false
	policy := func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
		if revoked {
			return nil, errors.New("revoked")
		}
		return nil, nil
	}
	open := func() *Manager {
		m, err := Open(dir, d, chain, worker, policy)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := open()
	defer func() { _ = m.Close() }()
	intent := Intent{Purpose: "execute", Authorization: common.HexToHash("0x01"), Profile: common.HexToHash("0x03"), Messages: []common.Hash{common.HexToHash("0x02")}}
	tx := func(n uint64, recipient common.Address) *types.Transaction {
		return types.NewTx(&types.DynamicFeeTx{ChainID: chainID, Nonce: n, Gas: 50000, GasFeeCap: big.NewInt(3 * params.GWei), GasTipCap: big.NewInt(params.GWei), To: &recipient, Value: big.NewInt(9)})
	}
	first := tx(0, to)
	worker.onSign = func() {
		r, err := m.Record(0)
		if err != nil || len(r.Versions) != 1 || len(r.Versions[0].Unsigned) == 0 || len(r.Versions[0].Raw) != 0 || r.Versions[0].SigningAttempts != 1 || r.Versions[0].Reservation == nil || r.Versions[0].Reservation.MaxExecutionFeeWei.Cmp(new(big.Int).Mul(first.GasFeeCap(), new(big.Int).SetUint64(first.Gas()))) != 0 {
			t.Fatal("missing exact pre-sign reservation", err)
		}
	}
	// Permission can lapse between initial assessment and the signer call.
	checks := 0
	m.authorize = func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
		checks++
		if checks == 2 {
			return nil, errors.New("permission expired")
		}
		return nil, nil
	}
	if _, err = m.Submit(ctx, view(), intent, first, false); err == nil || worker.calls != 0 {
		t.Fatal("revoked draft reached signer", err)
	}
	if _, err = m.Record(0); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("never-issued request reserved nonce", err)
	}
	m.authorize = policy
	hash, err := m.Submit(ctx, view(), intent, first, false)
	if err == nil || hash == (common.Hash{}) {
		t.Fatal("broadcast response loss", hash, err)
	}
	worker.onSign = nil
	r, err := m.Record(0)
	if err != nil || len(r.Versions[0].Raw) == 0 || r.Versions[0].Hash != hash {
		t.Fatal("missing signed version", err)
	}
	original := bytes.Clone(r.Versions[0].Raw)
	if err = m.Close(); err != nil {
		t.Fatal(err)
	}
	m = open()
	other := intent
	other.Messages = []common.Hash{common.HexToHash("0x09")}
	if _, err = m.Submit(ctx, view(), other, first, false); !errors.Is(err, ErrBusy) {
		t.Fatal("conflicting reservation", err)
	}
	revoked = true
	if _, err = m.Submit(ctx, view(), intent, first, false); err == nil {
		t.Fatal("replayed on revoked authorization")
	}
	revoked = false
	// Geth may report already known. Both replies concern identical persisted bytes.
	if retried, _ := m.Submit(ctx, view(), intent, first, false); retried != hash {
		t.Fatal("changed hash after restart")
	}
	r, err = m.Record(0)
	if err != nil || r.Versions[0].Attempts != 2 || worker.calls != 1 || !bytes.Equal(r.Versions[0].Raw, original) {
		t.Fatal("re-signed or lost original version", err)
	}
	// A replacement signature does not revoke an already broadcast version.
	bump := types.NewTx(&types.DynamicFeeTx{ChainID: chainID, Nonce: first.Nonce(), Gas: first.Gas(), GasFeeCap: big.NewInt(4 * params.GWei), GasTipCap: big.NewInt(2 * params.GWei), To: &to, Value: first.Value()})
	worker.onSign = func() { revoked = true }
	if _, err = m.Submit(ctx, view(), intent, bump, true); err == nil {
		t.Fatal("revoked in-flight replacement broadcast")
	}
	worker.onSign = nil
	node.Commit()
	if next, err := m.Reconcile(ctx, view()); err != nil || next != 1 {
		t.Fatal("nonce after inclusion", next, err)
	}
	r, err = m.Record(0)
	balance, be := client.BalanceAt(ctx, sender, view().Block.Number)
	want := new(big.Int).Sub(funds, big.NewInt(9))
	want.Sub(want, r.Included.ExecutionFee)
	if err != nil || be != nil || len(r.Versions) != 2 || r.Versions[1].Attempts != 0 || r.Included.Hash != hash || r.Included.Authorization != intent.Authorization || r.Included.Status != 1 || balance.Cmp(want) != 0 {
		t.Fatal("canonical receipt/gas accounting", err, be)
	}
	revoked = false
	worker.onSign = func() { revoked = true }
	second := tx(1, reverter)
	if _, err = m.Submit(ctx, view(), intent, second, false); err == nil {
		t.Fatal("broadcast after in-flight revocation")
	}
	r, err = m.Record(1)
	if err != nil || len(r.Versions[0].Raw) == 0 || r.Versions[0].Attempts != 0 {
		t.Fatal("lost signature liability", err)
	}
	worker.onSign = nil
	revoked = false
	if _, err = m.Submit(ctx, view(), intent, second, false); err != nil {
		t.Fatal(err)
	}
	node.Commit()
	if next, err := m.Reconcile(ctx, view()); err != nil || next != 2 {
		t.Fatal(next, err)
	}
	r, err = m.Record(1)
	if err != nil || r.Included.Status != 0 || r.Included.ExecutionFee.Sign() <= 0 {
		t.Fatal("reverting tx must consume nonce and gas", err)
	}
	beforeCancel := view()
	third := tx(2, to)
	if _, err = m.Submit(ctx, view(), intent, third, false); err != nil {
		t.Fatal(err)
	}
	r, err = m.Record(2)
	if err != nil {
		t.Fatal(err)
	}
	cap, tip := big.NewInt(6*params.GWei), big.NewInt(3*params.GWei)
	if _, err = m.Cancel(ctx, view(), 2, r.ID, intent.Authorization, cap, tip); err == nil {
		t.Fatal("cancel reused original authority")
	}
	cancelApproval := common.HexToHash("0xc0")
	cancelHash, err := m.Cancel(ctx, view(), 2, r.ID, cancelApproval, cap, tip)
	if err != nil {
		t.Fatal(err)
	}
	node.Commit()
	if next, err := m.Reconcile(ctx, view()); err != nil || next != 3 {
		t.Fatal(next, err)
	}
	r, err = m.Record(2)
	if err != nil || len(r.Versions) != 2 || r.Included.Hash != cancelHash || r.Included.Authorization != cancelApproval || r.Versions[1].Purpose != CancelPurpose || r.Versions[1].Authorization != cancelApproval {
		t.Fatal("cancellation discarded original liability", err)
	}
	var cancelTx types.Transaction
	if err = cancelTx.UnmarshalBinary(r.Versions[1].Raw); err != nil || *cancelTx.To() != sender || cancelTx.Value().Sign() != 0 || len(cancelTx.Data()) != 0 {
		t.Fatal("invalid cancellation spend", err)
	}
	// Reinstall the parent of the cancellation, then mine the original on
	// the other branch. A self-cancel and an execution spend have distinct
	// beneficiaries and funding authorizations despite sharing the nonce.
	if err = node.Fork(beforeCancel.Block.Hash()); err != nil {
		t.Fatal(err)
	}
	node.Rollback()
	if next, err := m.Reconcile(ctx, view()); err != nil || next != 2 {
		t.Fatal("orphan cancellation retained", next, err)
	}
	var originalTx types.Transaction
	if err = originalTx.UnmarshalBinary(r.Versions[0].Raw); err != nil {
		t.Fatal(err)
	}
	if err = client.SendTransaction(ctx, &originalTx); err != nil {
		t.Fatal(err)
	}
	node.Commit()
	if next, err := m.Reconcile(ctx, view()); err != nil || next != 3 {
		t.Fatal("reorg winner missing", next, err)
	}
	r, err = m.Record(2)
	if err != nil || r.Included == nil || r.Included.Hash != originalTx.Hash() || r.Included.Authorization != intent.Authorization || len(r.Versions) != 2 || r.Versions[1].Hash != cancelHash {
		t.Fatal("attributed replacement branch to cancellation", r, err)
	}
	destination, err := client.BalanceAt(ctx, to, view().Block.Number)
	if err != nil || destination.Cmp(big.NewInt(18)) != 0 {
		t.Fatal("original transfer was not paid", destination, err)
	}
	canonicalReceipt, err := client.TransactionReceipt(ctx, originalTx.Hash())
	if err != nil || new(big.Int).Mul(canonicalReceipt.EffectiveGasPrice, new(big.Int).SetUint64(canonicalReceipt.GasUsed)).Cmp(r.Included.ExecutionFee) != 0 {
		t.Fatal("wrong fee after cancellation reorg", err)
	}
	// A lost signing response still reserves the original nonce after revocation.
	// Only the independent cancellation is allowed to request another signature.
	lost := &interruptedSigner{Backend: worker}
	m.backend = lost
	if _, err = m.Submit(ctx, view(), intent, tx(3, to), false); err == nil || lost.hash == (common.Hash{}) {
		t.Fatal("missing interrupted signing request", err)
	}
	unresolved, err := m.Record(3)
	if err != nil {
		t.Fatal(err)
	}
	m.backend = worker
	m.authorize = func(_ context.Context, _ View, i Intent, _ *types.Transaction) (*SpendingApproval, error) {
		if i.Purpose != CancelPurpose || i.Authorization != cancelApproval {
			return nil, errors.New("original authorization revoked")
		}
		return nil, nil
	}
	if _, err = m.Cancel(ctx, view(), 3, unresolved.ID, cancelApproval, cap, tip); err != nil {
		t.Fatal("could not cancel the unresolved signature", err)
	}
	node.Commit()
	if next, err := m.Reconcile(ctx, view()); err != nil || next != 4 {
		t.Fatal("unresolved signature cancellation was not reconciled", next, err)
	}
	unresolved, err = m.Record(3)
	if err != nil || len(unresolved.Versions) != 2 || unresolved.Versions[0].SigningAttempts != 1 || len(unresolved.Versions[0].Raw) != 0 || unresolved.Included.Authorization != cancelApproval {
		t.Fatal("unresolved original or cancellation authority lost", err)
	}
	m.authorize = policy
	external, err := types.SignTx(tx(4, to), types.LatestSignerForChainID(chainID), fixture)
	if err != nil {
		t.Fatal(err)
	}
	if err = client.SendTransaction(ctx, external); err != nil {
		t.Fatal(err)
	}
	node.Commit()
	if _, err = m.Reconcile(ctx, view()); !errors.Is(err, ErrUnknownNonce) {
		t.Fatal("advanced over unknown nonce", err)
	}
	if err = node.Fork(genesis.Block.Hash()); err != nil {
		t.Fatal(err)
	}
	if next, err := m.Reconcile(ctx, view()); err != nil || next != 0 {
		t.Fatal("multi-nonce reorganization", next, err)
	}
	for n := range uint64(3) {
		r, err := m.Record(n)
		if err != nil || r.Included != nil || len(r.Versions[0].Raw) == 0 {
			t.Fatal("reorg erased liability or retained stale inclusion", n, err)
		}
	}
	if _, err = m.Submit(ctx, view(), intent, second, false); err == nil {
		t.Fatal("signed above reorg hole")
	}
	chain.finalOverride = types.CopyHeader(genesis.Block)
	chain.finalOverride.Extra = []byte("different finalized block")
	if _, err = m.Reconcile(ctx, view()); !errors.Is(err, ErrReorg) {
		t.Fatal("accepted conflicting finalized history", err)
	}
}

func (s *observedSigner) KeyID() string { return s.backend.KeyID() }
