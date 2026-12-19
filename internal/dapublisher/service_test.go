package dapublisher

import (
	"encoding/json"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/txmanager"
)

func TestQueuedPositionIdentity(t *testing.T) {
	dir := t.TempDir()
	c := Configuration{TaskDirectory: filepath.Join(dir, "inbox"), Network: "approved", Route: "settlement", Domain: txmanager.Domain{Genesis: common.Hash{1}, ChainID: big.NewInt(11), Sender: common.Address{1}, AllowReorg: true}}
	task := Task{BatchID: common.Hash{9}, Index: 2}
	file := filepath.Join(dir, "account.json")
	for _, tc := range []struct {
		route string
		ok    bool
	}{{"settlement", true}, {"settlement", true}, {"other", false}} {
		c.Route = tc.route
		b, e := json.Marshal(c)
		if e != nil {
			t.Fatal(e)
		}
		if err := os.WriteFile(file, b, 0600); err != nil {
			t.Fatal(err)
		}
		if err := Enqueue(io.Discard, file, task); (err == nil) != tc.ok {
			t.Fatal(tc, err)
		}
	}
	if e := Enqueue(io.Discard, file, Task{BatchID: task.BatchID, Index: da.MaxBatchBlobs}); e == nil {
		t.Fatal("out of range position accepted")
	}
	entries, e := os.ReadDir(c.TaskDirectory)
	if e != nil || len(entries) != 1 {
		t.Fatal("duplicate work", entries, e)
	}
	b, e := os.ReadFile(filepath.Join(c.TaskDirectory, entries[0].Name()))
	var got envelope
	if e != nil || json.Unmarshal(b, &got) != nil || got.Task != task || got.Route != "settlement" {
		t.Fatal("changed queued identity", e)
	}
	a := account{Configuration: c}
	a.Route = got.Route
	a.permit = filepath.Join(dir, "revoked.json")
	if e := a.ingest(t.Context()); e == nil || a.intake.State != "waiting" {
		t.Fatal("consumed task before approval", e)
	}
	a.Route = "other"
	if e := a.ingest(t.Context()); e == nil || a.intake.State != "rejected" {
		t.Fatal("conflicting target accepted", e)
	}
	if _, e := os.Stat(filepath.Join(c.TaskDirectory, entries[0].Name()+".rejected")); e != nil {
		t.Fatal(e)
	}
}

func TestQueuedPermissionRange(t *testing.T) {
	dir := t.TempDir()
	server := rpc.NewServer()
	defer server.Stop()
	backend := &versionReceiptRPC{}
	if err := server.RegisterName("eth", backend); err != nil {
		t.Fatal(err)
	}
	client := ethclient.NewClient(rpc.DialInProc(server))
	defer client.Close()
	h := backend.GetBlockByNumber("latest", false)
	domain := txmanager.Domain{Genesis: h.Hash(), Sender: common.Address{1}, ChainID: big.NewInt(777), AllowReorg: true}
	if err := txmanager.Initialize(t.Context(), dir, domain, client, txmanager.View{Block: h}); err != nil {
		t.Fatal(err)
	}
	m, err := txmanager.Open(dir, domain, client, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	zero := new(big.Int)
	cfg := Configuration{Network: "approved", Route: "route", Domain: domain, TaskDirectory: filepath.Join(dir, "queue"), DailyBudgetWei: zero, MinBalanceWei: zero}
	a := account{Configuration: cfg, manager: m, permit: filepath.Join(dir, "permit")}
	write := func(path string, value []byte, e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
		if err := os.WriteFile(path, value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "config")
	data, err := json.Marshal(cfg)
	write(file, data, err)
	for i := range uint32(2) {
		if err = Enqueue(io.Discard, file, Task{BatchID: common.Hash{1}, Index: i}); err != nil {
			t.Fatal(err)
		}
	}
	queue, err := os.Open(cfg.TaskDirectory)
	if err != nil {
		t.Fatal(err)
	}
	names, err := queue.Readdirnames(2)
	_ = queue.Close()
	if err != nil || len(names) != 2 {
		t.Fatal(names, err)
	}
	var second envelope
	raw, err := os.ReadFile(filepath.Join(cfg.TaskDirectory, names[1]))
	if err != nil || json.Unmarshal(raw, &second) != nil {
		t.Fatal(err)
	}
	p := Permission{FirstIndex: &second.Index, LastIndex: &second.Index, Expires: time.Now().Add(time.Hour), Authorization: common.Hash{1}, GasLimit: 1, FeeCapWei: zero, TipCapWei: zero, BlobFeeCapWei: zero, MaxNetworkFeeWei: zero, CumulativeBudgetWei: zero}
	data, err = json.Marshal(p)
	write(a.permit, data, err)
	if err = a.ingest(t.Context()); err != nil || a.intake.State != "accepted" || a.intake.Task != second.Task {
		t.Fatal("blocked authorized work", err)
	}
	if err = a.ingest(t.Context()); err == nil || a.intake.State != "waiting" || a.intake.Index == second.Index {
		t.Fatal("lost outstanding task", err)
	}
}
