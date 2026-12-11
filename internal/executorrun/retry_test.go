package executorrun

import (
	"context"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/executor/txmanager"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol/bridge"
)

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
