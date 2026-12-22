package publication

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/l1source"
)

func TestFrozenPublicationRecovery(t *testing.T) {
	dir := t.TempDir()
	open := func() *pebble.DB {
		db, err := pebble.Open(dir, &pebble.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	task := func(n byte) Task {
		return Task{Manifest: Manifest{RootRef: common.Hash{n}, RootIdentity: common.Hash{n}, Count: uint64(n)}, Stage: "objects"}
	}
	start := time.Unix(1, 0)
	offer := func(n byte, elapsed time.Duration) {
		if err := Observe(db, task(n), start.Add(elapsed), time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	offer(1, 0)
	offer(2, 55*time.Second)
	_ = db.Close()
	db = open()
	defer func() { _ = db.Close() }()
	var attempted []byte
	fail := true
	run := func(ctx context.Context, t Task) error {
		n := t.Manifest.RootRef[0]
		attempted = append(attempted, n)
		if fail && n == 2 {
			return errors.New("unavailable store")
		}
		return nil
	}
	if err := drain(t.Context(), db, start.Add(time.Minute-time.Nanosecond), run); err != nil || len(attempted) != 0 {
		t.Fatal(attempted, err)
	}
	offer(3, time.Minute)
	if err := drain(t.Context(), db, start.Add(time.Minute), run); err == nil || len(attempted) != 1 || attempted[0] != 2 {
		t.Fatal(attempted, err)
	}
	other := task(4)
	other.Manifest.Tree = common.Hash{5}
	other.FinalEpoch = true
	if err := Observe(db, other, start, time.Minute); err != nil {
		t.Fatal(err)
	}
	calls := 0
	err := drain(t.Context(), db, start.Add(time.Minute), func(context.Context, Task) error {
		calls++
		return l1source.ErrFinalityConflict
	})
	if !errors.Is(err, l1source.ErrFinalityConflict) || calls != 1 {
		t.Fatal("continued publication after finality conflict", calls, err)
	}
	if err := drain(t.Context(), db, start.Add(time.Minute), run); err == nil {
		t.Fatal("lost failed task")
	}
	if _, ok, err := taskValue[Task](db, completedKey(other)); err != nil || !ok {
		t.Fatal("independent final epoch blocked", err)
	}
	fail = false
	if err := drain(t.Context(), db, start.Add(2*time.Minute), run); err != nil {
		t.Fatal(err)
	}
	offer(2, 3*time.Minute)
	n := len(attempted)
	if err := drain(t.Context(), db, start.Add(4*time.Minute), run); err != nil || len(attempted) != n {
		t.Fatal("replayed completed task", err)
	}
}

func TestCollectPreservesAlternateEvidence(t *testing.T) {
	db, err := pebble.Open(t.TempDir(), &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	now := time.Unix(5, 0)
	m := Manifest{Count: 1, RootIdentity: common.Hash{7}}
	for _, ref := range []byte{1, 2} {
		m.RootRef = common.Hash{ref}
		if err := Observe(db, Task{Manifest: m, Stage: "evidence"}, now, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[common.Hash]bool{}
	if err := drain(t.Context(), db, now.Add(time.Minute), func(_ context.Context, task Task) error { seen[task.Manifest.RootRef] = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if !seen[common.Hash{1}] || !seen[common.Hash{2}] {
		t.Fatal(seen)
	}
}

func TestOneShotPublicationFreezesBeforeFirstWrite(t *testing.T) {
	dir := t.TempDir()
	db, err := pebble.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	task := Task{Manifest: Manifest{RootRef: common.Hash{4}, Count: 5}, Height: 9, Stage: "frozen"}
	stop := errors.New("process exited after sending PUT")
	err = commitPublication(db, task, func() error {
		frozen, ok, err := taskValue[Task](db, jobKey(task))
		if err != nil || !ok || frozen != task {
			t.Fatal(frozen, ok, err)
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = pebble.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	wrong := task
	wrong.Height++
	if err := (Publisher{Ledger: db}).PublishPermanent(t.Context(), "", wrong); err == nil {
		t.Fatal("overwrote uncertain PUT")
	}
	if err = drain(t.Context(), db, time.Now(), func(_ context.Context, got Task) error {
		if got != task {
			t.Fatal(got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := taskValue[Task](db, completedKey(task)); err != nil || !ok {
		t.Fatal(err)
	}
}

func TestPromotionAfterRestart(t *testing.T) {
	dir := t.TempDir()
	open := func() *pebble.DB {
		db, err := pebble.Open(dir, &pebble.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	defer func() { _ = db.Close() }()
	now := time.Unix(100, 0)
	a := Task{Height: 10, Stage: "objects", FinalEpoch: true, Manifest: Manifest{Count: 1, RootIdentity: common.Hash{1}, RootRef: common.Hash{2}}}
	b := a
	b.Height, b.Manifest.RootRef = 11, common.Hash{3}
	if err := Observe(db, a, now, 0); err != nil {
		t.Fatal(err)
	}
	intent := liveIntent{Task: b, Accepted: common.Hash{4}}
	if err := intent.save(db); err != nil {
		t.Fatal(err)
	}
	drain := func(want Task) {
		t.Helper()
		if err := PromoteLive(db); err != nil {
			t.Fatal(err)
		}
		var published []Task
		if err := drain(t.Context(), db, now, func(_ context.Context, task Task) error {
			published = append(published, task)
			return nil
		}); err != nil || len(published) != 1 || published[0] != want {
			t.Fatal("unexpected archive tasks", published, err)
		}
	}
	drain(a)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	if err := db.Set(NativeHeightKey(b.Height), intent.Accepted[:], pebble.Sync); err != nil {
		t.Fatal(err)
	}
	drain(b)
}
