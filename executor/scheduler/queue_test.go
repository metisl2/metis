package scheduler

import (
	"errors"
	"math/big"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txmanager"
)

func TestWaitingPrefixDoesNotBlockLaterMessages(t *testing.T) {
	dir := t.TempDir()
	domain := common.HexToHash("0x01")
	now := time.Unix(100, 0)
	account := txmanager.Domain{Genesis: common.HexToHash("0x01"), ChainID: big.NewInt(1), Sender: common.HexToAddress("0x09")}
	q, err := OpenQueue(dir, account)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.Discover(domain, 3, 2, now); err != nil {
		t.Fatal(err)
	}
	rows, err := q.Ready(domain, now, 4)
	if err != nil || len(rows) != 2 || rows[0].Nonce != 0 || rows[1].Nonce != 1 {
		t.Fatal(rows, err)
	}
	later := now.Add(time.Minute)
	if err = q.Update(domain, rows[0], &later, nil, nil); err != nil {
		t.Fatal(err)
	}
	txNonce := uint64(7)
	if err = q.Update(domain, rows[1], &later, &txNonce, nil); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	rotated := account
	rotated.Sender = common.HexToAddress("0x0b")
	other, err := OpenQueue(dir, rotated)
	if err != nil {
		t.Fatal(err)
	}
	if err = other.Discover(domain, 3, 3, now); err != nil {
		t.Fatal(err)
	}
	newRows, err := other.Ready(domain, now, 3)
	if err != nil || len(newRows) != 3 || newRows[1].TransactionNonce != nil {
		t.Fatal("new operator inherited old signed nonce", err)
	}
	_ = other.Close()
	q, err = OpenQueue(dir, account)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	if err = q.Discover(domain, 3, 2, now); err != nil {
		t.Fatal(err)
	}
	rows, err = q.Ready(domain, now, 4)
	if err != nil || len(rows) != 1 || rows[0].Nonce != 2 {
		t.Fatal("later source nonce hidden by waiting prefix", rows, err)
	}
	if err = q.Update(domain, rows[0], nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	rows, err = q.Ready(domain, later, 4)
	if err != nil || len(rows) != 2 || rows[0].TransactionNonce != nil || rows[1].TransactionNonce == nil || *rows[1].TransactionNonce != 7 {
		t.Fatal("unresolved liabilities lost on restart", rows, err)
	}
	if err = q.Discover(domain, 2, 2, later); err == nil {
		t.Fatal("accepted regressing authenticated count")
	}
}

func TestUnreservedSpendingWait(t *testing.T) {
	q, err := OpenQueue(t.TempDir(), txmanager.Domain{Genesis: common.Hash{1}, ChainID: big.NewInt(1), Sender: common.Address{9}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	domain := common.Hash{2}
	now := time.Unix(100, 0)
	if err := q.Discover(domain, 2, 2, now); err != nil {
		t.Fatal(err)
	}
	rows, err := q.Ready(domain, now, 2)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	later := now.Add(time.Minute)
	if err := q.DeferSpending([]Reservation{{Domain: domain, Due: rows[0]}, {Domain: domain, Due: rows[1]}}, later, "fee_cap"); err != nil {
		t.Fatal(err)
	}
	rows, err = q.Ready(domain, later, 2)
	if err != nil || len(rows) != 2 || rows[0].TransactionNonce != nil || rows[1].TransactionNonce != nil {
		t.Fatal(rows, err)
	}
	if err := q.Update(domain, rows[0], nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if reason, err := q.UnreservedBlock([]common.Hash{{1}, {3}}); err != nil || reason != "" {
		t.Fatal("disabled source reported", reason, err)
	}
	if reason, err := q.UnreservedBlock([]common.Hash{{1}, domain}); err != nil || reason != "fee_cap" {
		t.Fatal("re-enabled source lost its wait", reason, err)
	}
	if reason, err := q.UnreservedBlock([]common.Hash{domain}); err != nil || reason != "fee_cap" {
		t.Fatal("terminal row cleared another wait", reason, err)
	}
	if err := q.Reserve([]Reservation{{Domain: domain, Due: rows[1]}}, later, 7); err != nil {
		t.Fatal(err)
	}
	if reason, err := q.UnreservedBlock([]common.Hash{domain}); err != nil || reason != "" {
		t.Fatal("refusal survived reservation", reason, err)
	}
}

func TestObservationCursorAcrossStreams(t *testing.T) {
	q, err := OpenQueue(t.TempDir(), txmanager.Domain{Genesis: common.Hash{1}, ChainID: big.NewInt(1), Sender: common.Address{2}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	now := time.Unix(100, 0)
	after := Reservation{Domain: common.Hash{2}, Due: Due{At: 100000, Nonce: 0}}
	// All three streams have identical due times and source nonces.
	// Only the last stream still owes position zero on the next page.
	for _, tc := range []struct {
		stream byte
		want   uint64
	}{{1, 1}, {2, 1}, {3, 0}} {
		d := common.Hash{tc.stream}
		if err := q.Discover(d, 2, 2, now); err != nil {
			t.Fatal(err)
		}
		rows, err := q.ReadyAfter(d, now, 1, &after)
		if err != nil || len(rows) != 1 || rows[0].Nonce != tc.want {
			t.Fatal(tc, rows, err)
		}
	}
}

func TestTerminalMessageKind(t *testing.T) {
	for _, tc := range []struct {
		kind  uint8
		word  Outcome
		valid bool
	}{
		{bridge.GenericCallKind, Unconsumed, true}, {bridge.AssetTransferKind, Unconsumed, true},
		{bridge.GenericCallKind, Succeeded, true}, {bridge.AssetTransferKind, Succeeded, true},
		{bridge.GenericCallKind, GenericFailedFinal, true}, {bridge.AssetTransferKind, FailedFinal, true},
		{bridge.AssetTransferKind, GenericFailedFinal, false}, {bridge.GenericCallKind, FailedFinal, false},
	} {
		got, err := MessageOutcome(tc.kind, new(big.Int).SetUint64(uint64(tc.word)))
		if (err == nil) != tc.valid || tc.valid && got != tc.word {
			t.Fatal(tc, got, err)
		}
	}
}

func TestReserveSingleAfterInterruptedBatch(t *testing.T) {
	dir := t.TempDir()
	account := txmanager.Domain{Genesis: common.Hash{1}, ChainID: big.NewInt(1), Sender: common.Address{9}}
	domain := common.Hash{2}
	now := time.Unix(100, 0)
	q, err := OpenQueue(dir, account)
	if err != nil {
		t.Fatal(err)
	}
	items := []Reservation{{Domain: domain}, {Domain: domain, Due: Due{Nonce: 1}}}
	if err = q.Reserve(items, now, 7); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}

	// No signing request survived. A one-row scan now selects only the first message.
	q, err = OpenQueue(dir, account)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	rows, err := q.Ready(domain, now, 1)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	rows[0].TransactionNonce = nil
	if err = q.Reserve([]Reservation{{Domain: domain, Due: rows[0]}}, now, 7); err != nil {
		t.Fatal(err)
	}
	rows, err = q.Ready(domain, now, 2)
	if err != nil || len(rows) != 2 || rows[0].TransactionNonce == nil || *rows[0].TransactionNonce != 7 || rows[1].TransactionNonce != nil {
		t.Fatal("unselected message still bound to single transaction", rows, err)
	}
}

func TestRestoreBatchAcrossDiscoveryCursor(t *testing.T) {
	dir := t.TempDir()
	account := txmanager.Domain{Genesis: common.Hash{1}, ChainID: big.NewInt(1), Sender: common.Address{9}}
	domain := common.Hash{2}
	now := time.Unix(100, 0)
	q, err := OpenQueue(dir, account)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Discover(domain, 5, 1, now); err != nil {
		t.Fatal(err)
	}
	items := []Reservation{
		{Domain: domain, Due: Due{Nonce: 0}},
		{Domain: domain, Due: Due{Nonce: 1}},
		{Domain: domain, Due: Due{Nonce: 3}},
	}
	later := now.Add(time.Minute)
	if err := q.RestoreBatch(items, later, 7, nil); err != nil {
		t.Fatal(err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = OpenQueue(dir, account)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	restored, err := q.ReservedBatch(7)
	if err != nil || len(restored) != 3 {
		t.Fatal(restored, err)
	}
	for i, n := range []uint64{0, 1, 3} {
		row := restored[i]
		if row.Domain != domain || row.Due.Nonce != n || row.Due.TransactionNonce == nil || *row.Due.TransactionNonce != 7 {
			t.Fatal("lost frozen order or nonce", row)
		}
	}
	// Rebuild again from journal positions alone before discovery advances.
	later = later.Add(time.Second)
	again := []Reservation{
		{Domain: domain, Due: Due{Nonce: 1}},
		{Domain: domain, Due: Due{Nonce: 3}},
	}
	// A missing report for the second position must leave both bindings
	// untouched, including the first position's staged settlement.
	missing := errors.New("missing account report")
	resolve := func(i int, old Due) (*Settlement, error) {
		if *old.TransactionNonce != 7 || old.Nonce != again[i].Due.Nonce {
			t.Fatal("wrong predecessor", old)
		}
		if i == 1 && missing != nil {
			return nil, missing
		}
		return &Settlement{Message: common.Hash{byte(old.Nonce)}, Transaction: common.Hash{7}, Outcome: Unconsumed, ExecutionFeeWei: "15"}, nil
	}
	if err := q.RestoreBatch(again, later, 8, resolve); !errors.Is(err, missing) {
		t.Fatal(err)
	}
	if _, err := q.Settled(common.Hash{7}, common.Hash{1}); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("partial settlement", err)
	}
	before, err := q.Ready(domain, later, 6)
	if err != nil || len(before) != 3 {
		t.Fatal(before, err)
	}
	for _, row := range before {
		if row.TransactionNonce == nil || *row.TransactionNonce != 7 {
			t.Fatal("partial rebind", row)
		}
	}
	missing = nil
	if err := q.RestoreBatch(again, later, 8, resolve); err != nil {
		t.Fatal(err)
	}
	for _, row := range again {
		prior, e := q.Settled(common.Hash{7}, common.Hash{byte(row.Due.Nonce)})
		if e != nil || prior.Outcome != Unconsumed || prior.ExecutionFeeWei != "15" {
			t.Fatal(prior, e)
		}
	}
	rows, err := q.Ready(domain, later, 6)
	if err != nil || len(rows) != 3 || rows[2].Nonce != 3 || rows[2].TransactionNonce == nil || *rows[2].TransactionNonce != 8 {
		t.Fatal("repeated restoration left duplicate retries", rows, err)
	}
	// Settle one member before discovery reaches it. Leave another in flight.
	if err := q.Update(domain, again[0].Due, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := q.Discover(domain, 5, 4, now); err != nil {
		t.Fatal(err)
	}
	rows, err = q.Ready(domain, later, 6)
	if err != nil || len(rows) != 4 {
		t.Fatal(rows, err)
	}
	for i, n := range []uint64{2, 4, 0, 3} {
		if rows[i].Nonce != n || (rows[i].TransactionNonce != nil) != (i >= 2) {
			t.Fatal("discovery changed reservations or skipped a gap", rows)
		}
	}
}

func TestNonceReusePreservesUnsignedBackoff(t *testing.T) {
	account := txmanager.Domain{Genesis: common.Hash{1}, ChainID: big.NewInt(1), Sender: common.Address{9}}
	domain := common.Hash{1}
	now := time.Unix(100, 0)
	later := now.Add(time.Minute)
	for _, mode := range []string{"reserve", "restore"} {
		t.Run(mode, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			q, err := OpenQueue(dir, account)
			check(err)
			first := []Reservation{{Domain: domain, Due: Due{ProposedMessage: common.Hash{1}}}}
			check(q.Reserve(first, now, 7))
			check(q.RetryBatch(7, later))
			// No signing request was created. Another message now owns nonce 7.
			other := []Reservation{{Domain: domain, Due: Due{Nonce: 1}}}
			if mode == "reserve" {
				check(q.Reserve(other, now, 7))
			} else {
				check(q.RestoreBatch(other, now, 7, nil))
			}
			check(q.Close())
			q, err = OpenQueue(dir, account)
			check(err)
			defer func() { _ = q.Close() }()
			rows, err := q.Ready(domain, later, 3)
			check(err)
			if len(rows) != 2 || rows[0].Nonce != 1 || rows[0].TransactionNonce == nil || *rows[0].TransactionNonce != 7 ||
				rows[1].Nonce != 0 || rows[1].At != millis(later) || rows[1].Failures != 1 || rows[1].TransactionNonce != nil || rows[1].ProposedMessage != (common.Hash{}) {
				t.Fatal("displaced proposal lost backoff or retained its binding", rows)
			}
		})
	}
}

func TestRestoreBatchReplacesStaleDomain(t *testing.T) {
	account := txmanager.Domain{Genesis: common.Hash{1}, ChainID: big.NewInt(1), Sender: common.Address{9}}
	a, b := common.Hash{1}, common.Hash{2}
	now := time.Unix(100, 0)
	later := now.Add(time.Minute)
	const queuePath = "METIS_TEST_QUEUE_BEFORE_JOURNAL"
	const reservedExit = 77
	if dir := os.Getenv(queuePath); dir != "" {
		q, err := OpenQueue(dir, account)
		if err != nil {
			t.Fatal(err)
		}
		stale := []Reservation{{Domain: a}, {Domain: a, Due: Due{Nonce: 1}}}
		if err := q.RestoreBatch(stale, later, 7, nil); err != nil {
			t.Fatal(err)
		}
		if err := q.Reserve(stale, later, 7); err != nil {
			t.Fatal(err)
		}
		os.Exit(reservedExit)
	}
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRestoreBatchReplacesStaleDomain$")
	cmd.Env = append(os.Environ(), queuePath+"="+dir)
	output, err := cmd.CombinedOutput()
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != reservedExit {
		t.Fatal("missed queue reservation boundary", err, string(output))
	}
	q, err := OpenQueue(dir, account)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	stale, err := q.ReservedBatch(7)
	if err != nil || len(stale) != 2 || stale[0].Due.Nonce != 0 || stale[1].Due.Nonce != 1 {
		t.Fatal("lost ordered reservation", stale, err)
	}
	// A row can be retired independently while the queue has no journal entry.
	if err := q.Update(a, stale[0].Due, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	current := []Reservation{{Domain: b}, {Domain: b, Due: Due{Nonce: 1}}}
	if err := q.RestoreBatch(current, now, 7, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := q.Ready(a, later, 3)
	if err != nil || len(rows) != 1 || rows[0].Nonce != 1 || rows[0].TransactionNonce != nil || !rows[0].ReadyAt(now) {
		t.Fatal("stale domain should retain only its outstanding message", rows, err)
	}
	if err := q.RetryBatch(7, later); err != nil {
		t.Fatal(err)
	}
	if err := q.RestoreBatch(current, now, 7, nil); err != nil {
		t.Fatal(err)
	}
	for _, item := range current {
		if item.Domain != b || item.Due.ReadyAt(now) || !item.Due.ReadyAt(later) || item.Due.Failures != 1 {
			t.Fatal("matching journal bypassed retry backoff", item)
		}
	}
}

func TestRestoreBatchChecksLiveRows(t *testing.T) {
	start := time.Unix(100, 0)
	later := start.Add(time.Second)
	other := uint64(8)
	for _, tc := range []struct {
		name   string
		member int
		at     *time.Time
		owner  *uint64
	}{
		{"moved", 0, &later, nil},
		{"removed", 1, nil, nil},
		{"unbound", 1, &start, nil},
		{"reassigned", 1, &start, &other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := txmanager.Domain{Genesis: common.Hash{1}, ChainID: big.NewInt(1), Sender: common.Address{9}}
			q, err := OpenQueue(t.TempDir(), account)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = q.Close() }()
			domain := common.Hash{2}
			positions := []Reservation{{Domain: domain}, {Domain: domain, Due: Due{Nonce: 1}}}
			stored := slices.Clone(positions)
			if err := q.Reserve(stored, start, 7); err != nil {
				t.Fatal(err)
			}
			if err := q.Update(domain, stored[tc.member].Due, tc.at, tc.owner, nil); err != nil {
				t.Fatal(err)
			}
			restoreAt := later.Add(500 * time.Millisecond)
			if tc.owner != nil {
				if err := q.RestoreBatch(positions, restoreAt, 7, nil); !errors.Is(err, txmanager.ErrBusy) {
					t.Fatal("overwrote later owner", err)
				}
				rows, e := q.Ready(domain, start, 2)
				if e != nil || len(rows) != 2 || rows[tc.member].TransactionNonce == nil || *rows[tc.member].TransactionNonce != other {
					t.Fatal("changed later reservation", rows, e)
				}
				if err := q.Update(domain, rows[tc.member], tc.at, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := q.RestoreBatch(positions, restoreAt, 7, nil); err != nil {
				t.Fatal(err)
			}
			for _, item := range positions {
				if item.Due.ReadyAt(later) || !item.Due.ReadyAt(restoreAt) || item.Due.TransactionNonce == nil || *item.Due.TransactionNonce != 7 {
					t.Errorf("stale batch reused: %+v", item.Due)
				}
			}
			// Rebroadcast replaces the restored due keys with the next retry.
			retry := later.Add(time.Second)
			if err := q.Reserve(positions, retry, 7); err != nil {
				t.Fatal(err)
			}
			rows, err := q.Ready(domain, retry, 3)
			if err != nil || len(rows) != 2 {
				t.Fatal("unexpected rows after rebroadcast", rows, err)
			}
			for i, row := range rows {
				if row.Nonce != uint64(i) || row.TransactionNonce == nil || *row.TransactionNonce != 7 {
					t.Fatal("lost batch reservation", rows)
				}
			}
		})
	}
}
