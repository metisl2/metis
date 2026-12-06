package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"slices"
	"time"

	"github.com/spf13/cobra"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/internal/signing"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/executor/signer"
	"github.com/metisl2/metis/executor/txmanager"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"

	metisrpc "github.com/metisl2/metis/rpc"
)

const purpose = "execute"

// Geth LegacyPool admits at most four 32 KiB slots per transaction.
// Two full signature scalars and an extra RLP length byte bound the growth
// from the unsigned type-2 encoding sent to the estimator.
const poolTransactionLimit = 128 << 10
const signatureEncodingGrowth = 2*common.HashLength + 1

type worker struct {
	manager                          *txmanager.Manager
	monitor                          *executionMonitor
	cfg                              scheduler.Configuration
	client                           *ethclient.Client
	method, rangeMethod, batchMethod abi.Method
	permit                           string
	indexedMessages                  []scheduler.Message
	indexedData                      []byte
}

func (w *worker) head(ctx context.Context) (protocol.Head, txmanager.View, error) {
	var commonHead protocol.Head
	err := w.client.Client().CallContext(ctx, &commonHead, "metis_getCommonHead")
	if err != nil {
		return commonHead, txmanager.View{}, err
	}
	header, err := w.client.HeaderByHash(ctx, commonHead.ExecutionHash)
	if err != nil {
		return commonHead, txmanager.View{}, err
	}
	if header.Hash() != commonHead.ExecutionHash || header.Root != commonHead.ExecutionRoot || header.Number.Uint64() != commonHead.E {
		return commonHead, txmanager.View{}, errors.New("execution header differs from common installation")
	}
	return commonHead, txmanager.View{Block: header}, nil
}

func (w *worker) readPermit() (scheduler.Permission, error) {
	p, err := jsonfile.Read[scheduler.Permission](w.permit)
	if err != nil {
		return p, err
	}
	if p.Authorization == (common.Hash{}) || !time.Now().Before(p.Expires) || p.MaxNetworkFeeWei == nil || p.MaxNetworkFeeWei.Sign() < 0 || p.FeeCapWei == nil || p.FeeCapWei.Sign() <= 0 || p.TipCapWei == nil || p.TipCapWei.Sign() < 0 || p.TipCapWei.Cmp(p.FeeCapWei) > 0 || p.GasLimit == 0 {
		return p, errors.New("expired or invalid operator spending permission")
	}
	if p.CumulativeBudgetWei == nil || p.CumulativeBudgetWei.Sign() < 0 || w.cfg.DailyBudgetWei == nil || w.cfg.DailyBudgetWei.Sign() < 0 || w.cfg.MinBalanceWei == nil || w.cfg.MinBalanceWei.Sign() < 0 {
		return p, errors.New("account and authorization spending limits required")
	}
	if p.MaxNetworkFeeWei.Sign() == 0 {
		return p, errors.New("working account spending budget exhausted")
	}
	return p, nil
}

func (w *worker) readWord(ctx context.Context, addr common.Address, signature string, args []byte, block common.Hash) (common.Hash, error) {
	data := append(crypto.Keccak256([]byte(signature))[:4:4], args...)
	raw, err := w.client.CallContractAtHash(ctx, ethereum.CallMsg{To: &addr, Data: data}, block)
	if err != nil {
		return common.Hash{}, err
	}
	if len(raw) != common.HashLength {
		return common.Hash{}, errors.New("invalid contract response")
	}
	return common.BytesToHash(raw), nil
}

var errWaiting = errors.New("message is waiting")
var errNoExecutableTarget = fmt.Errorf("%w: target code unavailable", errWaiting)

func (w *worker) authorize(ctx context.Context, view txmanager.View, intent txmanager.Intent, tx *types.Transaction) error {
	if w.manager != nil {
		err := w.manager.CheckSpend(ctx, view, intent, tx)
		if errors.Is(err, txmanager.ErrBudget) {
			return fmt.Errorf("%w: %w", errWaiting, err)
		}
		return err
	}
	_, err := w.spendingQuote(ctx, view, intent, tx)
	return err
}
func (w *worker) spendingQuote(ctx context.Context, view txmanager.View, intent txmanager.Intent, tx *types.Transaction) (*txmanager.SpendingApproval, error) {
	p, err := w.readPermit()
	if err != nil {
		return nil, err
	}
	if intent.Authorization != p.Authorization || intent.Profile != w.cfg.ProtocolProfile || len(intent.Messages) == 0 || tx.To() == nil || tx.Value().Sign() != 0 || tx.Gas() > p.GasLimit || tx.GasFeeCap().Cmp(p.FeeCapWei) > 0 || tx.GasTipCap().Cmp(p.TipCapWei) > 0 {
		return nil, errors.New("transaction exceeds operator permission")
	}
	head, current, err := w.head(ctx)
	if err != nil {
		return nil, err
	}
	block := view.Block.Hash()
	if current.Block.Hash() != block {
		return nil, errors.New("execution view advanced; replan at the current head")
	}
	if intent.Purpose == txmanager.CancelPurpose {
		if !permittedCancel(p, intent, tx, w.cfg.Domain.Sender) {
			return nil, errors.New("no independent cancellation permission")
		}
		return w.checkBudget(ctx, head, p, tx)
	}
	if intent.Purpose != purpose || *tx.To() != w.cfg.Dispatcher || p.Cancel != nil {
		return nil, errors.New("invalid execution purpose")
	}
	messages, err := w.permittedMessages(p, intent, tx)
	if err != nil {
		return nil, err
	}
	if err = w.deployment(ctx, block); err != nil {
		return nil, err
	}
	if p.MaxMessages != 0 && uint64(len(messages)) > p.MaxMessages || p.MaxCalldataBytes != 0 && uint64(len(tx.Data())) > p.MaxCalldataBytes {
		return nil, fmt.Errorf("%w: message or calldata budget exceeded", errWaiting)
	}
	for _, msg := range messages {
		if err = w.messageReady(ctx, view, msg); err != nil {
			return nil, err
		}
	}
	if err = w.checkReserves(ctx, view, messages); err != nil {
		return nil, err
	}
	return w.checkBudget(ctx, head, p, tx)
}
func (w *worker) permittedMessages(p scheduler.Permission, intent txmanager.Intent, tx *types.Transaction) ([]scheduler.Message, error) {
	if p.Indexed && len(w.indexedMessages) == len(intent.Messages) && bytes.Equal(w.indexedData, tx.Data()) {
		for i, m := range w.indexedMessages {
			if m.ID != intent.Messages[i] {
				return nil, errors.New("indexed message does not match frozen intent")
			}
		}
		return w.indexedMessages, nil
	}
	for _, operation := range p.Tasks {
		if !bytes.Equal(operation.Call.Data, tx.Data()) {
			continue
		}
		messages, err := w.decodeCall(operation.Call, operation.AssetServiceGas)
		if err != nil {
			return nil, err
		}
		if slices.Equal(messageIDs(messages), intent.Messages) {
			return messages, nil
		}
	}
	return nil, errors.New("message has no current spending permission")
}
func (w *worker) decodeCall(call scheduler.Prepared, units uint64) ([]scheduler.Message, error) {
	if w.batchMethod.Sig == scheduler.ExecuteMessagesSignature && bytes.HasPrefix(call.Data, w.batchMethod.ID) {
		return scheduler.DecodeBatch(w.batchMethod, w.sources(), w.cfg.Dispatcher, call)
	}
	if w.rangeMethod.Sig != "" && bytes.HasPrefix(call.Data, w.rangeMethod.ID) {
		return scheduler.DecodeRange(w.rangeMethod, w.cfg.Source, w.cfg.Dispatcher, call)
	}
	msg, err := scheduler.Decode(w.method, w.cfg.Source, w.cfg.Dispatcher, call, units)
	if err != nil {
		return nil, err
	}
	return []scheduler.Message{msg}, nil
}
func (w *worker) sources() []bridge.SourceDomain {
	sources := []bridge.SourceDomain{w.cfg.Source}
	if w.cfg.Indexed != nil {
		sources = append(sources, w.cfg.Indexed.AdditionalSources...)
	}
	return sources
}
func messageIDs(msgs []scheduler.Message) []common.Hash {
	ids := make([]common.Hash, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	return ids
}
func (w *worker) deployment(ctx context.Context, block common.Hash) error {
	code, err := w.client.CodeAtHash(ctx, w.cfg.Dispatcher, block)
	if err != nil {
		return err
	}
	if len(code) == 0 || crypto.Keccak256Hash(code) != w.cfg.DispatcherCodeHash {
		return errors.New("unexpected L2 dispatcher deployment")
	}
	op, err := w.readWord(ctx, genesis.ExecutorRegistryAddress(), "executor()", nil, block)
	if err != nil {
		return err
	}
	if op != common.BytesToHash(w.cfg.Domain.Sender.Bytes()) {
		return errors.New("working account is not the active operator")
	}
	return nil
}
func (w *worker) messageReady(ctx context.Context, view txmanager.View, msg scheduler.Message) error {
	block := view.Block.Hash()
	outcome, err := w.readWord(ctx, w.cfg.Dispatcher, "outcomes(bytes32)", msg.ID[:], block)
	if err != nil {
		return err
	}
	if outcome != (common.Hash{}) {
		return fmt.Errorf("%w: outcome %s", errWaiting, outcome.Big())
	}
	paused, err := w.readWord(ctx, w.cfg.Dispatcher, "deliveryPaused()", nil, block)
	if err != nil {
		return err
	}
	if paused != (common.Hash{}) {
		if msg.GenericTarget != (common.Address{}) {
			return fmt.Errorf("%w: delivery paused", errWaiting)
		}
		retired, err := w.retiredBefore(ctx, view.Block.Hash(), msg)
		if err != nil {
			return err
		}
		if !retired {
			return fmt.Errorf("%w: asset delivery paused", errWaiting)
		}
	}
	if msg.GenericTarget != (common.Address{}) {
		code, err := w.client.CodeAtHash(ctx, msg.GenericTarget, block)
		if err != nil {
			return err
		}
		if addr, ok := types.ParseDelegation(code); ok {
			code, err = w.client.CodeAtHash(ctx, addr, block)
			if err != nil {
				return err
			}
		}
		if len(code) == 0 {
			return errNoExecutableTarget
		}
	}
	return nil
}

func (w *worker) checkBudget(ctx context.Context, head protocol.Head, p scheduler.Permission, tx *types.Transaction) (*txmanager.SpendingApproval, error) {
	if tx.Size()+signatureEncodingGrowth > poolTransactionLimit {
		return nil, fmt.Errorf("%w: transaction exceeds public pool byte limit", errWaiting)
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, err
	}
	var estimate metisrpc.FeeEstimate
	err = w.client.Client().CallContext(ctx, &estimate, "metis_estimateTransactionFees", w.cfg.Domain.Sender, hexutil.Bytes(raw))
	if err != nil {
		if retryableIO(err) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: prospective NORMAL simulation: %w", errWaiting, err)
	}
	if estimate.DAFee == nil || estimate.Total == nil || estimate.Required == nil || estimate.Parent != head.BlockID || estimate.Profile != w.cfg.ProtocolProfile {
		return nil, errors.New("fee simulation used a different parent or profile")
	}
	if uint64(estimate.Gas) > tx.Gas() {
		return nil, fmt.Errorf("%w: required gas exceeds transaction limit", errWaiting)
	}
	balance, err := w.client.BalanceAtHash(ctx, w.cfg.Domain.Sender, head.ExecutionHash)
	if err != nil {
		return nil, err
	}
	if !p.AcceptUnboundedDA {
		return nil, errors.New("permission requires explicit acceptance of unbounded future DA prices")
	}
	margin := new(big.Int)
	if p.DAReserveMarginWei != nil {
		if p.DAReserveMarginWei.Sign() < 0 {
			return nil, errors.New("negative DA reserve margin")
		}
		margin.Set(p.DAReserveMarginWei)
	}
	units, err := execution.MeterDA(tx)
	if err != nil {
		return nil, err
	}
	if uint64(estimate.DAGasUsed) != units {
		return nil, errors.New("fee quote differs from transaction DA meter")
	}
	estimated := estimate.DAFee.ToInt()
	required := new(big.Int).Add(estimate.Required.ToInt(), margin)
	verifiedRequired := new(big.Int).Add(tx.Cost(), estimated)
	if verifiedRequired.Cmp(estimate.Required.ToInt()) != 0 {
		return nil, errors.New("simulated DA and signed-field costs do not match required balance")
	}
	if required.Cmp(p.MaxNetworkFeeWei) > 0 || balance.Cmp(required) < 0 {
		return nil, fmt.Errorf("%w: network fee budget or balance insufficient", errWaiting)
	}
	return &txmanager.SpendingApproval{Balance: balance, Daily: w.cfg.DailyBudgetWei, MinimumBalance: w.cfg.MinBalanceWei, Cumulative: p.CumulativeBudgetWei, DA: &txmanager.DAQuote{Parent: head.BlockID, Profile: estimate.Profile, HeightContext: estimate.HeightContext, EstimatedNetworkFeeWei: estimate.Total.ToInt(), Units: uint64(estimate.DAGasUsed), PriceWei: uint64(estimate.DAGasPrice), EstimateWei: estimated, ReserveWei: new(big.Int).Add(estimated, margin)}}, nil
}

// The approved dispatcher stores retired[domain][asset][version] as an
// identity followed by the exclusive source nonce. Read at the installed hash.
func (w *worker) retiredBefore(ctx context.Context, block common.Hash, msg scheduler.Message) (bool, error) {
	const retiredMappingSlot = 3
	slot := common.BigToHash(big.NewInt(retiredMappingSlot))
	for _, k := range []common.Hash{msg.SourceDomain, msg.Asset.AssetId, common.BigToHash(new(big.Int).SetUint64(uint64(msg.Asset.MappingVersion)))} {
		slot = crypto.Keccak256Hash(k[:], slot[:])
	}
	cutoffSlot := common.BigToHash(new(big.Int).Add(slot.Big(), big.NewInt(1)))
	raw, err := w.client.StorageAtHash(ctx, w.cfg.Dispatcher, cutoffSlot, block)
	if err != nil {
		return false, err
	}
	cutoff := new(big.Int).SetBytes(raw)
	if !cutoff.IsUint64() {
		return false, errors.New("invalid retirement cutoff")
	}
	return msg.SourceNonce < cutoff.Uint64(), nil
}

// Receipt reconciliation and authorized replay of persisted bytes remain
// available when the signing backend or its credentials are unavailable.
type workingKey struct{ cfg scheduler.Configuration }

func (k workingKey) KeyID() string {
	if k.cfg.KMSKeyARN != "" {
		return k.cfg.KMSKeyARN
	}
	return signing.KeystoreID(k.cfg.Domain.Sender)
}
func (k workingKey) SignTx(ctx context.Context, tx *types.Transaction, s types.Signer) (*types.Transaction, error) {
	if k.cfg.KMSKeyARN != "" {
		key, err := signing.OpenKMS(ctx, k.cfg.KMSKeyARN, k.cfg.Domain.Sender)
		if err != nil {
			return nil, err
		}
		return (signer.Transaction{Key: key}).SignTx(ctx, tx, s)
	}
	key, err := signing.OpenKeystore(k.cfg.KeystoreFile, k.cfg.PasswordFile, k.cfg.Domain.Sender)
	if err != nil {
		return nil, err
	}
	return (signer.Transaction{Key: key}).SignTx(ctx, tx, s)
}

func runTransactions(ctx context.Context, cfgFile, permitFile string, report *uint64, replace, cancel bool) (runErr error) {
	cfg, err := jsonfile.Read[scheduler.Configuration](cfgFile)
	if err != nil {
		return err
	}
	var status *executionMonitor
	if report == nil && cfg.Journal != "" {
		status = &executionMonitor{Sender: cfg.Domain.Sender}
		defer func() {
			status.UpdatedAt = time.Now().UTC()
			if runErr != nil {
				status.LastError = runErr.Error()
			}
			runErr = errors.Join(runErr, writeStatus(cfg.Journal+".status.json", status))
		}()
	}
	w := worker{cfg: cfg, permit: permitFile, monitor: status}
	return w.run(ctx, report, replace, cancel)
}

func (w *worker) run(ctx context.Context, report *uint64, replace, cancel bool) error {
	cfg := w.cfg
	if cfg.Domain.AllowReorg || cfg.Source.TargetChainId == nil || cfg.Domain.ChainID == nil || cfg.Source.TargetChainId.Cmp(cfg.Domain.ChainID) != 0 || cfg.ProtocolProfile == (common.Hash{}) || cfg.DispatcherCodeHash == (common.Hash{}) || cfg.FeeLedger == (common.Address{}) || cfg.Dispatcher == (common.Address{}) {
		return errors.New("invalid Metis execution domain")
	}
	c, err := ethclient.DialContext(ctx, cfg.RPC)
	if err != nil {
		return err
	}
	defer c.Close()
	artifact, err := jsonfile.Read[struct{ ABI json.RawMessage }](cfg.DispatcherArtifact)
	if err != nil {
		return err
	}
	api, err := abi.JSON(bytes.NewReader(artifact.ABI))
	if err != nil {
		return err
	}
	method := api.Methods[purpose]
	if method.Sig != scheduler.ExecuteSignature {
		return errors.New("incompatible dispatcher ABI")
	}
	w.client, w.method = c, method
	w.rangeMethod, w.batchMethod = api.Methods["executeRange"], api.Methods["executeMessages"]
	var backend txmanager.Backend
	var authorize txmanager.Authorize
	if report == nil {
		authorize = w.spendingQuote
		if cfg.KMSKeyARN != "" && (cfg.KeystoreFile != "" || cfg.PasswordFile != "") || cfg.KMSKeyARN == "" && (cfg.KeystoreFile == "" || cfg.PasswordFile == "") {
			return errors.New("choose one complete working account backend")
		}
		backend = workingKey{cfg}
	}
	manager, err := txmanager.Open(cfg.Journal, cfg.Domain, metisFeeChain{c}, backend, authorize)
	if err != nil {
		return err
	}
	defer func() { _ = manager.Close() }()
	w.manager = manager
	err = w.transactions(ctx, manager, report, replace, cancel)
	if w.monitor != nil {
		exposure, riskErr := manager.AccountExposure()
		if riskErr == nil {
			w.monitor.Exposure = &exposure
		}
		err = errors.Join(err, riskErr)
	}
	return err
}
func (w *worker) transactions(ctx context.Context, manager *txmanager.Manager, report *uint64, replace, cancel bool) error {
	cfg := w.cfg
	head, view, err := w.head(ctx)
	if err != nil {
		return err
	}
	if w.monitor != nil {
		w.monitor.Head = &head
	}
	next, err := manager.Reconcile(ctx, view)
	if err == nil && w.monitor != nil {
		w.monitor.NextNonce = &next
	}
	if report != nil && (err == nil || errors.Is(err, txmanager.ErrUnknownNonce)) {
		return errors.Join(w.report(ctx, manager, *report, os.Stdout), err)
	}
	if cancel && err == nil {
		p, err := w.readPermit()
		if err != nil {
			return err
		}
		if p.Cancel == nil || p.Cancel.Nonce != next {
			return errors.New("current nonce requires a matching independent cancel permission")
		}
		hash, err := manager.Cancel(ctx, view, next, p.Cancel.Intent, p.Authorization, p.FeeCapWei, p.TipCapWei)
		if hash != (common.Hash{}) {
			fmt.Printf("cancel nonce=%d tx=%s\n", next, hash)
		}
		return err
	}
	if cfg.Indexed != nil && report == nil && (err == nil || errors.Is(err, txmanager.ErrUnknownNonce)) {
		return w.scan(ctx, manager, view, next, err, replace, time.Now())
	}
	if err != nil {
		return err
	}
	return w.prepared(ctx, manager, view, next, replace)
}
func (w *worker) prepared(ctx context.Context, manager *txmanager.Manager, view txmanager.View, next uint64, replace bool) error {
	cfg := w.cfg
	p, err := w.readPermit()
	if err != nil {
		return err
	}
	type job struct {
		task     scheduler.Task
		messages []scheduler.Message
	}
	var jobs []job
	for _, operation := range p.Tasks {
		msg, err := w.decodeCall(operation.Call, operation.AssetServiceGas)
		if err != nil {
			return err
		}
		jobs = append(jobs, job{operation, msg})
	}
	slices.SortStableFunc(jobs, func(a, b job) int { return cmp.Compare(a.messages[0].SourceNonce, b.messages[0].SourceNonce) })
	for _, j := range jobs {
		tx := types.NewTx(&types.DynamicFeeTx{ChainID: cfg.Domain.ChainID, Nonce: next, Gas: p.GasLimit, GasFeeCap: p.FeeCapWei, GasTipCap: p.TipCapWei, To: &cfg.Dispatcher, Data: j.task.Call.Data})
		intent := txmanager.Intent{Purpose: purpose, Profile: cfg.ProtocolProfile, Authorization: p.Authorization, Messages: messageIDs(j.messages)}
		hash, err := manager.Submit(ctx, view, intent, tx, replace)
		if errors.Is(err, errWaiting) || errors.Is(err, txmanager.ErrBudget) || errors.Is(err, txmanager.ErrBusy) {
			fmt.Fprintf(os.Stderr, "%s: %v\n", j.messages[0].ID, err)
			continue
		}
		if hash != (common.Hash{}) {
			fmt.Printf("%s nonce=%d tx=%s\n", j.messages[0].ID, next, hash)
		}
		return err
	}
	return nil
}

type receiptReport struct {
	PendingExposure txmanager.PendingExposure
	AccountExposure txmanager.PendingExposure
	Record          txmanager.Record
	NetworkReceipt  *metisrpc.FeeReceipt
	EarnedWei       *big.Int
	Outcomes        map[common.Hash]*big.Int
	MessageEarned   map[common.Hash]*big.Int
}

func (w *worker) report(ctx context.Context, manager *txmanager.Manager, n uint64, out io.Writer) error {
	result, err := w.receipt(ctx, manager, n)
	if err != nil {
		return err
	}
	result.AccountExposure, err = manager.AccountExposure()
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(result)
}

func (w *worker) receipt(ctx context.Context, manager *txmanager.Manager, n uint64) (receiptReport, error) {
	rec, err := manager.Record(n)
	if err != nil {
		return receiptReport{}, err
	}
	result := receiptReport{Record: rec, PendingExposure: rec.PendingExposure()}
	if rec.Included == nil {
		return result, nil
	}
	if over := rec.Included.DAOverReserveWei; over != nil && over.Sign() > 0 {
		fmt.Fprintf(os.Stderr, "DA fee exceeded reservation: nonce=%d tx=%s authorization=%s overrunWei=%s\n", n, rec.Included.Hash, rec.Included.Authorization, over)
	}
	err = w.client.Client().CallContext(ctx, &result.NetworkReceipt, "eth_getTransactionReceipt", rec.Included.Hash)
	if err != nil {
		return receiptReport{}, err
	}
	r := result.NetworkReceipt
	if r == nil || r.BlockHash != rec.Included.Block || r.TransactionHash != rec.Included.Hash || r.DAFee == nil || r.TotalNetworkFee == nil || new(big.Int).Add(rec.Included.ExecutionFee, r.DAFee.ToInt()).Cmp(r.TotalNetworkFee.ToInt()) != 0 {
		return receiptReport{}, errors.New("receipt inclusion or execution/DA fee mismatch")
	}
	if rec.Included.ActualDAWei != nil && r.DAFee.ToInt().Cmp(rec.Included.ActualDAWei) != 0 {
		return receiptReport{}, errors.New("canonical DA receipt differs from persisted charge")
	}
	executed, err := w.executionEvents(&result)
	if err != nil {
		return receiptReport{}, err
	}
	result.Outcomes = make(map[common.Hash]*big.Int)
	for _, id := range rec.Intent.Messages {
		value, err := w.readWord(ctx, w.cfg.Dispatcher, "outcomes(bytes32)", id[:], r.BlockHash)
		if err != nil {
			return receiptReport{}, err
		}
		result.Outcomes[id] = value.Big()
		if event := executed[id]; event != nil && event.Cmp(result.Outcomes[id]) != 0 {
			return receiptReport{}, errors.New("outcome event differs from installed storage")
		}
	}
	return result, nil
}
func (w *worker) executionEvents(result *receiptReport) (map[common.Hash]*big.Int, error) {
	r := result.NetworkReceipt
	result.EarnedWei = new(big.Int)
	executed := make(map[common.Hash]*big.Int)
	accrued := false
	for _, log := range r.Logs {
		switch {
		case len(log.Topics) == 0:
			continue
		case len(log.Topics) == 2 && log.Address == w.cfg.Dispatcher && log.Topics[0] == crypto.Keccak256Hash([]byte("MessageExecuted(bytes32,uint8)")):
			id := log.Topics[1]
			if !slices.Contains(result.Record.Intent.Messages, id) || len(log.Data) != 32 || executed[id] != nil {
				return nil, errors.New("unexpected message outcome event")
			}
			outcome := new(big.Int).SetBytes(log.Data)
			if outcome.Sign() == 0 {
				return nil, errors.New("empty outcome event")
			}
			executed[id] = outcome
		case log.Address == w.cfg.FeeLedger && log.Topics[0] == crypto.Keccak256Hash([]byte("ExecutorFeeAccrued(uint256)")):
			if len(log.Topics) != 1 || len(log.Data) != 32 || accrued {
				return nil, errors.New("unexpected fee accrual event")
			}
			result.EarnedWei.SetBytes(log.Data)
			accrued = true
		}
	}
	if len(executed) == 0 {
		if accrued {
			return nil, errors.New("fee accrual without an executed message")
		}
		return executed, nil
	}
	return executed, w.allocateEarned(result, executed)
}

func (w *worker) allocateEarned(result *receiptReport, executed map[common.Hash]*big.Int) error {
	parts, err := w.includedMessages(result.Record)
	if err != nil {
		return err
	}
	domains := map[common.Hash]bridge.SourceDomain{}
	for _, d := range w.sources() {
		id, err := d.Hash()
		if err != nil {
			return err
		}
		domains[id] = d
	}
	result.MessageEarned = make(map[common.Hash]*big.Int)
	total := new(big.Int)
	for _, part := range parts {
		domain, ok := domains[part.domain]
		if !ok {
			return errors.New("unapproved included message domain")
		}
		for _, raw := range part.envelopes {
			env, ids, err := bridge.DecodeAppended(domain, raw)
			if err != nil {
				return err
			}
			if executed[ids.MessageID] != nil {
				result.MessageEarned[ids.MessageID] = env.SourceFee.AmountWei
				total.Add(total, env.SourceFee.AmountWei)
			}
		}
	}
	if len(result.MessageEarned) != len(executed) || total.Cmp(result.EarnedWei) != 0 {
		return errors.New("fee ledger accrual differs from actual executed envelopes")
	}
	return nil
}

type receiptSegment struct {
	domain    common.Hash
	envelopes [][]byte
}

func (w *worker) includedMessages(record txmanager.Record) ([]receiptSegment, error) {
	included, err := includedTransaction(record)
	if err != nil {
		return nil, err
	}
	if w.batchMethod.Sig == scheduler.ExecuteMessagesSignature && bytes.HasPrefix(included.Data(), w.batchMethod.ID) {
		batch, err := scheduler.BatchInputs(w.batchMethod, included.Data())
		if err != nil {
			return nil, err
		}
		parts := make([]receiptSegment, len(batch.Ranges))
		for i, r := range batch.Ranges {
			if int64(r.RootIndex) >= int64(len(batch.Roots)) {
				return nil, errors.New("invalid included root index")
			}
			parts[i] = receiptSegment{batch.Roots[r.RootIndex].Identity.SourceDomain, r.Envelopes}
		}
		return parts, nil
	}
	method := w.method
	if w.rangeMethod.Sig == scheduler.ExecuteRangeSignature && bytes.HasPrefix(included.Data(), w.rangeMethod.ID) {
		method = w.rangeMethod
	}
	if len(included.Data()) < 4 || !bytes.Equal(method.ID, included.Data()[:4]) {
		return nil, errors.New("unknown included execution selector")
	}
	args, err := method.Inputs.Unpack(included.Data()[4:])
	if err != nil {
		return nil, err
	}
	var raws [][]byte
	switch method.Sig {
	case scheduler.ExecuteSignature:
		raws = [][]byte{args[2].([]byte)}
	case scheduler.ExecuteRangeSignature:
		raws = args[2].([][]byte)
	default:
		return nil, errors.New("included unexpected dispatcher method")
	}
	root := abi.ConvertType(args[0], new(bridge.RootIdentity)).(*bridge.RootIdentity)
	return []receiptSegment{{root.SourceDomain, raws}}, nil
}

func includedTransaction(record txmanager.Record) (*types.Transaction, error) {
	for _, v := range record.Versions {
		if v.Hash == record.Included.Hash {
			var tx types.Transaction
			if err := tx.UnmarshalBinary(v.Raw); err != nil {
				return nil, err
			}
			return &tx, nil
		}
	}
	return nil, errors.New("included transaction absent from signed versions")
}

func transactionCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "transactions", Short: "Schedule E→M messages and reconcile working-account receipts", Args: cobra.NoArgs}
	flags := cmd.Flags()
	cfg := flags.String("config", "", "execution domain, approved deployment, RPC and signer configuration")
	permit := flags.String("permission", "", "operator-approved stream or calls and spending limit")
	nonce := flags.Uint64("report", 0, "report a durable nonce and its actual message outcomes")
	replace := flags.Bool("replace", false, "explicitly authorize a fee bump for the same business intent")
	cancel := flags.Bool("cancel", false, "submit an independently approved same-nonce cancellation")
	interval := flags.Duration("interval", 0, "repeat execution scans at this interval")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if *cfg == "" || (*permit == "" && !flags.Changed("report")) || *interval < 0 {
			return errors.New("provide config and either permission or report")
		}
		if *cancel && (*replace || flags.Changed("report") || *interval != 0) {
			return errors.New("cancellation is a single explicit operation")
		}
		if flags.Changed("report") {
			return runTransactions(cmd.Context(), *cfg, *permit, nonce, false, false)
		}
		return repeatTransactions(cmd, *cfg, *permit, *replace, *cancel, *interval)
	}
	return cmd
}
func repeatTransactions(cmd *cobra.Command, cfg, permit string, replace, cancel bool, interval time.Duration) error {
	settings, readErr := jsonfile.Read[scheduler.Configuration](cfg)
	if readErr != nil {
		return readErr
	}
	if interval > time.Duration(settings.MaxRetrySeconds)*time.Second {
		return errors.New("MaxRetrySeconds must cover the execution scan interval")
	}
	var failures uint8
	for {
		err := runTransactions(cmd.Context(), cfg, permit, nil, replace, cancel)
		if interval == 0 || errors.Is(err, txmanager.ErrUnknownNonce) || errors.Is(err, txmanager.ErrReorg) {
			return err
		}
		if err != nil {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
		}
		select {
		case <-cmd.Context().Done():
			return cmd.Context().Err()
		case <-time.After(executionDelay(err, interval, settings.MaxRetrySeconds, &failures)):
		}
	}
}

type metisFeeChain struct{ *ethclient.Client }

func (c metisFeeChain) DACharge(ctx context.Context, hash, block common.Hash, executionFee *big.Int) (*big.Int, error) {
	var r *metisrpc.FeeReceipt
	if err := c.Client.Client().CallContext(ctx, &r, "eth_getTransactionReceipt", hash); err != nil {
		return nil, err
	}
	if r == nil || r.BlockHash != block || r.TransactionHash != hash || r.DAFee == nil || r.TotalNetworkFee == nil || new(big.Int).Add(executionFee, r.DAFee.ToInt()).Cmp(r.TotalNetworkFee.ToInt()) != 0 {
		return nil, errors.New("canonical Metis fee receipt mismatch")
	}
	return r.DAFee.ToInt(), nil
}

func permittedCancel(p scheduler.Permission, intent txmanager.Intent, tx *types.Transaction, sender common.Address) bool {
	return p.Cancel != nil && !p.Indexed && len(p.Tasks) == 0 && p.Cancel.Intent == intent.Cancels && p.Cancel.Nonce == tx.Nonce() && *tx.To() == sender && len(tx.Data()) == 0
}
