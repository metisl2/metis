package node

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/state"
)

var blake2F = common.BytesToAddress([]byte{9})

func candidateState(t *testing.T, n *Node, c *execution.Candidate) *elstate.StateDB {
	t.Helper()
	db, err := c.StateFor(n.trie)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestMixedIntervalReadOnlyWitness(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	f := newRequestNodes(t, img)
	parent := installed(t, t.TempDir(), img)
	defer func() {
		if err := parent.Close(); err != nil {
			t.Error(err)
		}
	}()
	token := common.HexToAddress("0x420000000000000000000000000000000000000A")
	approve := crypto.Keccak256([]byte("approve(address,uint256)"))[:4]
	one := common.BigToHash(big.NewInt(1))
	data := append(append(approve, one.Bytes()...), one.Bytes()...)
	f.normal(f.resourceTx(0, 90000, &blake2F, nil), f.resourceTx(1, 25000, &token, data))
	bundle, err := f.n.ExportBundle(f.n.Head().H)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parent.ReplayBundle(t.Context(), bundle, nil, nil); err != nil {
		t.Fatal(err)
	}
	interval, err := parent.InstalledView().TransactionPrefixWitness(t.Context(), parent.CurrentHeader(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if interval.Public.Results[1].Success {
		t.Fatal("expected approval to run out of gas before writing allowance")
	}
	// The token is first read in the second transaction. Authenticate its
	// membership using only the exported nodes and the initial interval root.
	proof := memorydb.New()
	for _, node := range interval.Nodes {
		if err := proof.Put(crypto.Keccak256(node), node); err != nil {
			t.Fatal(err)
		}
	}
	account, err := trie.VerifyProof(interval.Public.PreRoot, crypto.Keccak256(token.Bytes()), proof)
	if err != nil || len(account) == 0 {
		t.Fatalf("missing read-only token account: %v", err)
	}
}

func TestFullBlockSystemWork(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	fullBlockSystemWork(t, f, nil, false)
}

func TestFullBlockStateInterval(t *testing.T) {
	t.Parallel()

	f := newRequestNodes(t, testgenesis.Approved(t))
	fullBlockSystemWork(t, f, nil, true)
}

func TestFullBlockParentOrigin(t *testing.T) {
	t.Parallel()
	dir := archivedSourceDirectory(t)
	f := newRequestNodes(t, testgenesis.ApprovedFrom(t, dir))
	history, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	setResourceSource(f, f.n.image.Anchor())
	fullBlockSystemWork(t, f, &history, false)
}

// Measure eviction with the deployed Genesis runtime and a populated execution fixture.
func TestOriginRingEvictionCost(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	f := newRequestNodes(t, img)
	testOriginRingCandidate(t, f, false)
}

// Record the native and execution effects of one NORMAL against a full ring.
// The signed setup establishes the request queue and the parent MinBond.
func TestFullOriginQueueAndMinBond(t *testing.T) {
	t.Parallel()
	dir := archivedSourceDirectory(t)
	history, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, minimum := range []uint64{150, 100} {
		t.Run(strconv.FormatUint(minimum, 10), func(t *testing.T) {
			m, err := genesis.ReadManifest(filepath.Join(dir, "manifest.json"))
			if err != nil {
				t.Fatal(err)
			}
			m.MinBondGwei, m.MaxBondGwei, m.Economics.SlashBPS = 100, 1000, 1
			for i := range m.Sequencers {
				m.LiquidGwei += m.Sequencers[i].BondGwei - 200
				m.Sequencers[i].BondGwei = 200
			}
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			image, err := genesis.Generate(dir, "../contracts/out")
			if err != nil {
				t.Fatal(err)
			}
			f := newRequestNodes(t, image)
			setResourceSource(f, f.n.image.Anchor())
			f.normal(f.creationTransactions(14, 100)...)
			f.withReveals(f.creationReveals(1, 14))
			setMin := func(minimum uint64) []byte {
				return f.tx(4, f.n.frozen.Hub, 0, "proposeAuctionParameters", hubAuctionParameters{minimum, 200, 1, 1000, 2000})
			}
			if minimum == 100 {
				f.normal(setMin(150))
				f.normal()
			}
			for _, node := range []*Node{f.n, f.replica} {
				if err := node.StageHistory(&history); err != nil {
					t.Fatal(err)
				}
			}
			next, err := history.Successor(f.n.image.SourceAuthority(), f.n.image.Anchor())
			if err != nil {
				t.Fatal(err)
			}
			setResourceSource(f, next)
			requests := [][]byte{setMin(minimum)}
			requests = append(requests, f.fundRewards(2*protocol.MaxRequestPrefix, 1, 80_000_000)...)
			f.normal(requests...)
			if f.n.native.MinBond != minimum || f.n.source.applied == f.n.source.parentRoot || f.el().GetBalance(f.n.frozen.Escrow).CmpUint64((protocol.MaxRequestPrefix+1)*params.GWei) != 0 {
				t.Fatal("parent must have the new threshold and 17 unresolved deposits")
			}
			testOriginRingCandidate(t, f, true)
		})
	}
}

func testOriginRingCandidate(t *testing.T, f *requestHistory, combined bool) {
	t.Helper()
	n := f.n
	img := n.image
	parent := n.CurrentHeader()
	h, err := execution.NormalHeader(n.config, parent, protocol.ConsensusHeight(n.head.H), n.head.BlockID, parent.Time+1, common.Address(n.native.Members[0].Beneficiary), n.native.Execution)
	if err != nil {
		t.Fatal(err)
	}
	db, err := n.ExecutionChain().StateAt(parent.Root, parent.Number, parent.Time)
	if err != nil {
		t.Fatal(err)
	}
	frozen := n.frozenExecution()
	cfg := &runtime.Config{ChainConfig: n.config, BlockNumber: h.Number, Time: h.Time, State: db, Origin: params.SystemAddress}
	call := func(method string, args []byte) []byte {
		t.Helper()
		out, _, err := runtime.Call(frozen.Origin, append(crypto.Keccak256([]byte(method))[:4], args...), cfg)
		if err != nil {
			t.Fatal(method, err)
		}
		return out
	}
	origin := img.Anchor()
	firstID := call("identity((uint64,uint64,bytes32,bytes32,bytes32,bytes32))", img.ParentProjection(origin))
	capacity := new(big.Int).SetBytes(call("CAPACITY()", nil)).Uint64()
	for i := uint64(1); i < capacity; i++ {
		origin.Number++
		origin.Time++
		origin.Execution = crypto.Keccak256Hash(origin.Execution[:])
		origin.State = crypto.Keccak256Hash(origin.State[:])
		call("setOrigin((uint64,uint64,bytes32,bytes32,bytes32,bytes32))", img.ParentProjection(origin))
	}
	if !bytes.Equal(call("getOrigin(bytes32)", firstID), img.ParentProjection(img.Anchor())) {
		t.Fatal("oldest projection missing before eviction")
	}
	rules := n.config.Rules(h.Number, true, h.Time)
	root, err := db.Commit(rules, parent.Number.Uint64())
	if err != nil {
		t.Fatal(err)
	}
	db, err = n.ExecutionChain().StateAt(root, parent.Number, parent.Time)
	if err != nil {
		t.Fatal(err)
	}
	frozen.OriginStorageRoot = db.GetStorageRoot(frozen.Origin)
	origin.Number++
	origin.Time++
	origin.Execution = crypto.Keccak256Hash(origin.Execution[:])
	origin.State = crypto.Keccak256Hash(origin.State[:])
	if !combined {
		frozen.ParentProjection = img.ParentProjection(origin)
	}
	interval, err := execution.OriginTransition(t.Context(), n, db.Copy(), parent, h, frozen)
	if err != nil {
		t.Fatal(err)
	}
	run := func(txs types.Transactions) (*execution.Candidate, *state.BidState, error) {
		input := frozen
		native, err := n.round().BeginNormal(t.Context(), &input, h, n.head.H+1, consensus.FixedBid(0, 1))
		if err != nil {
			return nil, nil, err
		}
		result, err := execution.ExecuteNormal(t.Context(), n, parent, execution.ReplayFrom(func(common.Hash) (*elstate.StateDB, error) { return db, nil }), h, txs, input)
		return result, native, err
	}
	candidate, control, err := run(nil)
	if err != nil {
		t.Fatal(err)
	}
	controlState := candidateState(t, n, candidate)
	cfg.State = controlState
	if !bytes.Equal(call("latest()", nil), frozen.ParentProjection) || new(big.Int).SetBytes(call("latestSequence()", nil)).Uint64() < capacity-1 {
		t.Fatal("wrong projection or ring count after eviction")
	}
	_, _, err = runtime.Call(frozen.Origin, append(crypto.Keccak256([]byte("getOrigin(bytes32)"))[:4], firstID...), cfg)
	if !errors.Is(err, vm.ErrExecutionReverted) {
		t.Fatalf("evicted origin lookup: %v", err)
	}
	var txs types.Transactions
	sign := func(nonce, gas uint64) *types.Transaction {
		t.Helper()
		tx := new(types.Transaction)
		if err := tx.UnmarshalBinary(f.resourceTx(nonce, gas, &blake2F, nil)); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	for left := h.GasLimit; left > 0; {
		gas := min(left, uint64(params.MaxTxGas))
		txs = append(txs, sign(f.nonce[3]+uint64(len(txs)), gas))
		left -= gas
	}
	full, native, err := run(txs)
	if err != nil {
		t.Fatal(err)
	}
	fullState := candidateState(t, n, full)
	if full.OriginStorageRoot != candidate.OriginStorageRoot || full.Block.GasUsed() != h.GasLimit || len(full.Receipts) != len(txs) {
		t.Fatal("full user block changed origin eviction or user gas budget")
	}
	if combined {
		qualification, err := n.native.QualificationInterval(h.Time)
		if err != nil {
			t.Fatal(err)
		}
		if qualification.Public.PreRoot != qualification.Public.PostRoot || len(qualification.Witness.Registered) != 16 || len(qualification.Public.Active) != map[uint64]int{4: 2, 6: 16}[n.head.H+1] {
			t.Fatal("incorrect qualification witness", qualification.Public)
		}
		queueContext := frozen
		if _, err := n.round().BeginNormal(t.Context(), &queueContext, h, n.head.H+1, consensus.FixedBid(0, 1)); err != nil {
			t.Fatal(err)
		}
		var input protocol.CandidateInput
		for _, tx := range txs {
			raw, e := tx.MarshalBinary()
			if e != nil {
				t.Fatal(e)
			}
			input.Transactions = append(input.Transactions, raw)
		}
		raw, e := protocol.MarshalSSZ(&input)
		if e != nil {
			t.Fatal(e)
		}
		delivery, e := protocol.TakeCandidate(raw)
		if e != nil {
			t.Fatal(e)
		}
		view, e := delivery.View()
		if e != nil {
			t.Fatal(e)
		}
		queue, err := execution.QueueTransition(t.Context(), n, db.Copy(), parent, h, queueContext, view)
		if err != nil {
			t.Fatal(err)
		}
		if queue.PostRoot != full.Block.Root() {
			t.Fatal("queue transition disagrees with full block")
		}
		for _, sample := range []struct {
			name  string
			value []byte
		}{
			{"queue", mustResourceJSON(t, queue)}, {"origin", mustResourceJSON(t, interval)}, {"qualification", mustResourceJSON(t, qualification)},
		} {
			name := strconv.FormatUint(n.head.H+1, 10) + "." + sample.name + ".json"
			checkVector(t, "METIS_COMBINED_EXPORT", "origin-queue-minbond", name, sample.value)
		}
		start := n.native.ConsumedSequence
		if native.Tree.Root() != control.Tree.Root() || native.ConsumedSequence != start+protocol.MaxRequestPrefix || len(full.ExecutionRequests) != 1 || fullState.GetBalance(frozen.Escrow).CmpUint64(params.GWei) != 0 {
			t.Fatal("maximum prefix did not resolve exactly 16 deposits")
		}
		for seq := start + 1; seq <= native.ConsumedSequence; seq++ {
			r := requestAt(t, native, seq)
			if r.Status != state.Accepted || r.Kind != protocol.FundRewards || r.Amount != 1 {
				t.Fatal("incorrect deposit disposition", seq, r)
			}
		}
		// Check the actual Hub cursor and the still-pending Escrow entry at the final EL root.
		views := *cfg
		views.State = fullState.Copy()
		for _, view := range []struct {
			addr   common.Address
			method string
			args   []byte
			want   []*big.Int
		}{
			{frozen.Hub, "exported()", nil, []*big.Int{new(big.Int).SetUint64(native.ConsumedSequence)}},
			{frozen.Hub, "allocated()", nil, []*big.Int{new(big.Int).SetUint64(native.ConsumedSequence + 1)}},
			{frozen.Escrow, "deposits(uint64)", common.LeftPadBytes(new(big.Int).SetUint64(native.ConsumedSequence+1).Bytes(), 32), []*big.Int{nil, nil, big.NewInt(1), big.NewInt(1)}},
		} {
			result, _, err := runtime.Call(view.addr, append(crypto.Keccak256([]byte(view.method))[:4], view.args...), &views)
			if err != nil || len(result) != len(view.want)*32 {
				t.Fatal(view.method, err)
			}
			for i, word := range view.want {
				if word != nil && new(big.Int).SetBytes(result[i*32:(i+1)*32]).Cmp(word) != 0 {
					t.Fatalf("%s word %d", view.method, i)
				}
			}
		}
		if _, ok := native.Request(native.ConsumedSequence + 1); ok {
			t.Fatal("seventeenth request consumed")
		}
		for index := uint64(2); index < 16; index++ {
			before, after := n.native.Members[index], native.Members[index]
			if before.Exiting || after.Exiting || before.Bond != after.Bond {
				t.Fatal("missing MinBond transition", index)
			}
		}
		cfg.State = fullState
		if !bytes.Equal(call("latest()", nil), frozen.ParentProjection) {
			t.Fatal("combined candidate lost parent projection")
		}
		t.Logf("height=%d native=%x executionRoot=%s consumed=%d..%d", n.head.H+1, native.Tree.Root(), full.Block.Root(), start+1, native.ConsumedSequence)
	}
	var cumulative uint64
	for i, receipt := range full.Receipts {
		cumulative += txs[i].Gas()
		if receipt.Status != types.ReceiptStatusFailed || receipt.CumulativeGasUsed != cumulative {
			t.Fatalf("receipt %d: status %d cumulative gas %d", i, receipt.Status, receipt.CumulativeGasUsed)
		}
	}
	wantDA := new(big.Int).Mul(big.NewInt(4*128), frozen.Price.ToBig())
	wantBase := new(big.Int).Mul(new(big.Int).SetUint64(cumulative), h.BaseFee)
	for addr, want := range map[common.Address]*big.Int{frozen.OperationsVault: wantDA, frozen.Treasury: wantBase} {
		delta := new(big.Int).Sub(fullState.GetBalance(addr).ToBig(), controlState.GetBalance(addr).ToBig())
		if delta.Cmp(want) != 0 {
			t.Fatalf("fee delta at %s: got %s want %s", addr, delta, want)
		}
	}
	last := len(txs) - 1
	legal := txs[last]
	txs[last] = sign(f.nonce[3]+uint64(last), txs[last].Gas()+1)
	if _, _, err := run(txs); !errors.Is(err, core.ErrGasLimitReached) {
		t.Fatalf("one gas over user budget: %v", err)
	}
	if combined {
		txs[last] = legal
		raw := make([][]byte, len(txs))
		for i, tx := range txs {
			raw[i], err = tx.MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
		}
		f.normal(raw...)
		if f.replica.native.Tree.Root() != native.Tree.Root() || f.replica.source.applied != f.replica.source.parentRoot || f.replica.CurrentHeader().GasUsed != h.GasLimit {
			t.Fatal("signed control with authenticated source disagrees with combined candidate")
		}
	}
	t.Logf("capacity=%d execution=%d state=%d pre=%s post=%s nodes=%d", capacity, interval.Public.ExecutionGas, interval.Public.StateGas, interval.Public.PreRoot, interval.Public.PostRoot, len(interval.Nodes))
}

func mustResourceJSON[T execution.QueueInterval | execution.OriginInterval | state.QualificationInterval](t *testing.T, sample *T) []byte {
	t.Helper()
	data, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func setResourceSource(f *requestHistory, a l1source.Anchor) {
	source := archivedSource{Finalized: true, Canonical: true, ExecutionOptimistic: new(bool), ExecutionHash: a.Execution, ExecutionNumber: a.Number, BeaconRoot: a.Finality}
	fixtureFor(f.val).source, fixtureFor(f.seq).source, fixtureFor(f.other).source = source, source, source
}

func fullBlockSystemWork(t *testing.T, f *requestHistory, history *l1source.History, stateBound bool) {
	t.Helper()
	recipient := common.HexToAddress("0xc0ffee")
	f.normal(f.creationTransactions(state.PaymentLimit, 1000)...)
	f.withReveals(f.creationReveals(1, state.PaymentLimit))
	var txs [][]byte
	for i := range state.PaymentLimit {
		txs = append(txs, f.tx(byte(40+i), f.n.frozen.Hub, 0, "withdrawBond", uint64(2+i), recipient, uint64(1)))
	}
	for i := range protocol.MaxRequestPrefix {
		txs = append(txs, f.createSequencer(byte(60+i), byte(100+i), 1000)...)
	}
	f.normal(txs...)
	f.clock += 5
	// Three setup blocks have reduced the base fee before this funding batch.
	txs = f.fundRewards(protocol.MaxRequestPrefix+1, 1, 40_000_000)
	if history != nil {
		for _, n := range []*Node{f.n, f.replica} {
			if err := n.StageHistory(history); err != nil {
				t.Fatal(err)
			}
		}
		anchor, err := history.Successor(f.n.image.SourceAuthority(), f.n.image.Anchor())
		if err != nil {
			t.Fatal(err)
		}
		setResourceSource(f, anchor)
	}
	f.normal(txs...)
	f.outcome(protocol.InvalidPayload, 1, f.other)
	penalty := f.replica.native.Custody.PendingPenaltyGwei
	if penalty != 106 {
		t.Fatal("missing parent penalty")
	}
	if f.el().GetBalance(f.n.frozen.Escrow).CmpUint64((1001*protocol.MaxRequestPrefix+1)*params.GWei) != 0 {
		t.Fatal("missing pending deposits before full block")
	}

	// The consensus-only penalty inherits E and must expose the same Hub queue as H4.
	client := f.rpcClient()
	for _, height := range []uint64{4, 5} {
		var queue metisrpc.RequestQueue
		if err := client.CallContext(t.Context(), &queue, "metis_getRequestQueue", hexutil.Uint64(height)); err != nil {
			t.Fatal(err)
		}
		if queue.Head.H != height || queue.Head.E != 4 || queue.Consumed != 3*protocol.MaxRequestPrefix || queue.Exported != queue.Consumed || queue.Allocated-queue.Exported != protocol.MaxRequestPrefix+1 || queue.Hub != f.n.frozen.Hub {
			t.Fatalf("request queue at H%d: %+v", height, queue)
		}
	}

	// Empty BLAKE2F input faults immediately and burns the execution allowance.
	// Each transaction fits the fork cap, so there is no state reservoir.

	limit := f.n.CurrentHeader().GasLimit
	txs = nil
	var gasLimits []uint64
	for left := limit; left > 0; {
		gas := min(left, uint64(params.MaxTxGas))
		gasLimits = append(gasLimits, gas)
		txs = append(txs, f.resourceTx(f.nonce[3], gas, &blake2F, nil))
		f.nonce[3]++
		left -= gas
	}
	f.clock += 5
	open, err := f.n.open(uint64(f.clock), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	var reveals []revealFixture
	for i := range protocol.MaxRequestPrefix {
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(100 + i)}, 32))
		if err != nil {
			t.Fatal(err)
		}
		reveals = append(reveals, f.reveal(uint64(2*state.PaymentLimit+1+i), key))
	}
	stateTxs, stateOver := checkStateGasBoundary(t, f, &open, f.nonce[3]-uint64(len(txs)), reveals)
	if stateBound {
		exportDir := os.Getenv("METIS_STATE_BLOCK_EXPORT")
		checkOverBudgetVector(t, exportDir, "state-block-interval", stateOver)
		f.withReveals(reveals, stateTxs...)
		if exportDir != "" {
			exportResourceHistory(t, f, exportDir)
		}
		return
	}
	parent := f.n.Head()
	last := len(txs) - 1
	full := txs[last]
	txs[last] = f.resourceTx(f.nonce[3]-1, gasLimits[last]+1, &blake2F, nil)
	refs, witnesses := revealInputs(t, f.n.image.NetworkInstanceID(), reveals)
	if _, err = f.n.PreExecuteNormal(t.Context(), &open, 0, &protocol.Quote{BidGwei: 1, Transactions: txs, KeyReveals: refs}, witnesses...); !errors.Is(err, core.ErrGasLimitReached) || f.n.Head() != parent {
		t.Fatalf("execution budget exceeded by one: %v", err)
	}
	exportDir := os.Getenv("METIS_FULL_BLOCK_EXPORT")
	if history == nil {
		checkOverBudgetVector(t, exportDir, "full-block-interval", txs[last])
	}
	txs[last] = full
	upstreamParent := f.replica.CurrentHeader()
	vaultBefore := f.el().GetBalance(f.n.frozen.OperationsVault).ToBig()
	price := f.n.daPrice()
	treasuryBefore := f.el().GetBalance(f.n.frozen.Treasury).ToBig()
	input := protocol.Quote{BidGwei: 1, Transactions: txs, KeyReveals: refs}
	record, err := f.n.Produce(t.Context(), &f.clock, f.val, f.seq, input, witnesses...)
	if err != nil {
		t.Fatal(err)
	}
	checkExcessWithdrawal(t, f, record, input)
	f.installRecord(record)
	if history == nil && exportDir != "" {
		exportResourceHistory(t, f, exportDir)
	}
	h := f.replica.CurrentHeader()
	recovered := f.interruptInstall(f.n.image, history)
	if h.GasUsed != limit || h.GasLimit != limit {
		t.Fatalf("execution gas %d/%d, want %d", h.GasUsed, h.GasLimit, limit)
	}
	block := f.replica.ExecutionChain().GetBlock(h.Hash(), h.Number.Uint64())
	if len(block.Transactions()) != len(txs) || len(block.Withdrawals()) != state.PaymentLimit {
		t.Fatal("missing user transactions or FIFO payments")
	}
	// Open the same parent through the historical reader after PathDB advances.
	vanillaState, err := f.replica.ExecutionChain().StateAt(upstreamParent.Root, upstreamParent.Number, upstreamParent.Time)
	if err != nil {
		t.Fatal(err)
	}
	// Execute the same users against the upstream processor with no Metis operations.
	upstream := vm.NewEVM(core.NewEVMBlockContext(h, f.replica, &h.Coinbase), vanillaState, f.replica.config, vm.Config{})
	defer upstream.Release()
	gasPool := core.NewGasPool(limit)
	var upstreamReceipts types.Receipts
	for i, tx := range block.Transactions() {
		vanillaState.SetTxContext(tx.Hash(), i, uint32(i+1))
		restored, err := metisrpc.ReadReceipt(recovered.ExecutionChain(), tx.Hash())
		if err != nil {
			t.Fatal(err)
		}
		want, _, err := core.ApplyTransaction(t.Context(), upstream, gasPool, vanillaState, h, tx)
		if err != nil {
			t.Fatal(err)
		}
		upstreamReceipts = append(upstreamReceipts, want)
		rc, err := metisrpc.ReadReceipt(f.replica.ExecutionChain(), tx.Hash())
		if err != nil || rc == nil || !reflect.DeepEqual(restored, rc) || want.Status != types.ReceiptStatusFailed || uint64(rc.Status) != want.Status || uint64(rc.GasUsed) != want.GasUsed || want.GasUsed != gasLimits[i] || uint64(rc.DAGasUsed) != 128 {
			t.Fatalf("execution and DA receipt %d: %+v %v", i, rc, err)
		}
		wantDA := new(big.Int).Mul(big.NewInt(128), new(big.Int).SetUint64(price))
		wantPrice := new(big.Int).Add(h.BaseFee, tx.EffectiveGasTipValue(h.BaseFee))
		wantTotal := new(big.Int).Mul(wantPrice, new(big.Int).SetUint64(want.GasUsed))
		wantTotal.Add(wantTotal, wantDA)
		if uint64(rc.CumulativeGasUsed) != want.CumulativeGasUsed || uint64(rc.DAGasPrice) != price ||
			rc.EffectiveGasPrice.ToInt().Cmp(wantPrice) != 0 || rc.DAFee.ToInt().Cmp(wantDA) != 0 || rc.TotalNetworkFee.ToInt().Cmp(wantTotal) != 0 {
			t.Fatalf("incorrect historical gas or fee for %s: %+v", tx.Hash(), rc)
		}
	}
	if got := types.DeriveSha(upstreamReceipts, trie.NewStackTrie(nil)); got != h.ReceiptHash {
		t.Fatalf("upstream receipt root %s, Metis %s", got, h.ReceiptHash)
	}
	if gasPool.Used() != h.GasUsed {
		t.Fatalf("upstream block gas %d, Metis %d", gasPool.Used(), h.GasUsed)
	}
	for i, w := range block.Withdrawals() {
		if *w != (types.Withdrawal{Index: uint64(i), Validator: uint64(i + 2), Address: recipient, Amount: 1}) || requestAt(t, f.replica.native, uint64(state.PaymentLimit+i+1)).Status != state.Paid {
			t.Fatalf("FIFO payment %d: %+v", i, w)
		}
	}
	for i := range protocol.MaxRequestPrefix {
		want := uint8(state.Accepted)
		if requestAt(t, f.replica.native, uint64(2*state.PaymentLimit+i+1)).Status != want || requestAt(t, f.replica.native, uint64(2*state.PaymentLimit+protocol.MaxRequestPrefix+i+1)).Status != state.Accepted {
			t.Fatalf("wrong outcome for deposit %d", i)
		}
	}
	db := f.el()
	vaultDelta := new(big.Int).Sub(db.GetBalance(f.n.frozen.OperationsVault).ToBig(), vaultBefore)
	wantVault := new(big.Int).SetUint64(uint64(len(txs)) * 128 * price)
	const expectedEscrow = params.GWei // The final contribution is still queued.
	if db.GetBalance(f.n.frozen.Escrow).CmpUint64(expectedEscrow) != 0 || db.GetBalance(recipient).CmpUint64(state.PaymentLimit*params.GWei) != 0 || vaultDelta.Cmp(wantVault) != 0 {
		t.Fatal("incorrect escrow, payment or DA balance after full block")
	}
	wantTreasury := new(big.Int).Mul(h.BaseFee, new(big.Int).SetUint64(limit))
	wantTreasury.Add(wantTreasury, new(big.Int).SetUint64(penalty*params.GWei))
	if new(big.Int).Sub(db.GetBalance(f.n.frozen.Treasury).ToBig(), treasuryBefore).Cmp(wantTreasury) != 0 || f.replica.native.Custody.PendingPenaltyGwei != 0 {
		t.Fatal("penalty or execution base fee not settled")
	}
	if history != nil {
		out, _, err := runtime.Call(f.n.frozen.Origin, crypto.Keccak256([]byte("latest()"))[:4], &runtime.Config{ChainConfig: f.n.config, BlockNumber: h.Number, Time: h.Time, State: db})
		if err != nil || recovered.source.applied != recovered.source.parentRoot || recovered.source.parentRoot == recovered.image.GenesisAnchorRoot() || !bytes.Equal(out, f.n.image.ParentProjection(recovered.source.parent)) {
			t.Fatal("full block did not install authenticated parent projection", err)
		}
	}
	// The 17th item stays pending until the next NORMAL.
	lastRequest := uint64(2*state.PaymentLimit + 2*protocol.MaxRequestPrefix + 1)
	if _, ok := recovered.native.Request(lastRequest); ok {
		t.Fatal("dequeue exceeded system prefix limit")
	}
	f.normal()
	if requestAt(t, f.replica.native, lastRequest).Status != state.Accepted {
		t.Fatal("missing deferred item")
	}
}

// A correctly signed result claims a 17th FIFO payment. Import must reconstruct
// the permitted prefix even when the validator attests to the larger commitment.
func checkExcessWithdrawal(t *testing.T, f *requestHistory, raw []byte, input protocol.Quote) {
	t.Helper()
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.replica.PreExecuteNormal(t.Context(), &r.Open, r.Winner.Bid.SequencerIndex, &input, r.KeyRevealWitnesses...)
	if err != nil {
		t.Fatal(err)
	}
	block := candidate.Execution.Block
	withdrawals := block.Withdrawals()
	if len(withdrawals) != state.PaymentLimit {
		t.Fatal("missing full FIFO prefix")
	}
	extra := *withdrawals[len(withdrawals)-1]
	extra.Index++
	withdrawals = append(withdrawals, &extra)
	header := block.Header()
	root17 := types.DeriveSha(withdrawals, trie.NewStackTrie(nil))
	header.WithdrawalsHash = &root17
	r.Header.ExecutionHash = header.Hash()
	r.Header.BodyRoot, err = r.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	r.Signature = auctionTestSignature(t, f.val, protocol.ResultSigning, &r.Header)
	bad, err := protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	parent := f.replica.Head()
	if err := f.replica.Import(t.Context(), bad); err == nil || err.Error() != "result header differs from replay" || f.replica.Head() != parent {
		t.Fatalf("signed result with excess withdrawal: %v", err)
	}
}

func (f *requestHistory) resourceTx(nonce, gas uint64, to *common.Address, data []byte) []byte {
	f.t.Helper()
	tx, err := types.SignNewTx(fixtureFor(f.other).key, types.LatestSigner(f.n.config), &types.DynamicFeeTx{
		ChainID: f.n.config.ChainID, Nonce: nonce, To: to, Gas: gas, Data: data,
		GasFeeCap: big.NewInt(2 * params.GWei), GasTipCap: big.NewInt(1),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		f.t.Fatal(err)
	}
	return raw
}

func checkOverBudgetVector(t *testing.T, exportDir, sample string, transaction []byte) {
	t.Helper()
	const negativeVector = "over-budget.hex"
	encoded := hex.EncodeToString(transaction)
	if exportDir != "" {
		if err := os.WriteFile(filepath.Join(exportDir, negativeVector), []byte(encoded), 0600); err != nil {
			t.Fatal(err)
		}
	} else {
		want, err := os.ReadFile(filepath.Join("../spec/testvectors", sample, negativeVector))
		if err != nil {
			t.Fatal(err)
		}
		if string(want) != encoded {
			t.Fatal("over-budget vector differs from signed transaction with one extra gas")
		}
	}
}

func exportResourceHistory(t *testing.T, f *requestHistory, exportDir string) {
	t.Helper()
	for height := uint64(1); height <= f.n.Head().H; height++ {
		b, err := f.n.ExportBundle(height)
		if err != nil {
			t.Fatal(err)
		}
		for ext, raw := range map[string][]byte{".ssz": b.Record, ".witness.rlp": b.Witness, ".history.json": b.Source} {
			if len(raw) > 0 {
				if err := os.WriteFile(filepath.Join(exportDir, strconv.FormatUint(height, 10)+ext), raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// The same parent/Open has a second valid candidate whose user writes dominate.
// Its initcode returns zero-filled memory as deployed runtime code.
func checkStateGasBoundary(t *testing.T, f *requestHistory, open *protocol.Open, nonce uint64, reveals []revealFixture) ([][]byte, []byte) {
	t.Helper()
	parent := f.n.Head()
	refs, witnesses := revealInputs(t, f.n.image.NetworkInstanceID(), reveals)
	limit := f.n.CurrentHeader().GasLimit
	const codeBytes = 39070
	init := []byte{byte(vm.PUSH2), 0, 0, byte(vm.PUSH0), byte(vm.RETURN)}
	binary.BigEndian.PutUint16(init[1:3], codeBytes)
	input := protocol.Quote{BidGwei: 1, KeyReveals: refs, Transactions: [][]byte{f.resourceTx(nonce, limit, nil, init)}}
	run, err := f.n.PreExecuteNormal(t.Context(), open, 0, &input, witnesses...)
	if err != nil {
		t.Fatal(err)
	}
	c := run.Execution
	block := c.Block
	created := crypto.CreateAddress(fixtureAddress(f.other), nonce)
	if c.Receipts[0].Status != types.ReceiptStatusSuccessful || candidateState(t, f.n, c).GetCodeSize(created) != codeBytes ||
		len(block.Withdrawals()) != state.PaymentLimit || len(run.Native.Registered) != 2+state.PaymentLimit+protocol.MaxRequestPrefix ||
		run.Native.Custody.PendingPenaltyGwei != 0 || run.Native.ConsumedSequence != 2*state.PaymentLimit+2*protocol.MaxRequestPrefix {
		t.Fatal("state-bound candidate did not deploy code and complete system operations")
	}

	db := f.el()
	h := block.Header()
	evm := vm.NewEVM(core.NewEVMBlockContext(h, f.n, &h.Coinbase), db, f.n.config, vm.Config{})
	defer evm.Release()
	pool := core.NewGasPool(limit)
	tx := block.Transactions()[0]
	db.SetTxContext(tx.Hash(), 0, 1)
	receipt, _, err := core.ApplyTransaction(t.Context(), evm, pool, db, h, tx)
	if err != nil {
		t.Fatal(err)
	}
	stateGas, executionGas := pool.CumulativeState(), pool.CumulativeExecution()
	wantState := uint64((params.AccountCreationSize + codeBytes) * params.CostPerStateByte)
	if receipt.Status != types.ReceiptStatusSuccessful || stateGas != wantState || stateGas <= executionGas || block.GasUsed() != stateGas || receipt.GasUsed != c.Receipts[0].GasUsed {
		t.Fatalf("state gas=%d execution gas=%d receipt=%d block=%d", stateGas, executionGas, receipt.GasUsed, block.GasUsed())
	}
	// This is the largest runtime for this constructor in one transaction.
	// One more byte costs 1530 additional state gas, plus any memory/hash change.
	if limit-receipt.GasUsed >= params.CostPerStateByte {
		t.Fatalf("constructor could afford a larger runtime: %d gas remaining", limit-receipt.GasUsed)
	}
	binary.BigEndian.PutUint16(init[1:3], codeBytes+1)
	larger := protocol.Quote{BidGwei: 1, KeyReveals: refs, Transactions: [][]byte{f.resourceTx(nonce, limit, nil, init)}}
	over, err := f.n.PreExecuteNormal(t.Context(), open, 0, &larger, witnesses...)
	if err != nil || over.Execution.Receipts[0].Status != types.ReceiptStatusFailed || candidateState(t, f.n, over.Execution).GetCodeSize(created) != 0 {
		t.Fatalf("one more runtime byte: %v", err)
	}

	// The second transaction is a simple self-transfer. Its signed gas
	// reservation fits execution on both paths and straddles the state limit.
	self := fixtureAddress(f.other)
	left := limit - stateGas
	var valid [][]byte
	var invalid []byte
	for _, gas := range []uint64{left + 1, left} {
		extra := f.resourceTx(nonce+1, gas, &self, nil)
		next := new(types.Transaction)
		if err = next.UnmarshalBinary(extra); err != nil {
			t.Fatal(err)
		}
		db.SetTxContext(next.Hash(), 1, 2)
		_, _, upstreamErr := core.ApplyTransaction(t.Context(), evm, pool, db, h, next)
		combined := protocol.Quote{BidGwei: 1, KeyReveals: refs, Transactions: [][]byte{input.Transactions[0], extra}}
		tr, err := f.n.PreExecuteNormal(t.Context(), open, 0, &combined, witnesses...)
		if gas > left {
			invalid = extra
			if limit-executionGas < gas || !errors.Is(upstreamErr, core.ErrGasLimitReached) || !errors.Is(err, core.ErrGasLimitReached) || f.n.Head() != parent {
				t.Fatalf("state-only reservation overflow: upstream=%v Metis=%v", upstreamErr, err)
			}
		} else if upstreamErr != nil || err != nil || tr.Execution.Receipts[1].Status != types.ReceiptStatusSuccessful || tr.Execution.Block.GasUsed() != stateGas {
			t.Fatalf("exact remaining reservation: upstream=%v Metis=%v", upstreamErr, err)
		} else {
			valid = combined.Transactions
		}
	}
	t.Logf("runtime bytes=%d execution gas=%d state gas=%d remaining state reservation=%d", codeBytes, executionGas, stateGas, left)
	return valid, invalid
}
