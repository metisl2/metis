package executorrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	stdhttp "net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txmanager"
	"github.com/metisl2/metis/txpool"
)

// Fork the archive at the delivery parent. The Owner transactions, worker
// journal, pool, block execution, network charges and settlement are real on this fork.
func verifyDisabledRecovery(t *testing.T, cfg scheduler.Configuration, permit scheduler.Permission, img *genesis.Image, history string, delivery *protocol.Record, archived *types.Transaction, raws [][]byte, nonces []uint64, broadcast txmanager.Result, disabled int, first *txpool.Pool) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	nonce := archived.Nonce()
	ids := make([]common.Hash, len(raws))

	for i, raw := range raws {
		_, c, err := bridge.DecodeAppended(cfg.Source, nonces[i], raw)
		check(err)
		ids[i] = c.MessageID
	}
	original, err := archived.MarshalBinary()
	check(err)
	monitor, err := telemetry.StartWorker("", cfg.JournalRoot+".status.json", "executor")
	check(err)
	defer monitor.Close()
	file := archiveWriter(t)
	start := func() *worker {
		w := &worker{cfg: cfg, permit: file("permission.json", permit), monitor: monitor, out: io.Discard, diagnostics: io.Discard}
		check(w.open(ctx))
		w.manager.Policy.Backoff, w.manager.Policy.StaleAfter, w.manager.Policy.BumpCooldown = 0, 0, 0
		return w
	}
	closeWorker := func(w *worker) { w.client.Close(); check(w.manager.Close()) }
	w := start()
	submitted := broadcast != ""
	interrupted := errors.New("restart before first broadcast")
	if !submitted {
		w.beforeBroadcast = func(context.Context, *types.Transaction) (txmanager.View, error) {
			return txmanager.View{}, interrupted
		}
	}
	err = w.cycle(ctx)
	if !submitted && !errors.Is(err, interrupted) {
		t.Fatal("failed to interrupt after signing", err)
	}
	initial, err := w.manager.Record(nonce)
	check(err)
	closeWorker(w)
	if len(initial.Versions) != 1 || !bytes.Equal(initial.Versions[0].Raw, original) || !slices.Equal(initial.Intent.Messages, ids) || (first.PooledTransaction(archived.Hash()) != nil) != submitted {
		t.Fatal("expected the complete frozen transaction")
	}
	if submitted && (len(initial.Versions[0].History) != 1 || initial.Versions[0].History[0].Result != broadcast) {
		t.Fatal("wrong initial broadcast result", initial.Versions[0].History)
	}
	branch, install := deliveryFork(t, img, history, delivery)
	var rejectEstimate, rejected atomic.Bool
	openPool := func() *txpool.Pool {
		pool, err := txpool.New(branch.InstalledView, new(uint64(0)))
		check(err)
		t.Cleanup(func() { _ = pool.Close() })
		server, err := metisrpc.NewServer(branch.InstalledView, pool, auctionClock(branch.Head().Time+1))
		check(err)
		t.Cleanup(server.Stop)
		http := httptest.NewServer(stdhttp.HandlerFunc(func(out stdhttp.ResponseWriter, req *stdhttp.Request) {
			if rejectEstimate.Load() {
				raw, err := io.ReadAll(req.Body)
				var call struct {
					ID     json.RawMessage
					Method string
				}
				if err != nil || json.Unmarshal(raw, &call) != nil {
					t.Error("invalid RPC request", err)
					return
				}
				if call.Method == "metis_estimateTransactionFees" {
					rejected.Store(true)
					out.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"execution reverted"}}`, call.ID)
					return
				}
				req.Body = io.NopCloser(bytes.NewReader(raw))
			}
			server.ServeHTTP(out, req)
		}))
		t.Cleanup(http.Close)
		cfg.RPC = http.URL
		return pool
	}
	openPool()
	client, err := ethclient.DialContext(ctx, cfg.RPC)
	check(err)
	defer client.Close()
	owner, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	check(err)
	ownerNonce, err := client.NonceAtHash(ctx, crypto.PubkeyToAddress(owner.PublicKey), branch.Head().ExecutionHash)
	check(err)
	restrict := func(disabled bool, subset ...common.Hash) [][]byte {
		var updates [][]byte
		for _, id := range subset {
			data := append(crypto.Keccak256([]byte("setMessageDisabled(bytes32,bool)"))[:4:4], id[:]...)
			data = append(data, make([]byte, 32)...)
			if disabled {
				data[len(data)-1] = 1
			}
			tx, err := types.SignNewTx(owner, types.LatestSignerForChainID(cfg.Domain.ChainID), &types.DynamicFeeTx{ChainID: cfg.Domain.ChainID, Nonce: ownerNonce, To: &cfg.Dispatcher, Gas: 300000, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2e9), Data: data})
			check(err)
			encoded, err := tx.MarshalBinary()
			check(err)
			updates = append(updates, encoded)
			ownerNonce++
		}
		return updates
	}
	now := time.Now()
	scan := func() txmanager.Record {
		t.Helper()
		now = now.Add(time.Minute)
		current := start()
		defer closeWorker(current)
		_, view, err := current.head(ctx)
		check(err)
		next, err := current.manager.Reconcile(ctx, view)
		check(err)
		if n, due, err := current.manager.Unsettled(); err != nil {
			t.Fatal(err)
		} else if due {
			check(current.settle(ctx, n, io.Discard))
		}
		check(current.scan(ctx, current.manager, view, next, nil, nil, now))
		r, err := current.manager.Record(nonce)
		check(err)
		return r
	}
	// A worker with no durable version must build new ranges on either side
	// of a disabled member. Keep its independent journal and pool off the
	// original recovery path.
	if !submitted && disabled == 0 && len(ids) == 3 {
		install(restrict(true, ids[1])...)
		fresh := openPool()
		saved := cfg
		indexed := *cfg.Indexed
		indexed.Queue, cfg.JournalRoot = t.TempDir(), t.TempDir()
		cfg.Indexed = &indexed
		check(Transaction(ctx, io.Discard, file("init.json", cfg), "", txmanager.Operation{Action: "init"}))
		selected := scan()
		if !slices.Equal(selected.Intent.Messages, []common.Hash{ids[0], ids[2]}) || len(selected.Versions) != 1 ||
			fresh.PooledTransaction(selected.Versions[0].Hash) == nil {
			t.Fatal("fresh batch failed to exclude only the disabled middle member", selected.Intent.Messages)
		}
		cfg = saved
		install(restrict(false, ids[1])...)
	}
	install(restrict(true, ids...)...)
	empty := openPool()
	waiting := scan()
	if len(waiting.Versions) != 1 || waiting.Versions[0].Attempts != initial.Versions[0].Attempts || empty.PooledTransaction(archived.Hash()) != nil {
		t.Fatal("broadcast despite all disabled")
	}
	other := slices.Delete(slices.Clone(ids), disabled, disabled+1)
	install(restrict(false, other...)...)
	restarted := openPool()
	if broadcast == txmanager.Accepted {
		// Make a real bump affordable so that a fee-cap fallback cannot
		// accidentally hide a replacement attempt on the disabled batch.
		permit.FeeCapWei = new(big.Int).Lsh(archived.GasFeeCap(), 1)
		permit.TipCapWei = new(big.Int).Lsh(archived.GasTipCap(), 1)
		if initial.Versions[0].AcceptedAt.IsZero() {
			t.Fatal("missing acceptance time")
		}
		poolClient, err := ethclient.DialContext(ctx, cfg.RPC)
		check(err)
		check(poolClient.SendTransaction(ctx, archived))
		poolClient.Close()
		observed := scan()
		if len(observed.Versions) != 1 || observed.Versions[0].Attempts != 1 || restarted.PooledTransaction(archived.Hash()) == nil {
			t.Fatal("replaced or replayed an observed transaction")
		}
		// Recover the same request as authorized Prepared calldata. A
		// stale, still pooled signature must remain in observation here too.
		index := cfg.Indexed
		cfg.Indexed, permit.Indexed = nil, false
		permit.Tasks = []scheduler.Task{{Call: scheduler.Prepared{To: cfg.Dispatcher, Data: archived.Data()}}}
		prepared := start()
		check(prepared.cycle(ctx))
		report, err := prepared.manager.Record(nonce)
		check(err)
		closeWorker(prepared)
		if prepared.recovery != txmanager.Wait || len(report.Versions) != 1 || report.Versions[0].Attempts != 1 {
			t.Fatal("prepared recovery must only observe", prepared.recovery)
		}
		cfg.Indexed, permit.Indexed, permit.Tasks = index, true, nil
		restarted = openPool()
		permit.AllowRebroadcast = false
		denied := scan()
		if len(denied.Versions) != 1 || denied.Versions[0].Attempts != 1 || restarted.PooledTransaction(archived.Hash()) != nil {
			t.Fatal("eviction bypassed replay permission")
		}
		permit.AllowRebroadcast = true
	}
	limit := permit.CumulativeBudgetWei
	permit.CumulativeBudgetWei = big.NewInt(1)
	scan()
	if restarted.PooledTransaction(archived.Hash()) != nil {
		t.Fatal("budget bypass")
	}
	permit.CumulativeBudgetWei = limit
	rejectEstimate.Store(true)
	blocked := scan()
	rejectEstimate.Store(false)
	if !rejected.Load() || len(blocked.Versions) != 1 || blocked.Versions[0].Attempts != initial.Versions[0].Attempts || restarted.PooledTransaction(archived.Hash()) != nil {
		t.Fatal("failed simulation must keep the signed batch pending")
	}
	if disabled == 0 && len(ids) == 3 {
		// Without the first approval the 100,000-gas update must create
		// a new slot on Amsterdam. Its revert now rolls back all members,
		// so even exact recovery must wait without signing a replacement.
		stalled := scan()
		if len(stalled.Versions) != 1 || stalled.Versions[0].Attempts != initial.Versions[0].Attempts || restarted.PooledTransaction(archived.Hash()) != nil {
			t.Fatal("submitted a batch that would revert with a cold approval")
		}
		install(append(restrict(false, ids[disabled]), restrict(true, ids[2])...)...)
		disabled = 2
		restarted = openPool()
	}
	sent := scan()
	if len(sent.Versions) != 1 || sent.Versions[0].Attempts != initial.Versions[0].Attempts+1 || sent.Versions[0].SigningAttempts != 1 || !bytes.Equal(sent.Versions[0].Raw, original) || !slices.Equal(sent.Intent.Messages, ids) || restarted.PooledTransaction(archived.Hash()) == nil {
		t.Fatal("expected exact signed transaction after recovery")
	}
	if submitted {
		// Eligibility can change again between simulation and inclusion.
		install(append(restrict(false, ids[disabled]), original)...)
	} else {
		install(original)
	}
	// Check the target effects independently of the worker's status report.
	checkApprovals := func(hash common.Hash, want ...uint64) {
		t.Helper()
		receipt, err := client.TransactionReceipt(ctx, hash)
		check(err)
		topic := crypto.Keccak256Hash([]byte("Approval(address,address,uint256)"))
		var got []uint64
		for _, event := range receipt.Logs {
			if event.Address == genesis.SystemAddresses().L2ETH && len(event.Topics) > 0 && event.Topics[0] == topic {
				amount := new(big.Int).SetBytes(event.Data)
				if !amount.IsUint64() {
					t.Fatal("unexpected allowance", amount)
				}
				got = append(got, amount.Uint64())
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("approval amounts in %s: got %v, want %v", hash, got, want)
		}
	}
	openPool()
	scan()
	q, err := scheduler.OpenQueue(cfg.Indexed.Queue, cfg.Domain)
	check(err)
	for i, id := range ids {
		settled, err := q.Settled(archived.Hash(), id)
		check(err)
		wantStatus, wantAttributed := bridge.StatusSucceeded, bridge.StatusSucceeded
		if i == disabled && !submitted {
			wantStatus, wantAttributed = bridge.StatusDisabled, bridge.StatusNone
		}

		if settled.Status != wantStatus || settled.Attributed != wantAttributed {
			t.Fatalf("member %d: got %+v, want status %d and attribution %d", i, settled, wantStatus, wantAttributed)
		}
	}
	check(q.Close())
	if submitted {
		checkApprovals(archived.Hash(), 1, 2)
		return
	}
	if disabled == 0 {
		checkApprovals(archived.Hash())
	} else {
		checkApprovals(archived.Hash(), 1)
	}
	install(restrict(false, ids[disabled])...)
	recovered := openPool()
	scan()
	journal, err := txmanager.ReadOnly(cfg.JournalRoot, cfg.Domain)
	check(err)
	retry, err := journal.Record(nonce + 1)
	check(errors.Join(err, journal.Close()))
	if !slices.Equal(retry.Intent.Messages, []common.Hash{ids[disabled]}) || recovered.PooledTransaction(retry.Versions[0].Hash) == nil {
		t.Fatal("must reschedule only the skipped message")
	}
	// A stale accepted transaction from a removed source may not be sent,
	// but its recovery must not block the preceding settlement on a fresh queue.
	saved := cfg
	index := *cfg.Indexed
	index.Queue = t.TempDir()
	cfg.Indexed = &index
	cfg.Source.OutboxInstanceId[0] ^= 1
	current := start()
	_, view, err := current.head(ctx)
	check(err)
	next, err := current.manager.Reconcile(ctx, view)
	check(err)
	scanErr := current.scan(ctx, current.manager, view, next, nil, nil, now.Add(time.Minute))
	pending, err := current.manager.Record(next)
	check(err)
	closeWorker(current)
	if scanErr == nil || len(pending.Versions) != 1 || pending.Versions[0].Attempts != 1 {
		t.Fatal("unavailable source must block recovery", scanErr)
	}
	restored, err := scheduler.OpenQueue(index.Queue, cfg.Domain)
	check(err)
	cursor, err := restored.SettlementCursor()
	check(err)
	imported, err := restored.Settled(archived.Hash(), ids[1])
	check(errors.Join(err, restored.Close()))
	if cursor != nonce+1 || imported.Attributed != bridge.StatusSucceeded {
		t.Fatal("missing independent settlement", cursor, imported, scanErr)
	}
	cfg = saved
	install(retry.Versions[0].Raw)
	openPool()
	scan()
	q, err = scheduler.OpenQueue(cfg.Indexed.Queue, cfg.Domain)
	check(err)
	final, err := q.Settled(retry.Versions[0].Hash, ids[disabled])
	check(errors.Join(err, q.Close()))
	if final.Status != bridge.StatusSucceeded || final.Attributed != bridge.StatusSucceeded {
		t.Fatal("restored delivery", final)
	}
	if disabled == 0 {
		checkApprovals(retry.Versions[0].Hash, 1)
	} else {
		checkApprovals(retry.Versions[0].Hash, 2)
	}
}
