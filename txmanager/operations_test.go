package txmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestManualOperationRecovery(t *testing.T) {
	d := Domain{GenesisHeight: 40, Genesis: common.Hash{1}, ChainID: big.NewInt(9), Sender: common.Address{2}, FirstNonce: 7}
	dir := t.TempDir()
	if m, e := ReadOnly(dir, d); e == nil {
		_ = m.Close()
		t.Fatal("missing journal opened")
	}
	if _, e := os.Stat(filepath.Join(d.Directory(dir), "CURRENT")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("unexpected journal", e)
	}
	if err := createJournal(dir, d); err != nil {
		t.Fatal(err)
	}
	open := func() *Manager {
		m, e := Open(dir, d, feeCut{}, nil, nil)
		if e != nil {
			t.Fatal(e)
		}
		return m
	}
	m := open()
	op := Operation{Action: "reconcile", Apply: true, ID: "same", Nonce: 7}
	var out bytes.Buffer
	calls := 0
	run := func(w io.Writer) error { calls++; return json.NewEncoder(w).Encode(7) }
	if err := m.Apply(op, common.Hash{}, &out, run); err != nil {
		t.Fatal(err)
	}
	op.ID = "interrupted"
	if ok, err := m.Claim(op, common.Hash{}); err != nil || !ok {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = open()
	defer func() { _ = m.Close() }()
	for _, test := range []struct{ id, expected string }{{"same", "7\n"}, {"interrupted", `"pending"`}} {
		op.ID = test.id
		out.Reset()
		if e := m.Apply(op, common.Hash{}, &out, run); e != nil || calls != 1 || !strings.Contains(out.String(), test.expected) {
			t.Fatal(test, out.String(), calls, e)
		}
	}
	op.Nonce++
	if err := m.Apply(op, common.Hash{}, &out, run); err == nil || calls != 1 {
		t.Fatal("operation binding changed")
	}
}

func TestPublicVersionRedaction(t *testing.T) {
	r := Record{Versions: []Version{{Raw: []byte("raw-transaction"), Unsigned: []byte("signing-preimage"), KeyID: "key-material", Hash: common.Hash{4}}}}
	b, e := json.Marshal(r.Public())
	if e != nil {
		t.Fatal(e)
	}
	for _, field := range []string{"Raw", "Unsigned", "KeyID", "Sidecar", "key-material", "Digest"} {
		if bytes.Contains(b, []byte(field)) {
			t.Fatal(field)
		}
	}
	if !bytes.Contains(b, []byte(r.Versions[0].Hash.Hex())) {
		t.Fatal("missing public hash")
	}
}

type absentPublication struct{ feeCut }

func (absentPublication) TransactionByHash(context.Context, common.Hash) (*types.Transaction, bool, error) {
	return nil, false, ethereum.NotFound
}

func TestRetirementAfterExternalReorg(t *testing.T) {
	local := common.Hash{1}
	r := Record{Intent: Intent{Publication: &Publication{}}, Versions: []Version{{Hash: local, Raw: []byte{1}, SigningAttempts: 1}}, PastInclusions: []Inclusion{{External: true, Hash: common.Hash{2}}}}
	check := func() error { return r.checkUnexposed(t.Context(), absentPublication{}, common.Hash{3}) }
	if err := check(); err != nil {
		t.Fatal(err)
	}
	r.PastInclusions = append(r.PastInclusions, Inclusion{Hash: local})
	if err := check(); !errors.Is(err, ErrBusy) {
		t.Fatal("ignored prior local inclusion", err)
	}
}

// Reopen just the synced bytes at every WAL boundary through a journal operation.
func testJournalCuts(t *testing.T, prepare, apply func(*Manager) error, verify func(*Manager, bool)) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	open := func(fs vfs.FS) *Manager {
		db, err := pebble.Open("journal", &pebble.Options{FS: fs})
		check(err)
		return &Manager{db: db}
	}
	fs := vfs.NewCrashableMem()
	var mu sync.Mutex
	var cuts []*vfs.MemFS
	m := open(errorfs.Wrap(fs, errorfs.InjectorFunc(func(op errorfs.Op) error {
		if (op.Kind == errorfs.OpFileSync || op.Kind == errorfs.OpFileSyncData) && strings.HasSuffix(op.Path, ".log") {
			mu.Lock()
			cuts = append(cuts, fs.CrashClone(vfs.CrashCloneCfg{}))
			mu.Unlock()
		}
		return nil
	})))
	check(prepare(m))
	mu.Lock()
	cuts = nil
	mu.Unlock()
	check(apply(m))
	mu.Lock()
	snapshots := append(cuts, fs.CrashClone(vfs.CrashCloneCfg{}))
	cuts = nil
	mu.Unlock()
	check(m.Close())
	if len(snapshots) < 2 {
		t.Fatal("missed WAL sync")
	}
	for i, snapshot := range snapshots {
		recovered := open(snapshot)
		verify(recovered, i == len(snapshots)-1)
		check(recovered.Close())
	}
}

// A crash must never leave a stale task outside the watch rotation.
func TestTrackedTaskCrash(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const key = "publication/position"
	const second = "publication/second"
	testJournalCuts(t, func(m *Manager) error {
		return m.SaveTrackedTasks(TrackedTask{key, []byte("pending"), true}, TrackedTask{second, []byte("pending"), true})
	}, func(m *Manager) error {
		return m.SaveTrackedTasks(TrackedTask{key, []byte("final"), false}, TrackedTask{second, []byte("final"), false})
	}, func(recovered *Manager, last bool) {
		task, err := recovered.Task(key)
		check(err)
		watch, err := recovered.NextTask("")
		check(err)
		peer, err := recovered.Task(second)
		check(err)
		tracked, err := recovered.Tracked(second)
		check(err)
		if string(peer) != string(task) || tracked != (watch != "") {
			t.Fatal("split group finalization", string(task), watch, string(peer), tracked)
		}
		if last {
			if string(task) != "final" || watch != "" {
				t.Fatal("lost final observation", string(task), watch)
			}
		} else if string(task) != "pending" || watch != key {
			t.Fatal("partial finalization", string(task), watch)
		}
	})
}

func TestPublicationSourceUpgradeCrash(t *testing.T) {
	legacy, err := json.Marshal(Record{Intent: Intent{Publication: &Publication{}}, Included: &Inclusion{External: true}})
	if err != nil {
		t.Fatal(err)
	}
	var partial bool
	testJournalCuts(t, func(m *Manager) error {
		for n := range uint64(3) {
			if err := m.db.Set(nonceKey(n), legacy, pebble.Sync); err != nil {
				return err
			}
		}
		return nil
	}, func(m *Manager) error { return m.ConfigurePublication(true) }, func(m *Manager, _ bool) {
		labels := func() int {
			count := 0
			for n := range uint64(3) {
				r, e := m.Record(n)
				if e != nil {
					t.Fatal(e)
				}
				if r.PublicationSource == Explicit {
					count++
				}
			}
			return count
		}
		if n := labels(); n > 0 && n < 3 {
			partial = true
		}
		if e := m.ConfigurePublication(false); e != nil || labels() != 3 {
			t.Fatal("incomplete upgrade on restart", e)
		}
	})
	if !partial {
		t.Fatal("no durable progress before the end of the journal")
	}
}

func TestPublicationSourceUpgrade(t *testing.T) {
	db, e := pebble.Open(t.TempDir(), nil)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = db.Close() }()
	m := Manager{db: db}
	put := func(n uint64, r Record) {
		b, e := json.Marshal(r)
		if e != nil {
			t.Fatal(e)
		}
		if e = db.Set(nonceKey(n), b, pebble.Sync); e != nil {
			t.Fatal(e)
		}
	}
	legacy := Record{Intent: Intent{Publication: &Publication{}}, Included: &Inclusion{External: true}}
	put(0, legacy)
	put(1, Record{Included: &Inclusion{External: true}})
	if e = m.ConfigurePublication(true); e != nil {
		t.Fatal(e)
	}
	put(2, legacy)
	if e = m.ConfigurePublication(false); e != nil {
		t.Fatal(e)
	}
	for n, want := range []string{Explicit, "", ""} {
		r, e := m.Record(uint64(n))
		if e != nil || r.PublicationSource != want {
			t.Fatal(n, e, r.PublicationSource)
		}
	}
}
