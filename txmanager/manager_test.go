package txmanager_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/params"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/signing"
	. "github.com/metisl2/metis/txmanager"
)

// A first payment to an empty account also pays for state growth on Amsterdam.
const newAccountTransferGas = params.TxBaseCost2780 + params.ColdAccountAccessAmsterdam + params.TxValueCost2780 +
	params.AccountCreationSize*params.CostPerStateByte

type lostResponse struct {
	Chain
	lose          bool
	sendDeadline  time.Time
	finalOverride *types.Header
}

func (l *lostResponse) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if n != nil && n.IsInt64() && n.Int64() == int64(gethrpc.FinalizedBlockNumber) && l.finalOverride != nil {
		return l.finalOverride, nil
	}
	return l.Chain.HeaderByNumber(ctx, n)
}

func (l *lostResponse) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	l.sendDeadline, _ = ctx.Deadline()
	err := l.Chain.SendTransaction(ctx, tx)
	if err == nil && l.lose {
		l.lose = false
		return errors.New("lost response")
	}
	return err
}

type observedSigner struct {
	backend  Backend
	onSign   func()
	calls    int
	deadline time.Time
}

type openingSigner struct {
	Backend
	onOpen func()
}

func (s openingSigner) OpenSigner(context.Context) (Backend, error) {
	s.onOpen()
	return s.Backend, nil
}

func (s *observedSigner) SignTransaction(ctx context.Context, req SigningRequest) (*types.Transaction, error) {
	s.calls++
	s.deadline, _ = ctx.Deadline()
	if s.onSign != nil {
		s.onSign()
	}
	return s.backend.SignTransaction(ctx, req)
}

// The installed Metis genesis can be a nonzero execution block. Serve
// that header independently of the Ethereum instance at height zero.
type installedChain struct {
	Chain
	id      *big.Int
	pending uint64
}

func (c *installedChain) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return c.pending, nil
}

func (c installedChain) ChainID(context.Context) (*big.Int, error) { return c.id, nil }

func TestAccountDomainIsolation(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	sender := common.Address{9}
	node := simulated.NewBackend(types.GenesisAlloc{sender: {Nonce: 7, Balance: big.NewInt(params.Ether)}})
	defer func() { _ = node.Close() }()
	client := node.Client().(Chain)
	node.Commit()
	for _, tc := range []struct{ height, chainID int64 }{{0, 1337}, {1, 1337}, {1, 42}} {
		genesis, err := client.HeaderByNumber(ctx, big.NewInt(tc.height))
		if err != nil {
			t.Fatal(err)
		}
		chain := &installedChain{client, big.NewInt(tc.chainID), 7}
		d := Domain{GenesisHeight: uint64(tc.height), Genesis: genesis.Hash(), ChainID: chain.id, Sender: sender}
		if err := Initialize(ctx, root, d, chain, View{genesis}); err != nil {
			t.Fatal(tc, err)
		}
		m, err := Open(root, d, chain, nil)
		if err != nil {
			t.Fatal(tc, err)
		}
		// Hold all writers concurrently under the same root.
		t.Cleanup(func() { _ = m.Close() })
		chain.pending = 8
		if _, err := m.Reconcile(ctx, View{genesis}); !errors.Is(err, ErrUnattributedPending) {
			t.Fatal("pending discrepancy ignored", err)
		}
		chain.pending = 7
		if next, err := m.Reconcile(ctx, View{genesis}); err != nil || next != 7 {
			t.Fatal(tc, next, err)
		}
		wrong := d
		wrong.GenesisHeight++
		if err := Initialize(ctx, t.TempDir(), wrong, chain, View{genesis}); err == nil {
			t.Fatal("accepted an incorrect genesis height")
		}
		wrong = d
		wrong.ChainID = big.NewInt(77)
		if err := Initialize(ctx, t.TempDir(), wrong, chain, View{genesis}); err == nil || err.Error() != "wrong execution chain instance" {
			t.Fatal("wrong chain accepted", err)
		}
	}
}

// Geth builds the initial transaction index asynchronously. A missing
// receipt is conclusive only once the first indexing pass completes.
func waitForTxIndex(t *testing.T, client simulated.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader := client.(ethereum.ChainSyncReader)
	for {
		progress, err := reader.SyncProgress(ctx)
		if err != nil {
			t.Fatal("query Geth transaction index", err)
		}
		if progress == nil || progress.TxIndexRemainingBlocks == 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("waiting for Geth transaction index", ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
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
	node.Commit()
	waitForTxIndex(t, client)
	if err := Initialize(ctx, dir, d, client.(Chain), view()); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(ctx, dir, d, client.(Chain), view()); err == nil {
		t.Fatal("duplicate init")
	}
	wrong := d
	wrong.FirstNonce = 1
	if bad, e := ReadOnly(dir, wrong); e == nil {
		_ = bad.Close()
		t.Fatal("accepted changed FirstNonce")
	}
	chain := &lostResponse{Chain: client.(Chain), lose: true}
	worker := &observedSigner{backend: signing.Transaction{Key: key}}
	revoked := false
	expires := time.Now().Add(time.Hour)
	policy := func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
		if revoked {
			return nil, errors.New("revoked")
		}
		q := testApproval()
		q.Expires = expires
		return q, nil
	}
	active := policy
	shorter := expires.Add(-30 * time.Minute)
	var backend Backend = openingSigner{worker, func() { expires = shorter }}
	open := func() *Submission {
		m, err := openSender(dir, d, chain, backend, func(c context.Context, v View, i Intent, t *types.Transaction) (*SpendingApproval, error) {
			return active(c, v, i, t)
		})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := open()
	defer func() { _ = m.Close() }()
	intent := Intent{Purpose: "execute", Authorization: common.HexToHash("0x01"), ProtocolVersion: 1, Messages: []common.Hash{common.HexToHash("0x02")}}
	tx := func(n uint64, recipient common.Address) *types.Transaction {
		return types.NewTx(&types.DynamicFeeTx{ChainID: chainID, Nonce: n, Gas: newAccountTransferGas, GasFeeCap: big.NewInt(3 * params.GWei), GasTipCap: big.NewInt(params.GWei), To: &recipient, Value: big.NewInt(9)})
	}
	first := tx(0, to)
	active = func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) { return nil, nil }
	if _, e := m.Submit(ctx, view(), intent, first, false); e == nil || worker.calls != 0 {
		t.Fatal("empty approval reached signer", e)
	}
	if other, e := Open(dir, d, chain, nil); e == nil {
		_ = other.Close()
		t.Fatal("duplicate writer")
	}
	worker.onSign = func() {
		r, err := m.Record(0)
		if err != nil || len(r.Versions) != 1 || len(r.Versions[0].Unsigned) == 0 || len(r.Versions[0].Raw) != 0 || r.Versions[0].SigningAttempts != 1 || r.Versions[0].Reservation == nil || r.Versions[0].Reservation.MaxExecutionFeeWei.Cmp(new(big.Int).Mul(first.GasFeeCap(), new(big.Int).SetUint64(first.Gas()))) != 0 {
			t.Fatal("missing exact pre-sign reservation", err)
		}
	}
	// Permission can lapse between initial assessment and the signer call.
	checks := 0
	active = func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
		checks++
		if checks == 2 {
			return nil, errors.New("permission expired")
		}
		return testApproval(), nil
	}
	if _, err = m.Submit(ctx, view(), intent, first, false); err == nil || worker.calls != 0 {
		t.Fatal("revoked draft reached signer", err)
	}
	if _, err = m.Record(0); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("never-issued request reserved nonce", err)
	}
	// A permit read before the last RPC can be expired by the time its
	// successful simulation returns. Preserve the signature without exposure.
	active = func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
		q := testApproval()
		q.Expires = expires
		if worker.calls > 0 {
			q.Expires = time.Now().Add(-time.Second)
		}
		return q, nil
	}
	saved, err := m.Submit(ctx, view(), intent, first, false)
	if err == nil || saved == (common.Hash{}) || !chain.lose {
		t.Fatal("expired approval reached broadcast", err)
	}
	if !worker.deadline.Equal(shorter) {
		t.Fatal("signing ignored the deadline shortened during key lookup", worker.deadline)
	}
	unexposed, err := m.Record(0)
	if err != nil || unexposed.Versions[0].Attempts != 0 || unexposed.Versions[0].Hash != saved {
		t.Fatal("expected unexposed signature", err)
	}
	active = policy
	hash, err := m.Submit(ctx, view(), intent, first, false)
	if err == nil || hash != saved || worker.calls != 1 {
		t.Fatal("broadcast response loss", hash, err)
	}
	if !chain.sendDeadline.Equal(expires) {
		t.Fatal("broadcast did not inherit permission expiry", chain.sendDeadline)
	}
	worker.onSign = nil
	r, err := m.Record(0)
	if err != nil || len(r.Versions[0].Raw) == 0 || r.Versions[0].Hash != hash {
		t.Fatal("missing signed version", err)
	}
	if _, err := m.Submit(ctx, view(), intent, tx(0, reverter), false); !errors.Is(err, ErrBusy) || worker.calls != 1 {
		t.Fatal("second target took the pending nonce", err)
	}
	r, err = m.Record(0)
	if err != nil || r.Versions[0].LastSeen.IsZero() || r.Versions[0].History[0].Result != Unknown {
		t.Fatal("missing pool observation after response loss", err)
	}
	if action := r.Decide(r.Versions[0].NextReplay, m.Policy, true, true, false); action != Wait {
		t.Fatal("replayed pending transaction", action)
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
	// Submit observes the pool again after the worker has planned a replay.
	if retried, e := m.Submit(ctx, view(), intent, first, false); e != nil || retried != hash {
		t.Fatal("pending version not recognized at submission", e)
	}
	r, err = m.Record(0)
	if err != nil || r.Versions[0].Attempts != 1 || worker.calls != 1 {
		t.Fatal("automatic replay consumed another attempt", err)
	}
	replay := Operation{Action: Replay, ExpectedHash: hash, Apply: true, ID: "manual-replay"}
	if _, err = m.Claim(replay, intent.Authorization); err != nil {
		t.Fatal(err)
	}
	// Geth may report already known. Both replies concern identical persisted bytes.
	if retried, _ := m.Submit(ctx, view(), intent, first, false); retried != hash {
		t.Fatal("changed hash after restart")
	}
	r, err = m.Record(0)
	if err != nil || r.Versions[0].Attempts != 2 || worker.calls != 1 || !bytes.Equal(r.Versions[0].Raw, original) {
		t.Fatal("re-signed or lost original version", err)
	}
	if err = m.Close(); err != nil {
		t.Fatal(err)
	}
	m = open()
	// A replacement signature does not revoke an already broadcast version.
	bump := types.NewTx(&types.DynamicFeeTx{ChainID: chainID, Nonce: first.Nonce(), Gas: first.Gas(), GasFeeCap: big.NewInt(4 * params.GWei), GasTipCap: big.NewInt(2 * params.GWei), To: &to, Value: first.Value()})
	worker.onSign = func() { revoked = true }
	if _, err = m.Submit(ctx, view(), intent, bump, true); err == nil {
		t.Fatal("revoked in-flight replacement broadcast")
	}
	worker.onSign = nil
	// The original wins while the signed replacement is waiting on external
	// work. Reconcile the receipt without exposing the replacement.
	revoked = false
	m.BeforeBroadcast = func(context.Context, *types.Transaction) (View, error) {
		node.Commit()
		return view(), nil
	}
	if _, err = m.Submit(ctx, view(), intent, bump, true); !errors.Is(err, ErrNewView) {
		t.Fatal("consumed nonce reached broadcast", err)
	}
	m.BeforeBroadcast = nil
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
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = open()
	pending, err := m.Record(2)
	if err != nil || len(pending.Versions) != 2 || pending.Versions[1].Hash != cancelHash || pending.Decide(time.Now().Add(time.Hour), Defaults(false), true, true, true) != Wait {
		t.Fatal("cancellation did not survive restart as manual-only", err)
	}
	calls := worker.calls
	if _, err := m.Submit(ctx, view(), intent, third, false); !errors.Is(err, ErrBusy) || calls != worker.calls {
		t.Fatal("restarted original spend after cancellation", err)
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
	if _, err := m.Reconcile(ctx, view()); !errors.Is(err, ErrNewView) {
		t.Fatal("short view lost cancellation", err)
	}
	node.Commit()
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
	_ = m.Close()
	backend = lost
	m = open()
	if _, err = m.Submit(ctx, view(), intent, tx(3, to), false); err == nil || lost.hash == (common.Hash{}) {
		t.Fatal("missing interrupted signing request", err)
	}
	unresolved, err := m.Record(3)
	if err != nil {
		t.Fatal(err)
	}
	_ = m.Close()
	backend = worker
	m = open()
	active = func(_ context.Context, _ View, i Intent, _ *types.Transaction) (*SpendingApproval, error) {
		if i.Purpose != CancelPurpose || i.Authorization != cancelApproval {
			return nil, errors.New("original authorization revoked")
		}
		return testApproval(), nil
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
	active = policy
	external, err := types.SignTx(tx(4, to), types.LatestSignerForChainID(chainID), fixture)
	if err != nil {
		t.Fatal(err)
	}
	if err = client.SendTransaction(ctx, external); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Reconcile(ctx, view()); !errors.Is(err, ErrUnattributedPending) {
		t.Fatal("external pending transaction did not pause spending", err)
	}
	node.Commit()
	if _, err = m.Reconcile(ctx, view()); !errors.Is(err, ErrUnknownNonce) {
		t.Fatal("advanced over unknown nonce", err)
	}
	op := Operation{Action: "reconcile", Nonce: 4, Apply: true, ID: "occupant"}
	if claimed, e := m.Claim(op, common.Hash{}); e != nil || !claimed {
		t.Fatal("failed claim", e)
	}
	if claimed, e := m.Claim(op, common.Hash{}); e != nil || claimed {
		t.Fatal("repeated claim", e)
	}
	if _, e := m.Claim(op, common.Hash{1}); e == nil {
		t.Fatal("conflicting claim")
	}
	i, e := m.ResolveExternal(ctx, view(), 4, func(r Record, block common.Hash) error { return errors.New("unverified") })
	if e == nil || i != nil {
		t.Fatal("unverified external occupant")
	}
	i, e = m.ResolveExternal(ctx, view(), 4, func(r Record, block common.Hash) error { return nil })
	if e != nil || i == nil || !i.External || i.Hash != external.Hash() || i.ExecutionFee.Sign() <= 0 {
		t.Fatal("external occupant", i, e)
	}
	if next, e := m.Reconcile(ctx, view()); e != nil || next != 5 {
		t.Fatal("external cursor", next, e)
	}
	if f, e := m.Frozen(); e != nil || f != nil {
		t.Fatal("external freeze", f, e)
	}
	if err = node.Fork(genesis.Block.Hash()); err != nil {
		t.Fatal(err)
	}
	// Remove the external occupant returned to the pool by the fork.
	node.Rollback()
	for range i.Height {
		node.Commit()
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

func (s *observedSigner) Address() common.Address { return s.backend.Address() }
func (l *lostResponse) DACharge(context.Context, common.Hash, common.Hash, *big.Int) (*big.Int, error) {
	return new(big.Int), nil
}

func testApproval() *SpendingApproval {
	return &SpendingApproval{Expires: time.Now().Add(time.Hour), Balance: big.NewInt(params.Ether), Daily: big.NewInt(params.Ether), Cumulative: big.NewInt(params.Ether), MinimumBalance: new(big.Int), DA: &DAQuote{ExecutionTime: 1, Parent: common.Hash{1}, ProtocolVersion: 1, EstimateWei: new(big.Int), ReserveWei: new(big.Int), EstimatedNetworkFeeWei: new(big.Int)}}
}

func (l *lostResponse) BlockByNumber(ctx context.Context, n *big.Int) (*types.Block, error) {
	return l.Chain.(simulated.Client).BlockByNumber(ctx, n)
}

func TestPreviewPendingAttribution(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key, err := crypto.GenerateKey()
	check(err)
	local, err := signing.NewLocalKey(key)
	check(err)
	sender := local.Address()
	node := simulated.NewBackend(types.GenesisAlloc{sender: {Nonce: 7, Balance: big.NewInt(params.Ether)}})
	defer func() { _ = node.Close() }()
	chain := &lostResponse{Chain: node.Client().(Chain)}
	head, err := chain.HeaderByNumber(ctx, nil)
	check(err)
	v := View{Block: head}
	id, err := chain.ChainID(ctx)
	check(err)
	d := Domain{Genesis: head.Hash(), ChainID: id, Sender: sender, FirstNonce: 7}
	// Geth needs a non-genesis block to finish its transaction index.
	node.Commit()
	waitForTxIndex(t, node.Client())
	v.Block, err = chain.HeaderByNumber(ctx, nil)
	check(err)
	dir := t.TempDir()
	check(Initialize(ctx, dir, d, chain, v))
	approve := func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
		return testApproval(), nil
	}
	signer := signing.Transaction{Key: local}
	m, err := openSender(dir, d, chain, signer, approve)
	check(err)
	intent := Intent{Purpose: "execute", ProtocolVersion: 1, Authorization: common.Hash{2}, Messages: []common.Hash{{3}}}
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: id, Nonce: 7, Gas: params.TxGas, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(3 * params.GWei), To: &sender})
	hash, err := m.Submit(ctx, v, intent, tx, false)
	check(err)
	check(m.Close())
	reader, err := ReadOnly(dir, d)
	check(err)
	_, err = reader.Preview(ctx, chain, approve, signer.KeyID(), v, intent, tx)
	check(err)
	// Replace the pool entry outside the journal. The canonical nonce
	// stays at seven and the pending nonce stays at eight.
	other := types.NewTx(&types.DynamicFeeTx{ChainID: id, Nonce: 7, Gas: params.TxGas, GasTipCap: big.NewInt(2 * params.GWei), GasFeeCap: big.NewInt(6 * params.GWei), To: &sender})
	external, err := types.SignTx(other, types.LatestSignerForChainID(id), key)
	check(err)
	check(chain.SendTransaction(ctx, external))
	if n, err := chain.PendingNonceAt(ctx, sender); err != nil || n != 8 {
		t.Fatal("unexpected pending nonce", n, err)
	}
	for _, candidate := range []*types.Transaction{tx, other} {
		if _, err := reader.Preview(ctx, chain, approve, signer.KeyID(), v, intent, candidate); !errors.Is(err, ErrUnattributedPending) {
			t.Error("preview accepted an unrelated pool occupant", err)
		}
	}
	check(reader.Close())
	m, err = openSender(dir, d, chain, signer, approve)
	check(err)
	defer func() { _ = m.Close() }()
	r, err := m.Record(7)
	check(err)
	if !r.Versions[0].LastSeen.IsZero() || !r.Versions[0].UnseenSince.IsZero() {
		t.Fatal("preview persisted pool observations")
	}
	op := Operation{Action: Replay, Nonce: 7, ID: "busy", Apply: true, ExpectedHash: hash}
	err = m.Apply(op, intent.Authorization, io.Discard, func(io.Writer) error {
		_, err := m.Submit(ctx, v, intent, tx, false)
		return err
	})
	if !errors.Is(err, ErrUnattributedPending) {
		t.Fatal("apply did not reject the unrelated occupant", err)
	}
}

func TestPreviewAfterEthereumReorg(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key, err := crypto.GenerateKey()
	check(err)
	local, err := signing.NewLocalKey(key)
	check(err)
	sender := local.Address()
	node := simulated.NewBackend(types.GenesisAlloc{sender: {Nonce: 7, Balance: big.NewInt(params.Ether)}})
	defer func() { _ = node.Close() }()
	chain := &lostResponse{Chain: node.Client().(Chain)}
	view := func() View { h, e := chain.HeaderByNumber(ctx, nil); check(e); return View{Block: h} }
	genesis := view()
	chain.finalOverride = genesis.Block
	id, err := chain.ChainID(ctx)
	check(err)
	d := Domain{Genesis: genesis.Block.Hash(), ChainID: id, Sender: sender, AllowReorg: true}
	dir := t.TempDir()
	check(Initialize(ctx, dir, d, chain, genesis))
	approve := func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
		return testApproval(), nil
	}
	signer := signing.Transaction{Key: local}
	m, err := openSender(dir, d, chain, signer, approve)
	check(err)
	intent := Intent{Purpose: "execute", ProtocolVersion: 1, Authorization: common.Hash{2}, Messages: []common.Hash{{3}}}
	call := func(n uint64, to common.Address) *types.Transaction {
		return types.NewTx(&types.DynamicFeeTx{ChainID: id, Nonce: n, Gas: params.TxGas, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(3 * params.GWei), To: &to})
	}
	_, err = m.Submit(ctx, genesis, intent, call(7, sender), false)
	check(err)
	node.Commit()
	waitForTxIndex(t, node.Client())
	original := view()
	_, err = m.Reconcile(ctx, original)
	check(err)
	intent.Messages = []common.Hash{{4}}
	pending := call(8, sender)
	m.BeforeBroadcast = func(context.Context, *types.Transaction) (View, error) { return View{}, ErrArchive }
	if _, err = m.Submit(ctx, original, intent, pending, false); !errors.Is(err, ErrArchive) {
		t.Fatal(err)
	}
	check(m.Close())
	reader, err := ReadOnly(dir, d)
	check(err)
	preview := func() error {
		_, err := reader.Preview(ctx, chain, approve, signer.KeyID(), view(), intent, pending)
		return err
	}
	check(preview())

	// Both the canonical and pending nonce are still eight on the new branch.
	check(node.Fork(genesis.Block.Hash()))
	node.Rollback()
	other, err := types.SignTx(call(7, common.Address{1}), types.LatestSignerForChainID(id), key)
	check(err)
	check(chain.SendTransaction(ctx, other))
	node.Commit()
	if n, err := chain.PendingNonceAt(ctx, sender); err != nil || n != 8 {
		t.Fatal("unexpected pending nonce", n, err)
	}
	if err := preview(); err == nil || !strings.Contains(err.Error(), "reconcile") {
		t.Errorf("preview did not require reconciliation after reorg: %v", err)
	}
	check(reader.Close())
	m, err = openSender(dir, d, chain, signer, approve)
	check(err)
	defer func() { _ = m.Close() }()
	prior, err := m.Record(7)
	check(err)
	snapshot, err := m.Snapshot(0, nil)
	check(err)
	if prior.Included == nil || prior.Included.Block != original.Block.Hash() || len(prior.PastInclusions) != 0 || snapshot.NextNonce != 8 || snapshot.Frozen != nil {
		t.Fatal("preview changed the journal")
	}
	if _, err := m.Reconcile(ctx, view()); !errors.Is(err, ErrUnknownNonce) {
		t.Fatal("expected an external occupant", err)
	}
}

func TestFrozenReservePreviewTransitions(t *testing.T) {
	ctx := t.Context()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	key, e := crypto.GenerateKey()
	check(e)
	backend, e := signing.NewLocalKey(key)
	check(e)
	sender := backend.Address()
	node := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}})
	defer func() { _ = node.Close() }()
	client := node.Client()
	chain := &lostResponse{Chain: client.(Chain)}
	head, e := client.HeaderByNumber(ctx, nil)
	check(e)
	v := View{Block: head}
	id, e := client.ChainID(ctx)
	check(e)
	d := Domain{Genesis: head.Hash(), ChainID: id, Sender: sender}
	node.Commit()
	waitForTxIndex(t, client)
	v.Block, e = client.HeaderByNumber(ctx, nil)
	check(e)
	dir := t.TempDir()
	check(Initialize(ctx, dir, d, chain, v))
	price := uint64(100)
	approve := func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
		q := testApproval()
		q.DA.Units, q.DA.PriceWei = 1, price
		q.DA.EstimatedNetworkFeeWei.SetUint64(price + 10)
		q.DA.EstimateWei.SetUint64(price)
		q.DA.ReserveWei.SetUint64(price)
		return q, nil
	}
	m, e := openSender(dir, d, chain, signing.Transaction{Key: backend}, approve)
	check(e)
	defer func() { _ = m.Close() }()
	intent := Intent{Purpose: "execute", ProtocolVersion: 1, Authorization: common.Hash{2}, Messages: []common.Hash{{3}}}
	to := common.Address{4}
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: id, Gas: 50000, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(3 * params.GWei), To: &to})
	_, e = m.Submit(ctx, v, intent, tx, false)
	check(e)
	r, e := m.Record(0)
	check(e)
	cancel := Intent{Purpose: CancelPurpose, Cancels: r.ID, Authorization: common.Hash{5}, ProtocolVersion: intent.ProtocolVersion, Messages: intent.Messages}
	cancelTx := types.NewTx(&types.DynamicFeeTx{ChainID: id, Gas: params.TxGas, GasTipCap: big.NewInt(2 * params.GWei), GasFeeCap: big.NewInt(5 * params.GWei), To: &sender})
	// A fresh cancellation has its own reserve. Neither it nor the
	// original execution can increase that reserve during exact replay.
	for _, step := range []struct {
		name string
		i    Intent
		tx   *types.Transaction
		cost uint64
	}{
		{"execution", intent, tx, 100}, {"cancel", cancel, cancelTx, 120},
	} {
		price = step.cost
		if step.i.Purpose == CancelPurpose {
			_, e = m.Preview(ctx, chain, approve, backend.KeyID(), v, step.i, step.tx)
			check(e)
			_, e = m.Cancel(ctx, v, 0, r.ID, cancel.Authorization, cancelTx.GasFeeCap(), cancelTx.GasTipCap())
			check(e)
		}
		node.Rollback()
		before, e := m.Record(0)
		check(e)
		last := before.Versions[len(before.Versions)-1]
		op := Operation{Action: Replay, Apply: true, ExpectedHash: last.Hash}
		if step.i.Purpose == CancelPurpose {
			op.Intent = r.ID
		}
		apply := func(id string) (common.Hash, error) {
			op.ID = step.name + id
			claimed, err := m.Claim(op, step.i.Authorization)
			if err != nil || !claimed {
				t.Fatal("claim replay", err)
			}
			if step.i.Purpose == CancelPurpose {
				return m.Cancel(ctx, v, 0, r.ID, cancel.Authorization, cancelTx.GasFeeCap(), cancelTx.GasTipCap())
			}
			return m.Submit(ctx, v, intent, tx, false)
		}
		price += 20
		_, previewErr := m.Preview(ctx, chain, approve, backend.KeyID(), v, step.i, step.tx)
		_, applyErr := apply("-above-reserve")
		if applyErr == nil || !strings.Contains(applyErr.Error(), "frozen fee reservation insufficient") || previewErr == nil || previewErr.Error() != applyErr.Error() {
			t.Errorf("%s: preview %v, apply %v", step.name, previewErr, applyErr)
		}
		price = step.cost
		_, e = m.Preview(ctx, chain, approve, backend.KeyID(), v, step.i, step.tx)
		check(e)
		hash, e := apply("-at-reserve")
		check(e)
		after, e := m.Record(0)
		check(e)
		if hash != last.Hash || len(after.Versions) != len(before.Versions) || after.Versions[len(after.Versions)-1].Attempts != last.Attempts+1 {
			t.Fatal("unexpected replay", step.name)
		}
	}
}

func TestFinalizedCheckpointTransitions(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sender := common.Address{1}
	alloc := types.GenesisAlloc{sender: {Nonce: 7, Balance: big.NewInt(params.Ether)}}
	node := simulated.NewBackend(alloc)
	defer func() { _ = node.Close() }()
	client := node.Client()
	chain := &lostResponse{Chain: client.(Chain)}
	head := func() *types.Header { h, e := client.HeaderByNumber(ctx, nil); check(e); return h }
	genesis := head()
	id, err := client.ChainID(ctx)
	check(err)
	d := Domain{Genesis: genesis.Hash(), ChainID: id, Sender: sender, AllowReorg: true}
	dir := t.TempDir()
	check(Initialize(ctx, dir, d, chain, View{Block: genesis}))
	m, err := Open(dir, d, chain, nil)
	check(err)
	defer func() { _ = m.Close() }()
	node.Commit()
	anchor := head()
	node.Commit()
	tip := head()
	// A slower finalized tag and a shorter latest head must both leave
	// the persisted checkpoint intact, including across a restart.
	step := func(name string, view, final *types.Header, want error, conflict bool) {
		t.Helper()
		chain.finalOverride = final
		n, e := m.Reconcile(ctx, View{Block: view})
		if !errors.Is(e, want) || e == nil && n != 7 {
			t.Errorf("%s: cursor %d, err %v, want %v", name, n, e, want)
		}
		f, e := m.Frozen()
		check(e)
		if (f != nil) != conflict || f != nil && f.Reason != "history_conflict" {
			t.Fatalf("%s: freeze %+v", name, f)
		}
	}
	step("record anchor", tip, anchor, nil, false)
	step("lagging tag", tip, genesis, ErrNewView, false)
	step("short view", genesis, genesis, ErrNewView, false)
	check(m.Close())
	m, err = Open(dir, d, chain, nil)
	check(err)
	step("still lagging", tip, genesis, ErrNewView, false)
	step("caught up", tip, anchor, nil, false)
	check(node.Fork(genesis.Hash()))
	node.Rollback()
	check(node.AdjustTime(10 * time.Second))
	step("conflicting history with lagging tag", head(), genesis, ErrReorg, true)
}

type delayedReceipt struct{ Chain }

func (delayedReceipt) TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	return nil, ethereum.NotFound
}

func TestResolveExternalFinalityConflict(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key, err := crypto.GenerateKey()
	check(err)
	signer, err := signing.NewLocalKey(key)
	check(err)
	sender := signer.Address()
	node := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}})
	defer func() { _ = node.Close() }()
	client := node.Client()
	genesis, err := client.HeaderByNumber(ctx, nil)
	check(err)
	id, err := client.ChainID(ctx)
	check(err)
	d := Domain{Genesis: genesis.Hash(), ChainID: id, Sender: sender, AllowReorg: true}
	dir := t.TempDir()
	chain := &lostResponse{Chain: client.(Chain), finalOverride: genesis}
	check(Initialize(ctx, dir, d, chain, View{genesis}))
	m, err := openSender(dir, d, chain, signing.Transaction{Key: signer}, func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
		return testApproval(), nil
	})
	check(err)
	defer func() { _ = m.Close() }()
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: id, Gas: params.TxGas, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(3 * params.GWei), To: &sender})
	intent := Intent{Purpose: "execute", ProtocolVersion: 1, Authorization: common.Hash{2}, Messages: []common.Hash{{3}}}
	local, err := m.Submit(ctx, View{genesis}, intent, tx, false)
	check(err)
	node.Commit()
	head, err := client.HeaderByNumber(ctx, nil)
	check(err)
	op := Operation{Action: ActionReconcile, Apply: true, ID: "resolve"}
	_, err = m.Claim(op, common.Hash{})
	check(err)
	chain.Chain = delayedReceipt{client.(Chain)}
	if _, err = m.ReconcileOperator(ctx, View{head}, op); !errors.Is(err, ErrUnknownNonce) {
		t.Fatal("missing unknown nonce", err)
	}
	chain.finalOverride = types.CopyHeader(genesis)
	chain.finalOverride.Extra = []byte("conflicting finalized tag")
	if _, err = m.ResolveExternal(ctx, View{head}, 0, func(Record, common.Hash) error {
		t.Fatal("verified occupant on conflicting history")
		return nil
	}); !errors.Is(err, ErrReorg) {
		t.Fatal("missed finality conflict", err)
	}
	check(m.Close())
	// The RPC recovers and supplies a valid local receipt after restart.
	chain.Chain, chain.finalOverride = client.(Chain), genesis
	m, err = openSender(dir, d, chain, nil, nil)
	check(err)
	n, err := m.Reconcile(ctx, View{head})
	check(err)
	r, err := m.Record(0)
	check(err)
	if n != 1 || r.Included == nil || r.Included.Hash != local {
		t.Fatal("lost local inclusion", n)
	}
	if f, err := m.Frozen(); err != nil || f == nil || f.Reason != "history_conflict" || f.Head != head.Hash() {
		t.Fatal("late receipt cleared finality conflict", f, err)
	}
}

func TestMetisUnknownNonceHistory(t *testing.T) {
	for _, mode := range []string{"original history", "conflicting history", "external resolution"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			key, err := crypto.GenerateKey()
			check(err)
			signer, err := signing.NewLocalKey(key)
			check(err)
			sender := signer.Address()
			node := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}})
			defer func() { _ = node.Close() }()
			client := node.Client().(Chain)
			chain := &lostResponse{Chain: client}
			head := func() View {
				h, err := client.HeaderByNumber(ctx, nil)
				check(err)
				return View{h}
			}
			genesis := head()
			id, err := client.ChainID(ctx)
			check(err)
			d := Domain{Genesis: genesis.Block.Hash(), ChainID: id, Sender: sender}
			dir := t.TempDir()
			check(Initialize(ctx, dir, d, chain, genesis))
			backend := &observedSigner{backend: signing.Transaction{Key: signer}}
			open := func() *Submission {
				t.Helper()
				m, err := openSender(dir, d, chain, backend, func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
					return testApproval(), nil
				})
				check(err)
				return m
			}
			m := open()
			defer func() { _ = m.Close() }()
			tx := types.NewTx(&types.DynamicFeeTx{ChainID: id, Gas: params.TxGas, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(3 * params.GWei), To: &sender})
			intent := Intent{Purpose: "execute", ProtocolVersion: 1, Authorization: common.Hash{2}, Messages: []common.Hash{{3}}}
			local, err := m.Submit(ctx, genesis, intent, tx, false)
			check(err)
			if mode == "external resolution" {
				node.Rollback()
				other, err := types.SignNewTx(key, types.LatestSignerForChainID(id), &types.DynamicFeeTx{ChainID: id, Gas: params.TxGas, GasTipCap: tx.GasTipCap(), GasFeeCap: tx.GasFeeCap(), To: &common.Address{1}})
				check(err)
				check(client.SendTransaction(ctx, other))
			}
			node.Commit()
			included := head()
			node.Commit()
			anchor := head()
			chain.Chain = delayedReceipt{client}
			if _, err := m.Reconcile(ctx, anchor); !errors.Is(err, ErrUnknownNonce) {
				t.Fatal("missing freeze", err)
			}
			check(m.Close())
			chain.Chain = client
			m = open()
			assertFrozen := func(reason string, view View) {
				t.Helper()
				f, err := m.Frozen()
				if err != nil || f == nil || f.Reason != reason || f.Head != view.Block.Hash() || f.Height != view.Block.Number.Uint64() {
					t.Fatal("unexpected freeze", f, err)
				}
			}
			if mode == "original history" {
				if _, err := m.Reconcile(ctx, included); !errors.Is(err, ErrNewView) {
					t.Fatal("short view resolved freeze", err)
				}
				assertFrozen("unknown_nonce", anchor)
				chain.Chain = &installedChain{client, id, 2}
				if _, err := m.Reconcile(ctx, anchor); !errors.Is(err, ErrUnattributedPending) {
					t.Fatal("unattributed pending nonce", err)
				}
				assertFrozen("unknown_nonce", anchor)
				chain.Chain = client
				n, err := m.Reconcile(ctx, anchor)
				check(err)
				r, err := m.Record(0)
				check(err)
				if f, err := m.Frozen(); err != nil || f != nil || n != 1 || r.Included == nil || r.Included.Hash != local {
					t.Fatal("late receipt did not restore account", n, f, err)
				}
				return
			}
			// Keep the receipt canonical but replace the later frozen CommonHead.
			check(node.Fork(included.Block.Hash()))
			check(node.AdjustTime(10 * time.Second))
			node.Commit()
			view := head()
			if mode == "external resolution" {
				_, err = m.Claim(Operation{Action: ActionReconcile, Apply: true, ID: "resolve"}, common.Hash{})
				check(err)
				_, err = m.ResolveExternal(ctx, view, 0, func(Record, common.Hash) error {
					t.Fatal("verified occupant on conflicting history")
					return nil
				})
			} else {
				_, err = m.Reconcile(ctx, view)
			}
			if !errors.Is(err, ErrReorg) {
				t.Fatal("missed irreversible conflict", err)
			}
			check(m.Close())
			m = open()
			assertFrozen("history_conflict", view)
			r, err := m.Record(0)
			check(err)
			if r.Included != nil {
				t.Fatal("advanced past conflicting history")
			}
			if mode == "conflicting history" {
				// A late local receipt can restore accounting but never signing.
				next := types.NewTx(&types.DynamicFeeTx{ChainID: id, Nonce: 1, Gas: params.TxGas, GasTipCap: tx.GasTipCap(), GasFeeCap: tx.GasFeeCap(), To: &sender})
				if _, err := m.Submit(ctx, view, intent, next, false); err == nil || backend.calls != 1 {
					t.Fatal("signed through irreversible conflict", err, backend.calls)
				}
				assertFrozen("history_conflict", view)
			}
		})
	}
}

func TestUnknownNonceAcrossSuccessiveForks(t *testing.T) {
	t.Run("immediate receipt", func(t *testing.T) { testSuccessiveForks(t, false) })
	t.Run("delayed receipt after restart", func(t *testing.T) { testSuccessiveForks(t, true) })
}

func testSuccessiveForks(t *testing.T, delay bool) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key, e := crypto.GenerateKey()
	check(e)
	signer, e := signing.NewLocalKey(key)
	check(e)
	sender := signer.Address()
	node := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}})
	defer func() { _ = node.Close() }()
	client := node.Client()
	view := func() View { h, e := client.HeaderByNumber(ctx, nil); check(e); return View{h} }
	genesis := view()
	id, e := client.ChainID(ctx)
	check(e)
	chain := &lostResponse{Chain: client.(Chain)}
	d := Domain{Genesis: genesis.Block.Hash(), ChainID: id, Sender: sender, AllowReorg: true}
	dir := t.TempDir()
	check(Initialize(ctx, dir, d, chain, genesis))
	m, e := openSender(dir, d, chain, signing.Transaction{Key: signer}, func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
		return testApproval(), nil
	})
	check(e)
	defer func() { _ = m.Close() }()
	call := func(to common.Address) *types.Transaction {
		return types.NewTx(&types.DynamicFeeTx{ChainID: id, Gas: params.TxGas, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(3 * params.GWei), To: &to})
	}
	intent := Intent{Purpose: "execute", ProtocolVersion: 1, Authorization: common.Hash{2}, Messages: []common.Hash{{3}}}
	local, e := m.Submit(ctx, genesis, intent, call(common.Address{1}), false)
	check(e)
	commit := func(to common.Address) {
		tx, e := types.SignTx(call(to), types.LatestSignerForChainID(id), key)
		check(e)
		check(client.SendTransaction(ctx, tx))
		node.Commit()
	}
	fork := func() {
		check(node.Fork(genesis.Block.Hash()))
		node.Rollback()
	}
	unknown := func() {
		t.Helper()
		if _, err := m.Reconcile(ctx, view()); !errors.Is(err, ErrUnknownNonce) {
			t.Fatal(err)
		}
	}
	node.Rollback()
	commit(common.Address{2})
	waitForTxIndex(t, client)
	unknown()
	fork()
	node.Commit()
	short := view()
	commit(common.Address{3})
	unknown()
	anchor := view()
	f, e := m.Frozen()
	check(e)
	if f == nil || f.Head != anchor.Block.Hash() {
		t.Error("missing second occupation", f)
	}
	// A replica of the second fork still at its empty block cannot
	// establish that the second occupant has disappeared.
	chain.Chain = &installedChain{Chain: client.(Chain), id: id}
	op := Operation{Action: ActionReconcile, Apply: true, ID: "lag"}
	_, e = m.Claim(op, common.Hash{})
	check(e)
	if _, err := m.ReconcileOperator(ctx, short, op); !errors.Is(err, ErrNewView) {
		t.Error("premature thaw", err)
	}
	chain.Chain = client.(Chain)
	unknown()
	fork()
	commit(common.Address{1})
	if _, err := m.Reconcile(ctx, view()); !errors.Is(err, ErrNewView) {
		t.Error("short fork accepted local winner", err)
	}
	node.Commit()
	if delay {
		chain.Chain = delayedReceipt{client.(Chain)}
		unknown()
		anchor = view()
		check(m.Close())
		chain.Chain = client.(Chain)
		m, e = openSender(dir, d, chain, nil, nil)
		check(e)
	}
	n, e := m.Reconcile(ctx, view())
	check(e)
	r, e := m.Record(0)
	check(e)
	if n != 1 || r.Included == nil || r.Included.Hash != local {
		t.Fatal("lost local winner", n)
	}
	if f, e := m.Frozen(); e != nil || f == nil || f.Head != anchor.Block.Hash() {
		t.Fatal("automatic thaw across fork", f, e)
	}
	op.ID, op.Nonce = "verify-fork", n
	_, e = m.Claim(op, common.Hash{})
	check(e)
	if got, e := m.ReconcileOperator(ctx, view(), op); e != nil || got != n {
		t.Fatal(got, e)
	}
	if f, e := m.Frozen(); e != nil || f != nil {
		t.Fatal("did not thaw", f, e)
	}
}

func TestUnknownNonceReorg(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key, err := crypto.GenerateKey()
	check(err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	alloc := types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether), Nonce: 6}}
	node := simulated.NewBackend(alloc)
	defer func() { _ = node.Close() }()
	client := node.Client()
	chain := &lostResponse{Chain: client.(Chain)}
	view := func() View { h, e := client.HeaderByNumber(ctx, nil); check(e); return View{Block: h} }
	genesis := view()
	id, err := client.ChainID(ctx)
	check(err)
	d := Domain{Genesis: genesis.Block.Hash(), ChainID: id, Sender: sender, AllowReorg: true}
	dir := t.TempDir()
	check(Initialize(ctx, dir, d, chain, genesis))
	m, err := Open(dir, d, chain, nil)
	check(err)
	defer func() { _ = m.Close() }()
	send := func(n uint64, to common.Address) {
		tx, e := types.SignNewTx(key, types.LatestSignerForChainID(id), &types.DynamicFeeTx{ChainID: id, Nonce: n, To: &to, Gas: 21000, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(3 * params.GWei)})
		check(e)
		check(client.SendTransaction(ctx, tx))
	}
	freeze := func(want uint64) {
		t.Helper()
		at := view()
		if _, e := m.Reconcile(ctx, at); !errors.Is(e, ErrUnknownNonce) {
			t.Fatal("missing unknown nonce", e)
		}
		f, e := m.Frozen()
		if e != nil || f == nil || f.Nonce != want || f.Head != at.Block.Hash() || f.Height != at.Block.Number.Uint64() || f.Reason != "unknown_nonce" {
			t.Fatal("wrong freeze", f, e)
		}
	}
	send(6, common.Address{1})
	node.Commit()
	freeze(6)
	// The original chain still contains the occupant. A second RPC shares
	// its finalized genesis but has not imported block 1 or its transaction.
	lagging := simulated.NewBackend(alloc)
	defer func() { _ = lagging.Close() }()
	chain.Chain = lagging.Client().(Chain)
	op := Operation{Action: ActionReconcile, Nonce: 6, Apply: true, ID: "lagging"}
	_, err = m.Claim(op, common.Hash{})
	check(err)
	if _, e := m.ReconcileOperator(ctx, genesis, op); !errors.Is(e, ErrNewView) {
		t.Fatal("lagging RPC accepted as evidence of a reorg", e)
	}
	if f, e := m.Frozen(); e != nil || f == nil || f.Head != view().Block.Hash() || f.Height != 1 || f.Nonce != 6 {
		t.Fatal("lost freeze on RPC switch", f, e)
	}
	chain.Chain = client.(Chain)
	op.ID = "resolve"
	_, err = m.Claim(op, common.Hash{})
	check(err)
	_, err = m.ResolveExternal(ctx, view(), 6, func(Record, common.Hash) error { return nil })
	check(err)
	t.Run("resolved external survives RPC lag", func(t *testing.T) {
		chain.Chain = lagging.Client().(Chain)
		defer func() { chain.Chain = client.(Chain) }()
		if _, e := m.Reconcile(ctx, genesis); !errors.Is(e, ErrNewView) {
			t.Error("short chain released external occupant", e)
		}
		r, e := m.Record(6)
		if e != nil || r.Included == nil || !r.Included.External {
			t.Fatal("lost external inclusion", e)
		}
		s, e := m.Snapshot(0, nil)
		if e != nil || s.NextNonce != 7 || s.Counters.CanonicalFeeWei.Cmp(r.Included.ExecutionFee) != 0 {
			t.Fatal("lost cursor or canonical fee", s, e)
		}
	})
	t.Run("lag below initial nonce", func(t *testing.T) {
		dir := t.TempDir()
		if e := Initialize(ctx, dir, d, chain, view()); e != nil {
			t.Fatal(e)
		}
		wallet, e := Open(dir, d, chain, nil)
		if e != nil {
			t.Fatal(e)
		}
		defer func() { _ = wallet.Close() }()
		chain.Chain = lagging.Client().(Chain)
		_, e = wallet.Reconcile(ctx, genesis)
		chain.Chain = client.(Chain)
		if !errors.Is(e, ErrNewView) {
			t.Error("expected resample", e)
		}
		if n, e := wallet.Reconcile(ctx, view()); e != nil || n != 7 {
			t.Fatal(n, e)
		}
		if f, e := wallet.Frozen(); e != nil || f != nil {
			t.Fatal("lag froze account", f, e)
		}
	})
	send(7, common.Address{1})
	node.Commit()
	freeze(7)
	check(node.Fork(genesis.Block.Hash()))
	node.Rollback()
	send(6, common.Address{2})
	node.Commit()
	freeze(6)
	check(m.Close())
	m, err = Open(dir, d, chain, nil)
	check(err)
	check(node.Fork(genesis.Block.Hash()))
	node.Rollback()
	send(6, common.Address{3})
	op.ID = "orphan"
	_, err = m.Claim(op, common.Hash{})
	check(err)
	if _, e := m.ReconcileOperator(ctx, view(), op); !errors.Is(e, ErrUnattributedPending) {
		t.Fatal("unattributed pool", e)
	}
	node.Rollback()
	if n, e := m.Reconcile(ctx, view()); e != nil || n != 6 {
		t.Fatal(n, e)
	}
	if f, e := m.Frozen(); e != nil || f == nil {
		t.Fatal("automatic thaw", f, e)
	}
	node.Commit() // The new branch now supplies a different hash at the frozen height.
	op.ID = "clear"
	_, err = m.Claim(op, common.Hash{})
	check(err)
	if n, e := m.ReconcileOperator(ctx, view(), op); e != nil || n != 6 {
		t.Fatal(n, e)
	}
	if f, e := m.Frozen(); e != nil || f != nil {
		t.Fatal("stale freeze", f, e)
	}
	chain.finalOverride = types.CopyHeader(genesis.Block)
	chain.finalOverride.Extra = []byte("changed checkpoint")
	if _, e := m.Reconcile(ctx, view()); !errors.Is(e, ErrReorg) {
		t.Fatal(e)
	}
	chain.finalOverride = nil
	if _, e := m.ReconcileOperator(ctx, view(), op); !errors.Is(e, ErrReorg) {
		t.Fatal("history conflict cleared", e)
	}
}

func openSender(root string, d Domain, c Chain, backend Backend, authorize Authorize) (*Submission, error) {
	m, err := Open(root, d, c, backend)
	if err != nil {
		return nil, err
	}
	return &Submission{Manager: m, Authorize: authorize}, nil
}
