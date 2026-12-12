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
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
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
	var input protocol.Input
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
	signGas := func(gas uint64) *types.Transaction {
		signedTx, err := types.SignNewTx(operator, types.LatestSignerForChainID(tx.ChainId()), &types.DynamicFeeTx{
			ChainID: tx.ChainId(), Nonce: tx.Nonce(), GasTipCap: tx.GasTipCap(), GasFeeCap: tx.GasFeeCap(),
			Gas: gas, To: tx.To(), Value: tx.Value(), Data: tx.Data(), AccessList: tx.AccessList(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return signedTx
	}
	execute := func(raws [][]byte) (*execution.Candidate, error) {
		branch := input
		branch.Transactions = raws
		run, err := node.PreExecuteNormal(t.Context(), &rec.Open, rec.Winner.Bid.SequencerIndex, &branch)
		if err != nil {
			return nil, err
		}
		return run.Execution, nil
	}
	good, err := execute(input.Transactions[:1])
	if err != nil || len(good.Receipts) != 1 || good.Receipts[0].Status != types.ReceiptStatusSuccessful || good.Receipts[0].GasUsed != original[0].Receipt.GasUsed {
		t.Fatal("positive control differs from signed receipt", err)
	}
	ownerKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	registry := genesis.ExecutorRegistryAddress()
	revoke, err := types.SignNewTx(ownerKey, types.LatestSignerForChainID(tx.ChainId()), &types.DynamicFeeTx{
		ChainID: tx.ChainId(), Nonce: before.GetNonce(crypto.PubkeyToAddress(ownerKey.PublicKey)),
		GasTipCap: tx.GasTipCap(), GasFeeCap: tx.GasFeeCap(), Gas: 100000, To: &registry,
		Data: append(crypto.Keccak256([]byte("setExecutor(address)"))[:4], make([]byte, 32)...),
	})
	if err != nil {
		t.Fatal(err)
	}
	revocation, err := revoke.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := execute([][]byte{revocation, input.Transactions[0]})
	if err != nil || len(revoked.Receipts) != 2 || revoked.Receipts[0].Status != 1 || revoked.Receipts[1].Status != 1 || len(revoked.Receipts[1].Logs) != len(good.Receipts[0].Logs) {
		t.Fatal("signed public delivery must still execute after worker revocation", err)
	}
	for i, log := range revoked.Receipts[1].Logs {
		want := good.Receipts[0].Logs[i]
		if log.Address != want.Address || !slices.Equal(log.Topics, want.Topics) || !bytes.Equal(log.Data, want.Data) {
			t.Fatal("worker revocation changed delivery effects", i)
		}
	}
	// Search near the success boundary so that the outer revert happens after actual effects.
	lo, hi := uint64(0), tx.Gas()
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		raw, err := signGas(mid).MarshalBinary()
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
	failed := signGas(lo)
	pool, err := txpool.New(node.InstalledView, common.Address{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	if id, err := pool.Admit(failed); err != nil || id != failed.Hash() {
		t.Fatal("gas-limited transaction rejected by public pool", err)
	}
	selected, err := node.Transactions(pool, rec.Open, common.Address{})
	if err != nil || len(selected) != 1 || crypto.Keccak256Hash(selected[0]) != failed.Hash() {
		t.Fatal("gas-limited transaction not selected from pool", err)
	}

	bad, err := execute(selected)
	if err != nil || len(bad.Block.Transactions()) != 1 || bad.Block.Transactions()[0].Hash() != failed.Hash() || len(bad.Receipts) != 1 || bad.Receipts[0].Status != types.ReceiptStatusFailed || len(bad.Receipts[0].Logs) != 0 {
		t.Fatal("expected an included failing transaction and no retained logs", err)
	}

	config, err := jsonfile.Read[scheduler.Configuration](filepath.Join(work, "executor-config.json"))
	if err != nil || tx.To() == nil || *tx.To() != config.Dispatcher {
		t.Fatal("wrong dispatcher", err)
	}
	artifact, err := jsonfile.Read[struct {
		ABI           json.RawMessage
		StorageLayout struct {
			Storage []struct{ Label, Slot string }
		}
	}](filepath.Join(artifacts, "L2BridgeDispatcher.sol", "L2BridgeDispatcher.json"))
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
	batch, err := scheduler.BatchInputs(*method, tx.Data())
	if err != nil || len(batch.Roots) < 2 {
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
	for _, root := range batch.Roots {
		id, err := root.Identity.ID()
		if err != nil {
			t.Fatal(err)
		}
		slot := crypto.Keccak256Hash(id[:], cacheBase[:])
		ref := common.BigToHash(new(big.Int).Add(slot.Big(), big.NewInt(1)))
		for _, k := range []common.Hash{slot, ref} {
			if before.GetState(config.Dispatcher, k) != (common.Hash{}) || bad.State.GetState(config.Dispatcher, k) != (common.Hash{}) || good.State.GetState(config.Dispatcher, k) == (common.Hash{}) {
				t.Fatal("root cache or evidence ref not rolled back", id, k)
			}
		}
	}
	tag := crypto.Keccak256Hash([]byte("METIS_MESSAGE_OUTCOME_SLOT_V1"))
	earned := new(big.Int)
	messageIDs := make(map[common.Hash]bool)
	for _, part := range batch.Ranges {
		for _, wire := range part.Envelopes {
			env, call, id, err := bridge.DecodeGeneric(config.Source, wire)
			if err != nil {
				t.Fatal(err)
			}
			slot := crypto.Keccak256Hash(tag[:], id.MessageID[:])
			actual := good.State.GetState(config.Dispatcher, slot).Big().Uint64()
			if actual != uint64(scheduler.Succeeded) && actual != uint64(scheduler.GenericFailedFinal) || before.GetState(config.Dispatcher, slot) != (common.Hash{}) || bad.State.GetState(config.Dispatcher, slot) != (common.Hash{}) {
				t.Fatal("message did not roll back", id.MessageID, actual)
			}
			if bad.State.GetStorageRoot(call.Target) != before.GetStorageRoot(call.Target) {
				t.Fatal("callback storage changed in reverted batch", call.Target)
			}
			messageIDs[id.MessageID] = true
			earned.Add(earned, env.SourceFee.AmountWei)
		}
	}
	if len(messageIDs) < 3 {
		t.Fatal("expected at least three distinct source messages")
	}
	// FeeLedger stores cumulative earned and claimed in slots zero and one.
	for slot, delta := range map[common.Hash]*big.Int{{}: earned, common.BigToHash(big.NewInt(1)): new(big.Int)} {
		prior := before.GetState(config.FeeLedger, slot)
		if prior != bad.State.GetState(config.FeeLedger, slot) || new(big.Int).Sub(good.State.GetState(config.FeeLedger, slot).Big(), prior.Big()).Cmp(delta) != 0 {
			t.Fatal("fee ledger totals differ from committed outcomes", slot)
		}
	}
	fee := original[0].DAFee
	if fee.Sign() <= 0 || signed == input.Coinbase {
		t.Fatal("expected fee-paying operator")
	}
	executionFee := new(big.Int).Mul(new(big.Int).SetUint64(bad.Receipts[0].GasUsed), execution.EffectiveGasPrice(bad.Header.BaseFee, tx.GasFeeCap(), tx.GasTipCap()))
	actualCost := new(big.Int).Sub(before.GetBalance(signed).ToBig(), bad.State.GetBalance(signed).ToBig())
	vaultGain := new(big.Int).Sub(bad.State.GetBalance(frozen.DAVault).ToBig(), before.GetBalance(frozen.DAVault).ToBig())
	if bad.State.GetNonce(signed) != before.GetNonce(signed)+1 || actualCost.Cmp(new(big.Int).Add(executionFee, fee)) != 0 || vaultGain.Cmp(fee) != 0 {
		t.Fatal("reverted transaction did not pay actual execution/DA fees", actualCost, executionFee, fee, vaultGain)
	}

	// Independently trace the failed, included transaction against its receipt. Hooks observe
	// intermediate LOGs which the EVM journal deletes upon the enclosing call's revert.
	traceState, err := node.ExecutionChain().StateAt(parent.Root, parent.Number, parent.Time)
	if err != nil {
		t.Fatal(err)
	}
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
	frozen.OriginStorageRoot = traceState.GetStorageRoot(frozen.Origin)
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
	var rootsTouched, leavesTouched int
	var outerRevert []byte
	hooks := &tracing.Hooks{OnExit: func(depth int, output []byte, _ uint64, err error, reverted bool) {
		if depth == 0 && err != nil && reverted {
			outerRevert = bytes.Clone(output)
		}
	}, OnLog: func(l *types.Log) {
		if l.Address != config.Dispatcher || len(l.Topics) < 2 {
			return
		}
		switch l.Topics[0] {
		case dispatch.Events["RootAuthenticated"].ID:
			rootsTouched++
		case dispatch.Events["MessageExecuted"].ID:
			if messageIDs[l.Topics[1]] {
				leavesTouched++
			}
		}
	}}
	if err := execution.ReplayTransactions(t.Context(), node.ExecutionChain(), traceState, parent, bad.Header, frozen, bad.Block.Transactions()[:1], bad.Receipts[:1],
		func(int, *types.Transaction) (*tracing.Hooks, func() error, error) { return hooks, nil, nil }); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(outerRevert, crypto.Keccak256([]byte("InsufficientCallGas()"))[:4]) {
		t.Fatalf("unexpected outer revert data %x", outerRevert)
	}
	if rootsTouched != len(batch.Roots) || leavesTouched != len(messageIDs)-1 {
		t.Fatal("gas-limited call did not enter the batch deeply enough", rootsTouched, leavesTouched)
	}
	// Install the unmodified archive successor to verify the original consensus signature,
	// witness and common EL/CL roots independently of both isolated executions.
	if err := node.ReplayDirectory(t.Context(), history, rec.Header.Height, nil); err != nil || node.Head().ExecutionHash != original[0].Receipt.BlockHash {
		t.Fatal("original NORMAL did not verify", err)
	}
	t.Logf("parent %s H%d, signed success %s; rollback tx %s block %s gas %d/%d execution fee %s DA %s; intermediate roots %d messages %d, durable roots/messages/Earn 0/0/0; successful Earn %s", parent.Hash(), rec.Open.Parent.H, tx.Hash(), failed.Hash(), bad.Block.Hash(), bad.Receipts[0].GasUsed, lo, executionFee, fee, rootsTouched, leavesTouched, earned)
}
