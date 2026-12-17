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

// Reopen just the synced bytes at each WAL boundary during finalization.
// A crash must never leave a stale task outside the watch rotation.
func TestTrackedTaskCrash(t *testing.T) {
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
	const key = "publication/position"
	check(m.SaveTrackedTask(key, []byte("pending"), true))
	mu.Lock()
	cuts = nil
	mu.Unlock()
	check(m.SaveTrackedTask(key, []byte("final"), false))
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
		task, err := recovered.Task(key)
		check(err)
		watch, err := recovered.NextTask("")
		check(err)
		check(recovered.Close())
		if i == len(snapshots)-1 {
			if string(task) != "final" || watch != "" {
				t.Fatal("lost final observation", string(task), watch)
			}
		} else if string(task) != "pending" || watch != key {
			t.Fatal("partial finalization", string(task), watch)
		}
	}
}
