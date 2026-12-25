package executorrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txmanager"
)

// A stop signal during an in-flight poll must drain the service just as it
// does between polls. A canceled one-shot request must still report failure.
func TestExecutionStopDuringRPC(t *testing.T) {
	node := simulated.NewBackend(nil)
	defer func() { _ = node.Close() }()
	client := node.Client().(txmanager.Chain)
	head, err := client.HeaderByNumber(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := scheduler.Configuration{
		MaxRetrySeconds: 60, JournalRoot: t.TempDir(),
		Domain:             txmanager.Domain{Genesis: head.Hash(), ChainID: big.NewInt(1337), Sender: common.Address{1}},
		Source:             bridge.SourceDomain{TargetChainId: big.NewInt(1337), BridgeVersion: 1},
		DispatcherArtifact: "../../contracts/out/L2BridgeDispatcher.sol/L2BridgeDispatcher.json",
		Dispatcher:         common.Address{2}, DispatcherCodeHash: common.Hash{3}, EpochCapacity: 300, ProtocolVersion: 1,
	}
	if err := txmanager.Initialize(t.Context(), cfg.JournalRoot, cfg.Domain, client, txmanager.View{Block: head}); err != nil {
		t.Fatal(err)
	}
	for _, once := range []bool{true, false} {
		ctx, stop := context.WithCancel(t.Context())
		server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
			_, _ = io.Copy(io.Discard, request.Body)
			stop()
			<-request.Context().Done()
		}))
		cfg.RPC = server.URL
		file := archiveWriter(t)("execution.json", cfg)
		err = executionLoop(ctx, io.Discard, io.Discard, file, "", time.Second, time.Minute, once)
		server.Close()
		stop()
		if once && !errors.Is(err, context.Canceled) || !once && err != nil {
			t.Fatalf("once=%t, interrupted poll returned %v", once, err)
		}
	}
}

func TestDurableIORetry(t *testing.T) {
	base := time.Second
	limit := 4 * base
	for i, window := range []time.Duration{base, 2 * base, limit, limit, limit} {
		high := retryDelay(base, limit, uint8(i), func(n int64) int64 { return n - 1 })
		low := retryDelay(base, limit, uint8(i), func(int64) int64 { return 0 })
		if high != window || low != window/2 {
			t.Fatal(i, low, high)
		}
	}
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusUnauthorized} {
		beacon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		source := l1source.Reference{BeaconURL: beacon.URL, ExecutionURL: beacon.URL}
		_, _, err := source.Collect(t.Context(), l1source.Authority{LightClient: &l1source.LightClientAuthority{}}, l1source.Anchor{})
		beacon.Close()
		var failures uint8
		executionDelay(err, base, 4, &failures)
		if err == nil || (failures == 1) != (status != http.StatusUnauthorized) {
			t.Fatal("Beacon HTTP classification", status, failures, err)
		}
	}
	if !retryableIO(io.ErrUnexpectedEOF) || !retryableIO(rpc.HTTPError{StatusCode: 503}) || retryableIO(errors.New("invalid proof")) || retryableIO(errWaiting) {
		t.Fatal("retry classification")
	}
	var attempts uint8
	executionDelay(io.EOF, base, 4, &attempts)
	if attempts != 1 {
		t.Fatal(attempts)
	}
	if executionDelay(nil, base, 4, &attempts) != base || attempts != 0 {
		t.Fatal("recovered loop did not reset")
	}
	dir := t.TempDir()
	account := txmanager.Domain{Genesis: common.Hash{1}, ChainID: big.NewInt(99), Sender: common.Address{2}}
	open := func() *scheduler.Queue {
		q, err := scheduler.OpenQueue(dir, account)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	defer func() { _ = q.Close() }()
	now := time.Now().Add(-time.Minute)
	domain := common.Hash{3}
	if err := q.Discover(domain, 2, 2, now); err != nil {
		t.Fatal(err)
	}
	rows, err := q.Ready(domain, now, 2)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	var due time.Time
	round := scanRound{worker: &worker{cfg: scheduler.Configuration{Indexed: &scheduler.IndexConfig{RetrySeconds: 1}, MaxRetrySeconds: 4}}, queue: q, now: now}
	// A per-message read exhausts the account cycle after the scan has begun.
	// Even with a single-row window the next scan must get to the other message.
	cycle, cancelTimeout := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancelTimeout()
	failureTime := time.Now()
	job := candidate{item: rows[0], root: bridge.RootIdentity{SourceDomain: domain}}
	err = round.scheduleSingles(cycle, []candidate{job}, func(ctx context.Context, _ candidate) (bool, error) {
		<-ctx.Done()
		failureTime = time.Now()
		return false, ctx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("lost account-cycle timeout", err)
	}
	due = time.Now().Add(base)
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q = open()
	rows, err = q.Ready(domain, failureTime, 1)
	if err != nil || len(rows) != 1 || rows[0].Nonce != 1 {
		t.Fatal("unrelated message blocked", rows, err)
	}
	rows, err = q.Ready(domain, due, 2)
	if err != nil || len(rows) != 2 || rows[1].Failures != 1 || rows[1].ReadyAt(failureTime.Add(base/2-time.Millisecond)) {
		t.Fatal(rows, err)
	}
	if err = q.Update(domain, rows[1], &due, nil, nil); err != nil {
		t.Fatal(err)
	}
	rows, err = q.Ready(domain, due, 2)
	if err != nil || rows[1].Failures != 0 {
		t.Fatal("successful check retained failure", rows, err)
	}
	members := []scheduler.Reservation{{Domain: domain, Due: rows[0]}, {Domain: domain, Due: rows[1]}}
	if err = q.Reserve(members, due, 3); err != nil {
		t.Fatal(err)
	}
	if err = q.RetryBatch(3, due.Add(limit)); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q = open()
	frozen, err := q.ReservedBatch(3)
	if err != nil || len(frozen) != 2 {
		t.Fatal(frozen, err)
	}
	for i, entry := range frozen {
		if entry.Due.Failures != 1 || entry.Due.ReadyAt(due) || !entry.Due.ReadyAt(due.Add(limit)) || entry.Due.Nonce != members[i].Due.Nonce {
			t.Fatal("lost batch retry", entry)
		}
	}

	round.queue, round.nonce, round.now = q, 3, time.Now()
	// Advance the frozen rows to the current scan, independently of wall-clock sleeps.
	if err = q.Reserve(frozen, round.now, round.nonce); err != nil {
		t.Fatal(err)
	}
	one := candidate{item: frozen[1].Due, root: bridge.RootIdentity{SourceDomain: domain}}
	if err = round.retryIO(one); err != nil {
		t.Fatal(err)
	}
	if err = round.retryIO(one); err != nil {
		t.Fatal(err)
	}
	frozen, err = q.ReservedBatch(3)
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range frozen {
		if member.Due.Failures != 2 || member.Due.At != frozen[0].Due.At || member.Due.ReadyAt(failureTime) {
			t.Fatal("partial scan bypassed frozen batch backoff", member)
		}
	}
}

// Geth supplies the real block and receipt. Only the Metis DA fee is synthetic.
type reservationChain struct{ txmanager.Chain }

func (c reservationChain) BlockByNumber(ctx context.Context, n *big.Int) (*types.Block, error) {
	return c.Chain.(simulated.Client).BlockByNumber(ctx, n)
}

func (reservationChain) DACharge(context.Context, common.Hash, common.Hash, *big.Int) (*big.Int, error) {
	return big.NewInt(17), nil
}

func testSpendingApproval() *txmanager.SpendingApproval {
	return &txmanager.SpendingApproval{Expires: time.Now().Add(time.Hour), Balance: big.NewInt(params.Ether), Daily: big.NewInt(params.Ether), Cumulative: big.NewInt(params.Ether), MinimumBalance: new(big.Int), DA: &txmanager.DAQuote{Units: 1, PriceWei: 17, Parent: common.Hash{1}, ProtocolVersion: 1, ExecutionTime: 1, EstimateWei: big.NewInt(17), ReserveWei: big.NewInt(17), EstimatedNetworkFeeWei: big.NewInt(17)}}
}

func TestPreparedOccupiesIndexedReservation(t *testing.T) {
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
	node := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether), Nonce: 7}})
	defer func() { _ = node.Close() }()
	client := reservationChain{node.Client().(txmanager.Chain)}
	head, err := client.HeaderByNumber(ctx, nil)
	check(err)
	account := txmanager.Domain{Genesis: head.Hash(), ChainID: big.NewInt(1337), Sender: sender}
	root := t.TempDir()
	check(txmanager.Initialize(ctx, root, account, client, txmanager.View{Block: head}))
	now, domain, id := time.Now(), common.Hash{1}, common.Hash{2}
	indexed, err := txmanager.Open(root, account, client, nil)
	check(err)
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: account.ChainID, Nonce: 7, To: &sender, Gas: params.TxGas, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(3 * params.GWei)})
	// Leave an Indexed reservation on disk, then sign a single different
	// Prepared message through the same journal with the queue closed.
	reserve := func() string {
		dir := t.TempDir()
		q, e := scheduler.OpenQueue(dir, account)
		check(e)
		check(q.Discover(domain, 1, 1, now))
		rows, e := q.Ready(domain, now, 1)
		check(e)
		// An observation-only manager stops Submit before staging a request.
		round := scanRound{worker: &worker{}, manager: indexed, queue: q, nonce: 7, now: now}
		intent := txmanager.Intent{Purpose: purpose, Authorization: common.Hash{1}, ProtocolVersion: 1, Messages: []common.Hash{id}}
		if _, e = round.submitReserved(ctx, []scheduler.Reservation{{Domain: domain, Due: rows[0]}}, intent, tx); e == nil {
			t.Fatal("unexpected submission")
		}
		check(q.RetryBatch(7, now))
		check(q.Close())
		return dir
	}
	pending, included := reserve(), reserve()
	check(indexed.Close())
	local, err := signing.NewLocalKey(key)
	check(err)
	m, err := txmanager.Open(root, account, client, signing.Transaction{Key: local})
	authorize := func(context.Context, txmanager.View, txmanager.Intent, *types.Transaction) (*txmanager.SpendingApproval, error) {
		return testSpendingApproval(), nil
	}
	check(err)
	defer func() { _ = m.Close() }()
	intent := txmanager.Intent{Purpose: purpose, Authorization: common.Hash{1}, ProtocolVersion: 1, Messages: []common.Hash{{3}}}
	hash, err := (txmanager.Submission{Manager: m, Authorize: authorize}).Submit(ctx, txmanager.View{Block: head}, intent, tx, false)
	check(err)
	recoverRow := func(dir string, next uint64) {
		t.Helper()
		q, e := scheduler.OpenQueue(dir, account)
		check(e)
		defer func() { _ = q.Close() }()
		rows, e := q.Ready(domain, now, 2)
		check(e)
		round := scanRound{worker: &worker{}, manager: m, queue: q, nonce: next}
		bound := rows[0]
		bound.ProposedMessage = common.Hash{}
		if _, e := round.reconcileMessage(ctx, &bound, domain, bridge.Envelope{}, bridge.Commitments{MessageID: id}); e == nil {
			t.Fatal("ignored conflicting journal binding")
		}
		if done, e := round.reconcileMessage(ctx, &rows[0], domain, bridge.Envelope{}, bridge.Commitments{MessageID: common.Hash{4}}); e == nil || done {
			t.Fatal("changed indexed identity")
		}
		if done, e := round.reconcileMessage(ctx, &rows[0], domain, bridge.Envelope{}, bridge.Commitments{MessageID: id}); e != nil || done {
			t.Errorf("cursor %d: stale binding: %v", next, e)
			return
		}
		rows, e = q.Ready(domain, now, 2)
		if e != nil || len(rows) != 1 || rows[0].TransactionNonce != nil {
			t.Fatal("not rescheduled", rows, e)
		}
		if held, e := q.ReservedBatch(7); e != nil || len(held) != 0 {
			t.Fatal("stale reservation", held, e)
		}
	}
	recoverRow(pending, 7)
	node.Commit()
	head, err = client.HeaderByNumber(ctx, nil)
	check(err)
	next, err := m.Reconcile(ctx, txmanager.View{Block: head})
	check(err)
	recoverRow(included, next)
	r, err := m.Record(7)
	if err != nil || next != 8 || r.Included == nil || r.Included.Hash != hash || r.Intent.Messages[0] != intent.Messages[0] {
		t.Fatal("lost Prepared inclusion", err)
	}
	if pending, err := m.PendingSettlement(7); err != nil || !pending {
		t.Fatal("missing application settlement", pending, err)
	}
	if first, end, err := m.SettlementRange(); err != nil || first != 7 || end != 7 {
		t.Fatal("included unsettled nonce in queue replay", first, end, err)
	}
	t.Run("unconsumed receipt before next batch", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		msg := bridge.Message{ID: intent.Messages[0], SourceDomain: domain, MessageType: bridge.GenericCallKind}
		sibling := msg
		sibling.SourceNonce, sibling.ID = 1, common.Hash{4}
		messages := []bridge.Message{msg, sibling}
		q, e := scheduler.OpenQueue(t.TempDir(), account)
		check(e)
		defer func() { _ = q.Close() }()
		marks := []scheduler.Reservation{{Domain: domain, Due: scheduler.Due{ProposedMessage: msg.ID}}}
		check(q.Reserve(marks, now.Add(time.Hour), 7))
		// No Dispatcher call was made by the Geth transfer. Supply the
		// Metis receipt fields and a zero outcome in the account report.
		total := new(big.Int).Add(r.Included.ExecutionFee, big.NewInt(17))
		saved := receiptReport{Record: r, Statuses: map[common.Hash]bridge.MessageStatus{msg.ID: bridge.StatusNone}, NetworkReceipt: &metisrpc.FeeReceipt{TransactionHash: hash, BlockHash: r.Included.Block, Status: hexutil.Uint64(r.Included.Status), DAFee: (*hexutil.Big)(big.NewInt(17)), TotalNetworkFee: (*hexutil.Big)(total)}}
		data, e := json.Marshal(saved)
		check(e)
		check(m.Settle(7, data))
		round := scanRound{worker: &worker{}, manager: m, queue: q, nonce: next, now: now, receipts: make(map[uint64]receiptReport)}
		bad := msg
		bad.ID = common.Hash{9}
		if _, e = round.restoreMessages(ctx, []bridge.Message{bad, sibling}); !errors.Is(e, errQueueProposal) {
			t.Fatal("displaced mismatched proposal", e)
		}
		_, e = round.restoreMessages(ctx, messages)
		check(e)
		old, e := q.Settled(hash, msg.ID)
		check(e)
		if old.Block != r.Included.Block || old.Status != bridge.StatusNone || old.ExecutionFeeWei != r.Included.ExecutionFee.String() || old.DAFeeWei != "17" || old.Attributed != bridge.StatusNone {
			t.Fatal("lost network charges", old)
		}
		held, e := q.ReservedBatch(next)
		check(e)
		if len(held) != 2 || held[0].Due.Nonce != 0 || held[1].Due.Nonce != 1 {
			t.Fatal("missing next batch", held)
		}
	})
}

func TestInterruptedReservationRetryBeforeNonceReuse(t *testing.T) {
	ctx := t.Context()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	node := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether), Nonce: 7}})
	defer func() { _ = node.Close() }()
	client := reservationChain{node.Client().(txmanager.Chain)}
	head, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	account := txmanager.Domain{Genesis: head.Hash(), ChainID: big.NewInt(1337), Sender: sender}
	root := t.TempDir()
	if err = txmanager.Initialize(ctx, root, account, client, txmanager.View{Block: head}); err != nil {
		t.Fatal(err)
	}
	m, err := txmanager.Open(root, account, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	t.Run("stale sibling after batch retry", func(t *testing.T) {
		q, err := scheduler.OpenQueue(t.TempDir(), account)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = q.Close() }()
		now, domain := time.Unix(100, 0), common.Hash{2}
		if err = q.Discover(domain, 3, 3, now); err != nil {
			t.Fatal(err)
		}
		rows, err := q.Ready(domain, now, 3)
		if err != nil || len(rows) != 3 {
			t.Fatal(rows, err)
		}
		batch := []scheduler.Reservation{{Domain: domain, Due: rows[0]}, {Domain: domain, Due: rows[1]}}
		if err = q.Reserve(batch, now, 7); err != nil {
			t.Fatal(err)
		}
		round := scanRound{worker: &worker{cfg: scheduler.Configuration{Indexed: &scheduler.IndexConfig{RetrySeconds: 1}, MaxRetrySeconds: 4}}, manager: m, queue: q, nonce: 7, now: now}
		// A failed index read moves both rows. Continue with B from the
		// original scan, before fetching the new deadlines.
		if err = round.retryIO(candidate{item: batch[0].Due, root: bridge.RootIdentity{SourceDomain: domain}}); err != nil {
			t.Fatal(err)
		}
		round.index, err = indexer.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = round.index.Close() }()
		remaining := []candidate{{item: batch[1].Due, root: bridge.RootIdentity{SourceDomain: domain}}, {item: rows[2], root: bridge.RootIdentity{SourceDomain: domain}}}
		pending, err := round.reconcileDue(ctx, remaining)
		if err != nil || len(pending) != 1 || pending[0].item.Nonce != 2 {
			t.Fatal("batch retry did not isolate stale candidates", pending, err)
		}
		// Even a late release must leave the new deadlines intact.
		done, err := round.reconcileMessage(ctx, &batch[1].Due, domain, bridge.Envelope{}, bridge.Commitments{})
		if err != nil || !done {
			t.Fatal("stale sibling returned to scheduler", done, err)
		}
		held, err := q.ReservedBatch(7)
		if err != nil || len(held) != 2 || held[0].Due.At != held[1].Due.At || held[1].Due.Failures != 1 {
			t.Fatal("split reservation", held, err)
		}
		if err = q.Reserve([]scheduler.Reservation{{Domain: domain, Due: rows[2]}}, now, 7); err != nil {
			t.Fatal(err)
		}
		rows, err = q.Ready(domain, time.Now().Add(time.Minute), 4)
		if err != nil || len(rows) != 3 || rows[0].Nonce != 2 || rows[0].TransactionNonce == nil || *rows[0].TransactionNonce != 7 {
			t.Fatal("duplicate or stale nonce binding after reuse", rows, err)
		}
		for i, row := range rows[1:] {
			if row.Nonce != held[i].Due.Nonce || row.At != held[i].Due.At || row.Failures != 1 || row.TransactionNonce != nil {
				t.Fatal("nonce reuse changed the displaced batch retry", row)
			}
		}
	})
	dir := t.TempDir()
	q, err := scheduler.OpenQueue(dir, account)
	if err != nil {
		t.Fatal(err)
	}
	now, domain := time.Unix(100, 0), common.Hash{2}
	if err = q.Discover(domain, 2, 2, now); err != nil {
		t.Fatal(err)
	}
	rows, err := q.Ready(domain, now, 2)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	commit := bridge.Commitments{MessageID: common.Hash{3}}
	rows[0].ProposedMessage = commit.MessageID
	if err = q.Reserve([]scheduler.Reservation{{Domain: domain, Due: rows[0]}}, now, 7); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = scheduler.OpenQueue(dir, account)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	rows, err = q.Ready(domain, now, 2)
	if err != nil || len(rows) != 2 || rows[0].TransactionNonce == nil {
		t.Fatal(rows, err)
	}
	round := scanRound{worker: &worker{cfg: scheduler.Configuration{Indexed: &scheduler.IndexConfig{RetrySeconds: 1}, MaxRetrySeconds: 4}}, manager: m, queue: q, nonce: 7, now: now}
	// A pending discrepancy has no durable freeze. Observation must leave
	// the proposed row intact even when the index read needs a retry.
	round.nonceBlocked = true
	if err = round.retryIO(candidate{item: rows[0], root: bridge.RootIdentity{SourceDomain: domain}}); err != nil {
		t.Fatal(err)
	}
	if _, err = round.reconcileMessage(ctx, &rows[0], domain, bridge.Envelope{}, commit); err != nil {
		t.Fatal(err)
	}
	if held, e := q.ReservedBatch(7); e != nil || len(held) != 1 || held[0].Due.At != rows[0].At || held[0].Due.Failures != 0 || held[0].Due.ProposedMessage != commit.MessageID {
		t.Fatal("changed unsigned reservation during blocked observation", held, e)
	}
	round.nonceBlocked = false
	// An index read can also fail before the journal check. Move the
	// reservation and the due row together until ownership is known.
	if err = round.retryIO(candidate{item: rows[0], root: bridge.RootIdentity{SourceDomain: domain}}); err != nil {
		t.Fatal(err)
	}
	now = time.Now().Add(time.Second)
	rows, err = q.Ready(domain, now, 2)
	if err != nil || len(rows) != 2 || rows[1].Nonce != 0 || rows[1].TransactionNonce == nil {
		t.Fatal("missing retried reservation", rows, err)
	}
	rows[0], rows[1] = rows[1], rows[0]
	if held, e := q.ReservedBatch(7); e != nil || len(held) != 1 || held[0].Due.At != rows[0].At {
		t.Fatal("stale reservation deadline", e)
	}
	if done, e := round.reconcileMessage(ctx, &rows[0], domain, bridge.Envelope{}, commit); e != nil || done {
		t.Fatal(done, e)
	}
	if held, e := q.ReservedBatch(7); e != nil || len(held) != 0 {
		t.Fatal("orphaned batch reservation", held, e)
	}
	// A transient RPC failure moves the first row before the second takes nonce 7.
	later := now.Add(time.Minute)
	if err = q.Retry(domain, rows[0], later); err != nil {
		t.Fatal(err)
	}
	if err = q.Reserve([]scheduler.Reservation{{Domain: domain, Due: rows[1]}}, now, 7); err != nil {
		t.Fatal(err)
	}
	rows, err = q.Ready(domain, later, 2)
	if err != nil || len(rows) != 2 || rows[0].Nonce != 1 || rows[0].TransactionNonce == nil || *rows[0].TransactionNonce != 7 || rows[1].Nonce != 0 || rows[1].Failures != 2 || rows[1].TransactionNonce != nil {
		t.Fatal("retried message inherited another transaction", rows, err)
	}

	// The second reservation also stops before signing. An external transaction
	// consumes its nonce before the next scan.
	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(account.ChainID), &types.DynamicFeeTx{
		ChainID: account.ChainID, Nonce: 7, To: &sender, Gas: params.TxGas,
		GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(3 * params.GWei),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = client.SendTransaction(ctx, tx); err != nil {
		t.Fatal(err)
	}
	node.Commit()
	head, err = client.HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	view := txmanager.View{Block: head}
	if _, err = m.Reconcile(ctx, view); !errors.Is(err, txmanager.ErrUnknownNonce) {
		t.Fatal("expected unknown occupation", err)
	}
	reconcile := func() error {
		_, e := round.reconcileMessage(ctx, &rows[0], domain, bridge.Envelope{}, bridge.Commitments{})
		return e
	}
	if err = reconcile(); !errors.Is(err, txmanager.ErrUnknownNonce) || rows[0].TransactionNonce == nil {
		t.Fatal("released before reconciliation", err)
	}
	op := txmanager.Operation{Action: txmanager.ActionReconcile, Nonce: 7, Apply: true, ID: "external"}
	if _, err = m.Claim(op, common.Hash{}); err != nil {
		t.Fatal(err)
	}
	inc, err := m.ResolveExternal(ctx, view, 7, func(txmanager.Record, common.Hash) error { return nil })
	if err != nil || !inc.External || inc.Hash != tx.Hash() {
		t.Fatal("external consumption", err)
	}
	var out bytes.Buffer
	if err = (&worker{manager: m}).operationReport(&out, 7); err != nil {
		t.Fatal(err)
	}
	var report struct {
		PendingSettlement bool
		Record            txmanager.PublicRecord
	}
	if err = json.Unmarshal(out.Bytes(), &report); err != nil || report.PendingSettlement || report.Record.Included == nil || report.Record.Included.Hash != tx.Hash() {
		t.Fatal("external nonce incorrectly needs settlement", report, err)
	}
	round.nonce, err = m.Reconcile(ctx, view)
	if err != nil || round.nonce != 8 {
		t.Fatal("external cursor", err)
	}
	if err = reconcile(); err != nil || rows[0].TransactionNonce != nil {
		t.Fatal("external transaction retained an unsigned reservation", err)
	}
	rows, err = q.Ready(domain, later, 2)
	if err != nil || len(rows) != 2 || rows[0].TransactionNonce != nil || rows[1].TransactionNonce != nil {
		t.Fatal("incomplete release", rows, err)
	}
}
