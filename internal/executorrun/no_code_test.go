package executorrun

import (
	"bytes"
	"context"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txmanager"
)

// Only the same block's Dispatcher view calls and code reads are available.
type noCodeRPC struct {
	head               common.Hash
	target, delegate   common.Address
	code, delegateCode hexutil.Bytes
	paused, failRead   bool
	disabled           bool
}

func (r *noCodeRPC) Call(_ context.Context, call struct{ Input hexutil.Bytes }, block rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if block.BlockHash == nil || *block.BlockHash != r.head {
		return nil, errors.New("unpinned dispatcher read")
	}
	var word common.Hash
	switch {
	case bytes.Equal(call.Input, crypto.Keccak256([]byte("paused()"))[:4]):
		if r.paused {
			word[31] = 1
		}
	case bytes.HasPrefix(call.Input, crypto.Keccak256([]byte("result(bytes32)"))[:4]):
		if r.disabled {
			word[31] = 4
		}
		return append(word[:], make([]byte, 32)...), nil
	case bytes.Equal(call.Input, append(crypto.Keccak256([]byte("isExecutableTarget(address)"))[:4], common.LeftPadBytes(r.target[:], 32)...)):
		if r.failRead {
			return nil, errors.New("target read unavailable")
		}
		if len(r.code) > 0 && (!bytes.HasPrefix(r.code, []byte{0xef, 1, 0}) || len(r.delegateCode) > 0) {
			word[31] = 1
		}
	default:
		return nil, errors.New("unexpected dispatcher call")
	}
	return word[:], nil
}

func TestNoCodeWaitPolicy(t *testing.T) {
	ctx := t.Context()
	domain := common.Hash{1}
	msg := bridge.Message{MessageType: bridge.GenericCallKind, ID: common.Hash{2}, GenericTarget: common.Address{3}}
	backend := &noCodeRPC{target: msg.GenericTarget, delegate: common.Address{4}}
	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("eth", backend); err != nil {
		t.Fatal(err)
	}
	client := ethclient.NewClient(rpc.DialInProc(server))
	defer client.Close()
	dir := t.TempDir()
	account := txmanager.Domain{Genesis: common.Hash{1}, ChainID: big.NewInt(1), Sender: common.Address{1}}
	open := func() *scheduler.Queue {
		q, err := scheduler.OpenQueue(dir, account)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	round := scanRound{worker: &worker{client: client, cfg: scheduler.Configuration{Indexed: &scheduler.IndexConfig{}}}, queue: open()}
	defer func() { _ = round.queue.Close() }()
	now := time.Unix(1000, 0)
	if err := round.queue.Discover(domain, 1, 1, now); err != nil {
		t.Fatal(err)
	}
	wait := uint32(10)
	for _, step := range []struct {
		name                                   string
		blockTime                              uint64
		code                                   hexutil.Bytes
		delegateCode                           hexutil.Bytes
		paused, rpcFailure, reserved, disabled bool
		wait                                   *uint32
		wantReady, observe, stop               bool
	}{
		{name: "omitted duration", blockTime: 10},
		{name: "disabled", blockTime: 15, wait: &wait, disabled: true},
		{name: "paused", blockTime: 20, wait: &wait, paused: true},
		{name: "failed RPC", blockTime: 30, wait: &wait, rpcFailure: true},
		{name: "reserved", blockTime: 40, wait: &wait, reserved: true},
		{name: "only EIP-7702 redirects the code check", blockTime: 45, wait: &wait, code: types.AddressToEIP7851Delegation(backend.delegate), wantReady: true},
		{name: "first empty delegate", blockTime: 50, wait: &wait, code: types.AddressToEIP7702Delegation(backend.delegate), observe: true},
		{name: "before cutoff after restart", blockTime: 59, wait: &wait, observe: true},
		{name: "delegate deployed at cutoff", blockTime: 60, wait: &wait, code: types.AddressToEIP7702Delegation(backend.delegate), delegateCode: []byte{0}, wantReady: true},
		{name: "still empty at cutoff", blockTime: 60, wait: &wait, observe: true, stop: true},
	} {
		t.Log(step.name)
		round.cfg.Indexed.NoCodeWaitSeconds = step.wait
		backend.disabled = step.disabled
		backend.code, backend.delegateCode, backend.paused, backend.failRead = step.code, step.delegateCode, step.paused, step.rpcFailure
		round.view.Block = &types.Header{Number: big.NewInt(1), Time: step.blockTime}
		backend.head = round.view.Block.Hash()
		now = now.Add(time.Second)
		round.retry = now.Add(time.Second)
		rows, err := round.queue.Ready(domain, now, 1)
		if err != nil || len(rows) != 1 {
			t.Fatal(rows, err)
		}
		item := rows[0]
		if step.reserved {
			item.TransactionNonce = new(uint64)
		}
		err = round.messageReady(ctx, round.view, msg)
		if errors.Is(err, errDisabled) != step.disabled || (err == nil) != step.wantReady || (errors.Is(err, errNoExecutableTarget) && round.waitForTarget(item)) != step.observe {
			t.Fatal("unexpected scheduling decision", err)
		}
		if step.observe {
			if err = round.deferNoCode(domain, item, msg.ID); err != nil {
				t.Fatal(err)
			}
		}
		_ = round.queue.Close()
		round.queue = open()
		stop, err := round.queue.Stopped(msg.ID)
		if step.stop {
			if err != nil || stop.Message != msg.ID || stop.Reason != "NoExecutableTarget" || stop.FirstObserved != 50 || stop.BlockTime != 60 || stop.Block != backend.head {
				t.Fatal(stop, err)
			}
			if err = round.queue.Discover(domain, 1, 1, now); err != nil {
				t.Fatal(err)
			}
			rows, err = round.queue.Ready(domain, round.retry, 1)
			if err != nil || len(rows) != 0 {
				t.Fatal("retired row reappeared", rows, err)
			}
		} else if !errors.Is(err, pebble.ErrNotFound) {
			t.Fatal(stop, err)
		}
	}
}

// Use archived leaves but select a source height for which the index has no root opening.
func checkMissingNoCodeProof(t *testing.T, w worker, x *indexer.Index, domain, message common.Hash) {
	t.Helper()
	ctx := t.Context()
	root, _, err := x.EpochAt(domain, 0, math.MaxUint64)
	if err != nil {
		t.Fatal(err)
	}
	q, err := scheduler.OpenQueue(t.TempDir(), w.cfg.Domain)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	w.cfg.Indexed = &scheduler.IndexConfig{NoCodeWaitSeconds: new(uint32)}
	_, view, err := w.head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	manager, err := txmanager.Open(w.cfg.JournalRoot, w.cfg.Domain, metisFeeChain{w.client}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()
	round := scanRound{worker: &w, manager: manager, index: x, queue: q, view: view, number: math.MaxUint64, retry: now.Add(time.Second)}
	if err = q.Discover(domain, 1, 1, now); err != nil {
		t.Fatal(err)
	}
	rows, err := q.Ready(domain, now, 1)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	jobs := []candidate{{item: rows[0], source: w.cfg.Source, root: root}}
	members, err := round.readyBatch(ctx, jobs, 2)
	if err != nil || len(members) != 0 || jobs[0].deferred {
		t.Fatal("missing proof altered batch eligibility", members, err)
	}
	sent, err := round.process(ctx, jobs[0])
	if sent || err != nil {
		t.Fatal("missing proof submitted single", sent, err)
	}
	if _, err := q.Stopped(message); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("missing proof produced a local stop", err)
	}
	rows, err = q.Ready(domain, round.retry, 1)
	if err != nil || len(rows) != 1 || rows[0].At != uint64(round.retry.UnixMilli()) {
		t.Fatal("missing proof lost scheduled retry", rows, err)
	}
}
