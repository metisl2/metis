package rpc_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txpool"
)

// Re-execute the first genuine multi-root transaction at its signed parent with only its gas
// limit changed. Both branches use the complete NORMAL executor. The original signed result
// anchors the positive control without asking a consensus signer for an alternative signature.
func TestArchivedBatchGasRollback(t *testing.T) {
	work := os.Getenv("METIS_BRIDGE_RUN")
	if work == "" {
		t.Skip("requires the Generic multi-root delivery archive")
	}
	artifacts := os.Getenv("METIS_BRIDGE_ARTIFACTS")
	if artifacts == "" {
		artifacts = "../contracts/out"
	}
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), artifacts)
	if err != nil {
		t.Fatal(err)
	}
	original, err := jsonfile.Read[[]struct {
		Receipt *types.Receipt
		DAFee   *big.Int
	}](filepath.Join(work, "deliver-l2.receipts.json"))
	if err != nil || len(original) != 2 {
		t.Fatal("missing original transaction and duplicate", err)
	}
	history := filepath.Join(work, "history")
	var rec *protocol.Record
	for height := uint64(1); ; height++ {
		raw, err := os.ReadFile(filepath.Join(history, strconv.FormatUint(height, 10)+".ssz"))
		if err != nil {
			t.Fatal(err)
		}
		rec, err = protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Header.ExecutionHash == original[0].Receipt.BlockHash {
			break
		}
	}
	var input protocol.CandidateInput
	if err := protocol.UnmarshalSSZ(&input, rec.OriginalInput); err != nil || len(input.Transactions) != 2 {
		t.Fatal("invalid signed transaction list", err)
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(input.Transactions[0]); err != nil || tx.Hash() != original[0].Receipt.TxHash {
		t.Fatal("signed input differs from receipt", err)
	}
	dir := t.TempDir()
	if err := image.Install(dir); err != nil {
		t.Fatal(err)
	}
	node, err := metisnode.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = node.Close() }()
	if err := node.ReplayDirectory(t.Context(), history, rec.Open.Parent.H, nil); err != nil || node.Head() != rec.Open.Parent {
		t.Fatal("signed parent", err)
	}
	frozen := image.FrozenExecution()
	parent := node.CurrentHeader()
	before, err := node.ExecutionChain().StateAt(parent.Root, parent.Number, parent.Time)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), &tx)
	if err != nil {
		t.Fatal(err)
	}
	operator, err := crypto.ToECDSA(common.LeftPadBytes([]byte{9}, 32))
	if err != nil || crypto.PubkeyToAddress(operator.PublicKey) != signed || tx.Type() != types.DynamicFeeTxType {
		t.Fatal("unexpected devnet transaction signer or type", err)
	}
	signWorker := func(t *testing.T, gas uint64, data []byte) *types.Transaction {
		t.Helper()
		signedTx, err := types.SignNewTx(operator, types.LatestSignerForChainID(tx.ChainId()), &types.DynamicFeeTx{
			ChainID: tx.ChainId(), Nonce: tx.Nonce(), GasTipCap: tx.GasTipCap(), GasFeeCap: tx.GasFeeCap(),
			Gas: gas, To: tx.To(), Value: tx.Value(), Data: data, AccessList: tx.AccessList(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return signedTx
	}
	execute := func(raws [][]byte) (*execution.Candidate, error) {
		branch := input
		branch.Transactions = raws
		run, err := node.PreExecuteNormal(t.Context(), &rec.Open, rec.Winner.Bid.SequencerIndex, &protocol.Quote{BidGwei: rec.Winner.Bid.Amount, CandidateInput: branch})
		if err != nil {
			return nil, err
		}
		return run.Execution, nil
	}
	good, err := execute(input.Transactions[:1])
	if err != nil || len(good.Receipts) != 1 || good.Receipts[0].Status != types.ReceiptStatusSuccessful || good.Receipts[0].GasUsed != original[0].Receipt.GasUsed {
		t.Fatal("positive control differs from signed receipt", err)
	}
	// Search near the success boundary so that the outer revert happens after actual effects.
	lo, hi := uint64(0), tx.Gas()
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		raw, err := signWorker(t, mid, tx.Data()).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		run, err := execute([][]byte{raw})
		if err != nil && !errors.Is(err, core.ErrIntrinsicGas) && !errors.Is(err, core.ErrFloorDataGas) {
			t.Fatal(err)
		}
		if err == nil && run.Receipts[0].Status == types.ReceiptStatusSuccessful {
			hi = mid
		} else {
			lo = mid
		}
	}
	trie := before.Database().TrieDB()
	goodState, err := good.StateFor(trie)
	if err != nil {
		t.Fatal(err)
	}
	config, err := jsonfile.Read[scheduler.Configuration](filepath.Join(work, "executor-config.json"))
	if err != nil || tx.To() == nil || *tx.To() != config.Dispatcher {
		t.Fatal("wrong dispatcher", err)
	}
	type contractArtifact struct {
		ABI           json.RawMessage
		StorageLayout struct {
			Storage []struct{ Label, Slot string }
		}
	}
	artifact, err := jsonfile.Read[contractArtifact](filepath.Join(artifacts, "L2BridgeDispatcher.sol", "L2BridgeDispatcher.json"))
	if err != nil {
		t.Fatal(err)
	}
	dispatch, err := abi.JSON(bytes.NewReader(artifact.ABI))
	if err != nil {
		t.Fatal(err)
	}
	method, err := dispatch.MethodById(tx.Data())
	if err != nil {
		t.Fatal(err)
	}
	batch, err := bridge.BatchInputs(*method, tx.Data())
	if err != nil || len(batch.Ranges) < 2 {
		t.Fatal("expected a multi-root batch", err)
	}
	var cacheBase common.Hash
	for _, f := range artifact.StorageLayout.Storage {
		if f.Label == "authenticatedRoots" {
			v, ok := new(big.Int).SetString(f.Slot, 10)
			if !ok {
				t.Fatal("cache slot")
			}
			cacheBase = common.BigToHash(v)
		}
	}
	if cacheBase == (common.Hash{}) {
		t.Fatal("missing certified root layout")
	}
	domain, err := config.Source.Hash()
	if err != nil {
		t.Fatal(err)
	}
	messageIDs := make(map[common.Hash]bool)
	var last bridge.GenericCall
	var targets []common.Address
	var outcomeSlots []common.Hash
	var cacheSlots []common.Hash
	opened := make(map[common.Hash]bool)
	for _, part := range batch.Ranges {
		leaves := make([]common.Hash, len(part.Messages))
		for j, env := range part.Messages {
			call, err := env.Generic()
			if err != nil {
				t.Fatal(err)
			}
			id := env.Commitments(domain, part.StartNonce+uint64(j)).MessageID
			leaves[j] = id
			slot := bridge.MessageStatusSlot(id)
			if goodState.GetState(config.Dispatcher, slot) != common.BigToHash(big.NewInt(int64(bridge.StatusSucceeded))) || before.GetState(config.Dispatcher, slot) != (common.Hash{}) {
				t.Fatal("message not committed by positive control", id)
			}
			last = call
			targets = append(targets, call.Target)
			outcomeSlots = append(outcomeSlots, slot)
			messageIDs[id] = true
		}
		base := (part.RootCount - 1) / config.EpochCapacity * config.EpochCapacity
		aux := make([]common.Hash, len(part.AuxiliaryHashes))
		for j, h := range part.AuxiliaryHashes {
			aux[j] = h
		}
		root, ok := imt.RangeRoot(part.RootCount-base, part.StartNonce-base, leaves, aux)
		if !ok {
			t.Fatal("bad multi-root range")
		}
		count := common.BigToHash(new(big.Int).SetUint64(part.RootCount))
		slot := crypto.Keccak256Hash(root[:], crypto.Keccak256(count[:], cacheBase[:]))
		if opened[slot] {
			if len(part.RootProof) != 0 {
				t.Fatal("duplicate opening")
			}
			continue
		}
		if len(part.RootProof) == 0 || before.GetState(config.Dispatcher, slot) != (common.Hash{}) || goodState.GetState(config.Dispatcher, slot) != crypto.Keccak256Hash(part.RootProof) {
			t.Fatal("unexpected first root proof or cache binding", root, slot)
		}
		opened[slot] = true
		cacheSlots = append(cacheSlots, slot)
	}
	if len(messageIDs) < 3 || len(opened) < 2 {
		t.Fatal("expected at least three distinct source messages and two distinct roots")
	}
	// Compare an identical signed first delivery with and without prior
	// authentication. Real owner calls pause the Dispatcher only for the
	// preparatory transaction. Every transaction starts with a fresh EVM
	// access set, and both deliveries must still deploy the same Caller.
	t.Run("cached_first_delivery", func(t *testing.T) {
		owner, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
		if err != nil {
			t.Fatal(err)
		}
		nonce := before.GetNonce(crypto.PubkeyToAddress(owner.PublicKey))
		sign := func(method string, args ...any) []byte {
			t.Helper()
			data, err := dispatch.Pack(method, args...)
			if err != nil {
				t.Fatal(err)
			}
			gas := uint64(500000)
			if method == "executeMessages" {
				gas = tx.Gas()
			}
			x, err := types.SignNewTx(owner, types.LatestSignerForChainID(tx.ChainId()), &types.DynamicFeeTx{
				ChainID: tx.ChainId(), Nonce: nonce, GasTipCap: tx.GasTipCap(), GasFeeCap: tx.GasFeeCap(),
				Gas: gas, To: tx.To(), Data: data,
			})
			if err != nil {
				t.Fatal(err)
			}
			nonce++
			raw, err := x.MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		prefix := [][]byte{sign("pauseDelivery", true), sign("executeMessages", batch.Ranges, batch.GasFloor, false), sign("pauseDelivery", false)}
		cached, err := execute(append(prefix, input.Transactions[0]))
		if err != nil || len(cached.Receipts) != 4 {
			t.Fatal("cached delivery branch", err)
		}
		for i, r := range cached.Receipts {
			if r.Status != types.ReceiptStatusSuccessful {
				t.Fatal("failed preparatory or delivery transaction", i, r.TxHash)
			}
		}
		prep, paid := cached.Receipts[1], cached.Receipts[3]
		control := good.Receipts[0]
		if paid.TxHash != control.TxHash || len(prep.Logs) != len(cacheSlots) || len(paid.Logs)+len(prep.Logs) != len(control.Logs) {
			t.Fatal("different input or unexpected receipt partition")
		}
		for i, log := range slices.Concat(prep.Logs, paid.Logs) {
			want := control.Logs[i]
			if log.Address != want.Address || !slices.Equal(log.Topics, want.Topics) || !bytes.Equal(log.Data, want.Data) {
				t.Fatal("different event", i)
			}
			if i < len(prep.Logs) && (log.Address != config.Dispatcher || log.Topics[0] != dispatch.Events["RootAuthenticated"].ID) {
				t.Fatal("paused authentication retained other effects")
			}
		}
		state, err := cached.StateFor(trie)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range append(targets, config.Dispatcher) {
			if state.GetStorageRoot(a) != goodState.GetStorageRoot(a) {
				t.Fatal("different contract state", a)
			}
		}
		if len(paid.Logs) == 0 {
			t.Fatal("missing delivery effects")
		}
		approval := paid.Logs[0]
		if len(approval.Topics) != 3 || approval.Topics[0] != crypto.Keccak256Hash([]byte("Approval(address,address,uint256)")) {
			t.Fatal("missing target approval")
		}
		caller := common.BytesToAddress(approval.Topics[1][:])
		if len(before.GetCode(caller)) != 0 || len(state.GetCode(caller)) == 0 || state.GetCodeHash(caller) != goodState.GetCodeHash(caller) {
			t.Fatal("caller must be created in both branches", caller)
		}
		t.Logf("signed %s caller %s first gas=%d paused auth gas=%d cached gas=%d auth logs=%d business logs=%d", paid.TxHash, caller, control.GasUsed, prep.GasUsed, paid.GasUsed, len(prep.Logs), len(paid.Logs))
		// Isolate Caller creation as well. Nonce 2 reads L1Origin and
		// creates the identity without changing the allowance. Nonce 1
		// then makes the same approval in a separate transaction.
		part := batch.Ranges[0]
		if part.RootCount != 3 || part.StartNonce != 1 || len(part.Messages) != 2 || len(part.AuxiliaryHashes) != 1 {
			t.Fatal("expected the archived [1,3) range")
		}
		part.RootProof = nil
		first, readOnly := part, part
		first.Messages = part.Messages[:1]
		readOnly.Messages = part.Messages[1:]
		readOnly.StartNonce = 2
		x := first.Messages[0].Commitments(domain, 1).Leaf
		y := readOnly.Messages[0].Commitments(domain, 2).Leaf
		first.AuxiliaryHashes = append(slices.Clone(part.AuxiliaryHashes), y)
		readOnly.AuxiliaryHashes = [][32]byte{crypto.Keccak256Hash(part.AuxiliaryHashes[0][:], x[:])}
		data, err := (bridge.ExecutionBatch{Ranges: []bridge.MessageRange{first}, RequireAll: true}).Calldata()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := signWorker(t, tx.Gas(), data).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		probe := sign("executeMessages", []bridge.MessageRange{readOnly}, uint64(0), true)
		run := func(warmup ...[]byte) *types.Receipt {
			t.Helper()
			setup := slices.Concat(prefix, warmup)
			res, err := execute(setup)
			if err != nil || len(res.Receipts) != len(setup) {
				t.Fatal("preparing Caller", err)
			}
			s, err := res.StateFor(trie)
			if err != nil {
				t.Fatal(err)
			}
			if (len(s.GetCode(caller)) == 0) != (len(warmup) == 0) ||
				s.GetStorageRoot(approval.Address) != before.GetStorageRoot(approval.Address) {
				t.Fatal("unexpected Caller or token state before delivery")
			}
			res, err = execute(append(setup, raw))
			if err != nil || len(res.Receipts) != len(setup)+1 {
				t.Fatal("single approval", err)
			}
			r := res.Receipts[len(setup)]
			if r.Status != types.ReceiptStatusSuccessful || r.TxHash != crypto.Keccak256Hash(raw) || len(r.Logs) != 2 ||
				r.Logs[0].Address != approval.Address || !slices.Equal(r.Logs[0].Topics, approval.Topics) || !bytes.Equal(r.Logs[0].Data, approval.Data) ||
				r.Logs[1].Address != config.Dispatcher || len(r.Logs[1].Topics) != 2 || r.Logs[1].Topics[0] != dispatch.Events["MessageExecuted"].ID || r.Logs[1].Topics[1] != x {
				t.Fatal("expected the same approved amount, spender, Caller and message")
			}
			return r
		}
		created, reused := run(), run(probe)
		t.Logf("cached single %s calldata=%d signed=%d first Caller gas=%d existing Caller gas=%d", created.TxHash, len(data), len(raw), created.GasUsed, reused.GasUsed)
	})

	view := node.InstalledView()
	_, native, err := view.NativeStateAt(node.Head().H)
	if err != nil {
		t.Fatal(err)
	}
	source, _, err := view.OpenExecutionPublication(parent)
	if err != nil {
		t.Fatal(err)
	}
	frozen.Price = uint256.NewInt(native.DA.Price(source.BaseFee, source.BlobBaseFee))
	frozen.PenaltyGwei = native.Custody.PendingPenaltyGwei
	frozen.OriginStorageRoot = before.GetStorageRoot(frozen.Origin)
	s := node.SourceStatus()
	if s.Published != s.Applied {
		raw, err := node.SourceInput(s.Published)
		if err != nil {
			t.Fatal(err)
		}
		frozen.ParentProjection, err = genesis.HistoricalProjection(raw, s.Published)
		if err != nil {
			t.Fatal(err)
		}
	}

	// The final target's gas check and the transaction's success threshold
	// are separate boundaries. A final CALL can return successfully and all
	// MessageExecuted logs can fire before the Dispatcher runs out of gas.
	type observation struct {
		roots, leaves int
		forwarded     uint64
		outer         error
		output        []byte
	}
	trace := func(bad *execution.Candidate) observation {
		t.Helper()
		var o observation
		traceState, err := node.ExecutionChain().StateAt(parent.Root, parent.Number, parent.Time)
		if err != nil {
			t.Fatal(err)
		}
		hooks := &tracing.Hooks{OnEnter: func(depth int, _ byte, _, to common.Address, input []byte, gas uint64, _ *big.Int) {
			if depth == 2 && o.leaves == len(messageIDs)-1 && to == last.Target && bytes.Equal(input, last.Data) {
				o.forwarded = gas
			}
		}, OnExit: func(depth int, output []byte, _ uint64, err error, reverted bool) {
			if depth == 0 && reverted {
				o.outer = err
				o.output = bytes.Clone(output)
			}
		}, OnLog: func(l *types.Log) {
			if l.Address != config.Dispatcher || len(l.Topics) < 2 {
				return
			}
			switch l.Topics[0] {
			case dispatch.Events["RootAuthenticated"].ID:
				o.roots++
			case dispatch.Events["MessageExecuted"].ID:
				if messageIDs[l.Topics[1]] {
					o.leaves++
				}
			}
		}}
		if err := execution.ReplayTransactions(t.Context(), node.ExecutionChain(), traceState, parent, bad.Header, frozen, bad.Block.Transactions()[:1], bad.Receipts[:1],
			func(int, *types.Transaction) (*tracing.Hooks, func() error, error) { return hooks, nil, nil }); err != nil {
			t.Fatal(err)
		}

		return o
	}

	verifyRollback := func(limit uint64, guard bool) {
		t.Helper()
		failed := signWorker(t, limit, tx.Data())
		pool, err := txpool.New(node.InstalledView, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pool.Close() }()
		if id, err := pool.Admit(failed); err != nil || id != failed.Hash() {
			t.Fatal("gas-limited transaction rejected by public pool", err)
		}
		selected, err := node.Transactions(pool, rec.Open, 1)
		if err != nil || len(selected) != 1 || crypto.Keccak256Hash(selected[0]) != failed.Hash() {
			t.Fatal("gas-limited transaction not selected from pool", err)
		}

		bad, err := execute(selected)
		if err != nil || len(bad.Block.Transactions()) != 1 || bad.Block.Transactions()[0].Hash() != failed.Hash() || len(bad.Receipts) != 1 || bad.Receipts[0].Status != types.ReceiptStatusFailed || len(bad.Receipts[0].Logs) != 0 {
			t.Fatal("expected an included failing transaction and no retained logs", err)
		}

		badState, err := bad.StateFor(trie)
		if err != nil {
			t.Fatal(err)
		}

		for _, slots := range [][]common.Hash{outcomeSlots, cacheSlots} {
			for _, slot := range slots {
				if badState.GetState(config.Dispatcher, slot) != (common.Hash{}) {
					t.Fatal("retained result or cache after rollback", slot)
				}
			}
		}
		for _, target := range targets {
			if badState.GetStorageRoot(target) != before.GetStorageRoot(target) {
				t.Fatal("callback storage changed in reverted batch", target)
			}
		}
		fee := original[0].DAFee
		if fee.Sign() <= 0 || signed == bad.Header.Coinbase {
			t.Fatal("expected fee-paying operator")
		}
		executionFee := new(big.Int).Mul(new(big.Int).SetUint64(bad.Receipts[0].GasUsed), execution.EffectiveGasPrice(bad.Header.BaseFee, tx.GasFeeCap(), tx.GasTipCap()))
		actualCost := new(big.Int).Sub(before.GetBalance(signed).ToBig(), badState.GetBalance(signed).ToBig())
		vaultGain := new(big.Int).Sub(badState.GetBalance(frozen.OperationsVault).ToBig(), before.GetBalance(frozen.OperationsVault).ToBig())
		if badState.GetNonce(signed) != before.GetNonce(signed)+1 || actualCost.Cmp(new(big.Int).Add(executionFee, fee)) != 0 || vaultGain.Cmp(fee) != 0 {
			t.Fatal("reverted transaction did not pay actual execution/DA fees", actualCost, executionFee, fee, vaultGain)
		}

		o := trace(bad)
		if o.roots != len(opened) {
			t.Fatal("missing intermediate root authentication", o.roots)
		}
		if guard {
			if !errors.Is(o.outer, vm.ErrExecutionReverted) || !bytes.Equal(o.output, crypto.Keccak256([]byte("InsufficientCallGas()"))[:4]) ||
				o.leaves != len(messageIDs)-1 || o.forwarded != 0 {
				t.Fatalf("expected a final gas guard revert, got %+v", o)
			}
		} else if !errors.Is(o.outer, vm.ErrOutOfGas) || len(o.output) != 0 || o.leaves != len(messageIDs) || o.forwarded != last.TargetGas {
			t.Fatalf("expected outer OOG after the complete batch, got %+v", o)
		}
		t.Logf("parent %s H%d, signed success %s, rollback tx %s block %s gas %d/%d execution fee %s DA %s, intermediate roots %d messages %d, durable roots/messages 0/0, forwarded %d error %v data %x", parent.Hash(), rec.Open.Parent.H, tx.Hash(), failed.Hash(), bad.Block.Hash(), bad.Receipts[0].GasUsed, limit, executionFee, fee, o.roots, o.leaves, o.forwarded, o.outer, o.output)
	}
	verifyRollback(lo, false)

	// Search for the last signed gas limit that cannot enter the final
	// target. At the next unit the CALL must receive its entire budget.
	guard, entered := uint64(0), lo
	for entered-guard > 1 {
		mid := guard + (entered-guard)/2
		raw, err := signWorker(t, mid, tx.Data()).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		probe, err := execute([][]byte{raw})
		if err != nil {
			if !errors.Is(err, core.ErrIntrinsicGas) && !errors.Is(err, core.ErrFloorDataGas) {
				t.Fatal(err)
			}
			guard = mid
			continue
		}
		observed := trace(probe)
		if observed.forwarded == 0 {
			guard = mid
		} else {
			if observed.forwarded != last.TargetGas {
				t.Fatal("partially forwarded target gas", observed.forwarded)
			}
			entered = mid
		}
	}
	verifyRollback(guard, true)

	// Install the unmodified archive successor to verify the original consensus signature,
	// witness and common EL/CL roots independently of both isolated executions.
	if err := node.ReplayDirectory(t.Context(), history, rec.Header.Height, nil); err != nil || node.Head().ExecutionHash != original[0].Receipt.BlockHash {
		t.Fatal("original NORMAL did not verify", err)
	}
}
