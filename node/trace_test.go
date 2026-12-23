package node

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

func TestTraceBlockHashHistory(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	n := installed(t, t.TempDir(), img)
	t.Cleanup(func() { _ = n.Close() })
	validator := validatorSigner(t, t.TempDir(), 1)
	sequencer := sequencerSigner(t, t.TempDir(), 2)
	t.Cleanup(func() { _ = errors.Join(validator.Close(), sequencer.Close()) })
	ctx := t.Context()
	genesis := n.Head()
	clock := testClock(genesis.Time)
	install := func(txs ...[]byte) protocol.Head {
		t.Helper()
		raw, err := n.Produce(ctx, &clock, validator, sequencer, protocol.Quote{BidGwei: 1, Transactions: txs})
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Import(ctx, raw); err != nil {
			t.Fatal(err)
		}
		return n.Head()
	}
	first := install()
	install()
	install()

	// Return the genesis hash, preceded by a STOP byte so the init code also
	// represents a valid deployment regardless of the hash prefix.
	init := binary.BigEndian.AppendUint64([]byte{0x67}, genesis.E) // PUSH8 <height>
	init = append(init, 0x40, 0x60, 0x01, 0x52, 0x60, 0x21, 0x5f, 0xf3)
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	from := crypto.PubkeyToAddress(key.PublicKey)
	parent := n.CurrentHeader()
	db, err := n.ExecutionChain().StateAt(parent.Root, parent.Number, parent.Time)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := types.SignNewTx(key, types.LatestSigner(img.Execution.Config), &types.DynamicFeeTx{
		ChainID: img.Execution.Config.ChainID, Nonce: db.GetNonce(from), Data: init, Gas: 5_000_000,
		GasTipCap: big.NewInt(3), GasFeeCap: big.NewInt(2_000_000_000),
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	head := install(raw)
	pool, err := txpool.New(n.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	server, err := metisrpc.NewServer(n.InstalledView, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	client := rpc.DialInProc(server)
	t.Cleanup(client.Close)

	cfg := map[string]string{"tracer": "callTracer"}
	type frame struct{ Output hexutil.Bytes }
	var single, call frame
	var block []struct{ Result frame }
	want := append([]byte{0}, genesis.ExecutionHash[:]...)
	if err := client.CallContext(ctx, &single, "debug_traceTransaction", tx.Hash(), cfg); err != nil || !bytes.Equal(single.Output, want) {
		t.Fatalf("single trace ancestor: %x (%v)", single.Output, err)
	}
	if err := client.CallContext(ctx, &block, "debug_traceBlockByHash", head.ExecutionHash, cfg); err != nil || len(block) != 1 || !bytes.Equal(block[0].Result.Output, want) {
		t.Fatalf("block trace ancestor: %+v (%v)", block, err)
	}
	args := map[string]hexutil.Bytes{"data": init}
	if err := client.CallContext(ctx, &call, "debug_traceCall", args, head.ExecutionHash, cfg); err != nil || !bytes.Equal(call.Output, want) {
		t.Fatalf("simulation ancestor: %x (%v)", call.Output, err)
	}

	// The missing header is only needed by BLOCKHASH, beyond the headers
	// required to open the execution parent and reconstruct the L1 projection.
	rawdb.DeleteHeader(n.el, first.ExecutionHash, first.E)
	for _, q := range []struct {
		method string
		params []any
	}{
		{"debug_traceTransaction", []any{tx.Hash(), cfg}},
		{"debug_traceBlockByHash", []any{head.ExecutionHash, cfg}},
		{"debug_traceCall", []any{args, head.ExecutionHash, cfg}},
	} {
		var result any
		err := client.CallContext(ctx, &result, q.method, q.params...)
		if err == nil || err.Error() != "BLOCKHASH ancestor unavailable at execution height 0" {
			t.Fatalf("%s with absent ancestor: %v (%v)", q.method, result, err)
		}
	}
}

func TestNormalEnvironment(t *testing.T) {
	t.Parallel()
	checkNormalEnvironment(t, newRequestNodes(t, testgenesis.Approved(t)))
}

func checkNormalEnvironment(t *testing.T, f *requestHistory) {
	t.Helper()
	client := f.rpcClient()
	ctx := t.Context()
	open, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	// Return PREVRANDAO as a word. Nonzero takes the reverting branch.
	probe := common.FromHex("4480156009575f5ffd5b60015f555f5260205ff3")
	tx := f.resourceTx(0, 500000, nil, probe)
	input := protocol.Quote{BidGwei: 1, Transactions: [][]byte{tx}}
	parent := f.el()
	var hashes [2]common.Hash
	for i := range hashes {
		index := uint64(i)
		transition, err := f.n.PreExecuteNormal(ctx, &open, index, &input)
		if err != nil {
			t.Fatal(err)
		}
		block := transition.Execution.Block
		if block.Coinbase() != common.Address(f.n.native.Members[index].Beneficiary) || block.MixDigest() != (common.Hash{}) || transition.Execution.Receipts[0].Status != 1 {
			t.Fatal("wrong execution environment")
		}
		// resourceTx pays one Wei per unit of gas from a third account.
		for _, member := range []uint64{0, 1} {
			payout := common.Address(f.n.native.Members[member].Beneficiary)
			want := parent.GetBalance(payout).ToBig()
			if member == index {
				want.Add(want, new(big.Int).SetUint64(transition.Execution.Receipts[0].GasUsed+params.GWei))
			}
			if got := candidateState(t, f.n, transition.Execution).GetBalance(payout).ToBig(); got.Cmp(want) != 0 {
				t.Fatalf("bidder %d, payout %d: balance %v, want %v", index, member, got, want)
			}
		}
		hashes[i] = block.Hash()
	}
	if hashes[0] == hashes[1] {
		t.Fatal("two distinct payouts produced the same block")
	}
	if _, _, err := f.n.round().CandidateHeaders(open, 3); err == nil {
		t.Fatal("unknown sequencer")
	}
	// The authenticated parent and member, not the supplied hash, select the payout.
	_, correct, err := f.n.round().CandidateHeaders(open, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*types.Header){
		func(h *types.Header) { h.Coinbase = common.Address(f.n.native.Members[1].Beneficiary) },
		func(h *types.Header) { h.MixDigest[31] = 1 },
	} {
		bad := types.CopyHeader(correct)
		change(bad)
		frozen := f.n.frozenExecution()
		if _, err := f.n.round().BeginNormal(t.Context(), &frozen, bad, open.Height, consensus.FixedBid(0, 1)); err == nil {
			t.Fatalf("accepted wrong header %s", bad.Hash())
		}
	}
	wrong := open
	wrong.Parent.ConsensusRoot[0] ^= 1
	if _, _, err := f.n.round().CandidateHeaders(wrong, 1); err == nil {
		t.Fatal("accepted wrong parent root")
	}
	a := common.Address(f.n.native.Members[0].Beneficiary)
	b := common.Address(f.n.native.Members[1].Beneficiary)
	pool, err := txpool.New(f.replica.InstalledView, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	estimateFor := func(address common.Address) {
		t.Helper()
		// Only the expected parent payout reaches STOP.
		code := append([]byte{0x41, 0x73}, address.Bytes()...)
		code = append(code, 0x14, 0x60, 0x1d, 0x57, 0x5f, 0x5f, 0xfd, 0x5b, 0)
		if _, _, err := pool.Estimate(ctx, f.replica.InstalledView(), fixtureAddress(f.other), f.resourceTx(0, 500000, nil, code), f.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	estimateFor(a)
	f.normal(tx)
	probeAddress := crypto.CreateAddress(fixtureAddress(f.other), 0)
	if f.el().GetState(probeAddress, common.Hash{}) != (common.Hash{31: 1}) {
		t.Fatal("PREVRANDAO transaction did not store the success marker")
	}
	if f.replica.Head().ExecutionHash != hashes[0] {
		t.Fatal("winner differs from pre-execution")
	}
	f.nonce[3]++
	f.normal(f.tx(3, f.n.frozen.Hub, 0, "configurePayout", uint64(0), b))
	prior := f.replica.CurrentHeader()
	estimateFor(b)
	shared, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.n.auction().SignBid(ctx, &f.clock, f.other, &protocol.AuctionRecord{Open: shared}, 0, protocol.Quote{BidGwei: 1}); err == nil || err.Error() != "wrong sequencer signer" {
		t.Fatalf("shared payout authorized wrong signer: %v", err)
	}
	f.normal()
	if prior.Coinbase != a || f.replica.CurrentHeader().Coinbase != b {
		t.Fatal("payout did not switch at H+1")
	}
	for _, q := range []struct {
		method string
		ref    any
		want   common.Address
	}{
		{"eth_getBlockByNumber", hexutil.EncodeBig(prior.Number), a},
		{"eth_getBlockByHash", prior.Hash(), a},
		{"eth_getBlockByNumber", "latest", b},
	} {
		var header struct {
			Miner   common.Address
			MixHash string
		}
		if err := client.CallContext(ctx, &header, q.method, q.ref, false); err != nil || header.Miner != q.want || header.MixHash != (common.Hash{}).Hex() {
			t.Fatalf("block %+v: %+v %v", q, header, err)
		}
	}
	for _, tc := range []struct {
		data []byte
		ref  any
		want common.Hash
	}{
		{probe, "latest", common.Hash{}},
		{common.FromHex("4160005260206000f3"), prior.Hash(), common.BytesToHash(a.Bytes())},
		{common.FromHex("4160005260206000f3"), "latest", common.BytesToHash(b.Bytes())},
	} {
		args := map[string]hexutil.Bytes{"data": tc.data}
		var out hexutil.Bytes
		if err := client.CallContext(ctx, &out, "eth_call", args, tc.ref); err != nil || !bytes.Equal(out, tc.want[:]) {
			t.Fatalf("call %x: %v", out, err)
		}
		var gas hexutil.Uint64
		if err := client.CallContext(ctx, &gas, "eth_estimateGas", args, tc.ref); err != nil || gas == 0 {
			t.Fatalf("estimate %d: %v", gas, err)
		}
		var trace struct{ Output hexutil.Bytes }
		if err := client.CallContext(ctx, &trace, "debug_traceCall", args, tc.ref, map[string]string{"tracer": "callTracer"}); err != nil || !bytes.Equal(trace.Output, tc.want[:]) {
			t.Fatalf("trace %x: %v", trace.Output, err)
		}
	}
}

func TestQueuedPayout(t *testing.T) {
	t.Parallel()
	f := newRequestNodes(t, testgenesis.Approved(t))
	hub := f.n.frozen.Hub
	a := common.Address(f.n.native.Members[0].Beneficiary)
	// The payout contract writes slot zero if the protocol invokes its code.
	b := crypto.CreateAddress(fixtureAddress(f.other), 0)
	f.normal(f.resourceTx(0, 500000, nil, common.FromHex("6460015f55005f526005601bf3")))
	f.nonce[3]++
	if !bytes.Equal(f.el().GetCode(b), common.FromHex("60015f5500")) {
		t.Fatal("missing payout contract")
	}
	admin, _ := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	txs := [][]byte{f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, "")}
	for range protocol.MaxRequestPrefix {
		txs = append(txs, f.tx(4, hub, 0, "proposeAuctionParameters", hubAuctionParameters{1000, 200, 100, 10000, 2000}))
	}
	f.normal(append(txs, f.tx(3, hub, 0, "configurePayout", uint64(0), b))...)
	if f.replica.CurrentHeader().Coinbase != a || f.replica.native.ConsumedSequence != protocol.MaxRequestPrefix || common.Address(f.replica.native.Members[0].Beneficiary) != a {
		t.Fatal("queued payout took effect before consumption")
	}
	f.normal()
	if f.replica.CurrentHeader().Coinbase != a || common.Address(f.replica.native.Members[0].Beneficiary) != b {
		t.Fatal("payout must take effect after the consuming block")
	}
	dir := t.TempDir()
	copyNode := installed(t, dir, f.n.image)
	for _, step := range f.steps {
		if err := copyNode.Import(t.Context(), step.Record); err != nil {
			t.Fatal(err)
		}
	}
	if err := copyNode.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := OpenNode(dir, f.n.image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := restarted.Close(); err != nil {
			t.Error(err)
		}
	}()
	f.normal(f.tx(3, a, 1, ""))
	if err := restarted.Import(t.Context(), f.steps[len(f.steps)-1].Record); err != nil || restarted.Head() != f.replica.Head() {
		t.Fatalf("restart changed payout replay: %v", err)
	}
	db := f.el()
	if restarted.CurrentHeader().Coinbase != b || db.GetBalance(b).IsZero() || db.GetState(b, common.Hash{}) != (common.Hash{}) {
		t.Fatal("next block must credit the contract without invoking it")
	}
}
