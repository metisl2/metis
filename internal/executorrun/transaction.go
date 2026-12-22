package executorrun

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/sdk/bridgeclient"
	"github.com/metisl2/metis/txmanager"
)

var (
	originIdentitySelector = abimethod.Selector("identity((uint64,uint64,bytes32,bytes32,bytes32,bytes32))")
)

const purpose = "execute"

// Geth LegacyPool admits at most four 32 KiB slots per transaction.
// Two full signature scalars and an extra RLP length byte bound the growth
// from the unsigned type-2 encoding sent to the estimator.
const poolTransactionLimit = 128 << 10
const signatureEncodingGrowth = 2*common.HashLength + 1

type worker struct {
	beforeBroadcast                  func(context.Context, *types.Transaction) (txmanager.View, error)
	observeAfter                     *scheduler.Reservation
	observeThrough                   time.Time
	preview                          bool
	budgetBlock                      string
	recovery                         txmanager.Action
	manager                          *txmanager.Manager
	monitor                          *telemetry.Worker
	cfg                              scheduler.Configuration
	client                           *ethclient.Client
	method, rangeMethod, batchMethod abi.Method
	permit                           string
	out, diagnostics                 io.Writer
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
	p, err := jsonfile.Strict[scheduler.Permission](w.permit)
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
		return p, txmanager.ErrBudget
	}
	return p, nil
}

func (w *worker) readWord(ctx context.Context, addr common.Address, selector [4]byte, args []byte, block common.Hash) (common.Hash, error) {
	data := append(selector[:], args...)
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
var errDisabled = fmt.Errorf("%w: message disabled", errWaiting)
var errTerminal = fmt.Errorf("%w: message already terminal", errWaiting)
var errNoExecutableTarget = fmt.Errorf("%w: target code unavailable", errWaiting)

func (w *worker) authorize(ctx context.Context, view txmanager.View, intent txmanager.Intent, tx *types.Transaction) error {
	err := w.submission(w.manager).CheckSpend(ctx, view, intent, tx)
	if errors.Is(err, txmanager.ErrBudget) {
		w.budgetBlock = txmanager.Reason(err)
		return fmt.Errorf("%w: %w", errWaiting, err)
	}
	return err
}

func (w *worker) submission(m *txmanager.Manager) txmanager.Submission {
	return txmanager.Submission{Manager: m, Authorize: w.spendingQuote, BeforeBroadcast: w.beforeBroadcast}
}

func (w *worker) spendingQuote(ctx context.Context, view txmanager.View, intent txmanager.Intent, tx *types.Transaction) (*txmanager.SpendingApproval, error) {
	p, err := w.readPermit()
	if err != nil {
		return nil, err
	}
	if !w.recovery.Permitted(p.AllowRebroadcast, p.AllowAutoReplace) {
		return nil, errors.New("recovery permission revoked")
	}
	if intent.Authorization != p.Authorization || intent.ProtocolVersion != w.cfg.ProtocolVersion || len(intent.Messages) == 0 || tx.To() == nil || tx.Value().Sign() != 0 {
		return nil, errors.New("transaction exceeds operator permission")
	}
	if tx.Gas() > p.GasLimit || tx.GasFeeCap().Cmp(p.FeeCapWei) > 0 || tx.GasTipCap().Cmp(p.TipCapWei) > 0 {
		return nil, txmanager.ErrFeeCap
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
	if err := w.checkPendingReserves(ctx, view, tx, messages); err != nil {
		return nil, err
	}
	return w.checkBudget(ctx, head, p, tx)
}

// A new transaction must exclude disabled members. An original signed
// request may keep them only if at least one other member can execute.
func (w *worker) checkPendingReserves(ctx context.Context, view txmanager.View, tx *types.Transaction, messages []scheduler.Message) error {
	var pending []scheduler.Message
	disabled := 0
	for _, msg := range messages {
		err := w.messageReady(ctx, view, msg)
		switch {
		case errors.Is(err, errTerminal):
			continue
		case errors.Is(err, errDisabled):
			disabled++
		case err != nil:
			return err
		}
		// The Owner may lift the restriction before inclusion. Keep all
		// unconsumed members in the original transaction's reserve check.
		pending = append(pending, msg)
	}
	if disabled > 0 {
		if len(pending) == disabled {
			return errDisabled
		}
		r, err := w.manager.Record(tx.Nonce())
		if errors.Is(err, pebble.ErrNotFound) {
			return errDisabled
		}
		if err != nil {
			return err
		}
		last := r.Versions[len(r.Versions)-1]
		encoded, err := tx.MarshalBinary()
		if err != nil {
			return err
		}
		if len(last.Raw) == 0 || (!bytes.Equal(last.Unsigned, encoded) && !bytes.Equal(last.Raw, encoded)) {
			return errDisabled
		}
	}
	if len(pending) == 0 {
		return errTerminal
	}
	return w.checkReserves(ctx, view, pending)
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
		messages, err := w.decodeCall(w.cfg.Source, operation.Call, operation.AssetServiceGas)
		if err != nil {
			return nil, err
		}
		if slices.Equal(messageIDs(messages), intent.Messages) {
			return messages, nil
		}
	}
	return nil, errors.New("message has no current spending permission")
}

func (w *worker) decodeCall(source bridge.SourceDomain, call scheduler.Prepared, units uint64) ([]scheduler.Message, error) {
	if w.batchMethod.Sig == scheduler.ExecuteMessagesSignature && bytes.HasPrefix(call.Data, w.batchMethod.ID) {
		return scheduler.DecodeBatch(w.batchMethod, w.sources(), w.cfg.Dispatcher, call)
	}
	if w.rangeMethod.Sig != "" && bytes.HasPrefix(call.Data, w.rangeMethod.ID) {
		return scheduler.DecodeRange(w.rangeMethod, source, w.cfg.Dispatcher, call)
	}
	msg, err := scheduler.Decode(w.method, source, w.cfg.Dispatcher, call, units)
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
	return nil
}

func (w *worker) dispatcherAt(block common.Hash) bridgeclient.DispatcherView {
	return bridgeclient.DispatcherView{Client: w.client, Dispatcher: w.cfg.Dispatcher, Block: block}
}

func (w *worker) messageReady(ctx context.Context, view txmanager.View, msg scheduler.Message) error {
	state, err := w.dispatcherAt(view.Block.Hash()).Delivery(ctx, msg)
	if err != nil {
		return err
	}
	switch {
	case state.Status.IsTerminal():
		return errTerminal
	case state.Retirement:
		return nil
	case state.Status == bridge.StatusDisabled:
		return errDisabled
	case state.Paused:
		return fmt.Errorf("%w: delivery paused", errWaiting)
	case state.MissingCode:
		return errNoExecutableTarget
	default:
		return nil
	}
}

func checkFunds(required, balance, limit *big.Int) error {
	if required.Cmp(limit) > 0 {
		return fmt.Errorf("%w: %w", errWaiting, txmanager.ErrBudget)
	}
	if balance.Cmp(required) < 0 {
		return fmt.Errorf("%w: %w", errWaiting, txmanager.ErrBalance)
	}
	return nil
}

// NORMAL deducts DA before estimating gas. Check the installed parent's
// next price so that a shortfall cannot masquerade as a failed call.
func (w *worker) nextDAFee(ctx context.Context, head protocol.Head, units uint64) (*big.Int, error) {
	var config protocol.DAFeeConfig
	if err := w.client.Client().CallContext(ctx, &config, "metis_getDAFeeConfig", hexutil.Uint64(head.H)); err != nil {
		return nil, err
	}
	if config.Source.Head != head || config.ProtocolVersion != w.cfg.ProtocolVersion || config.PriceWei == nil || config.PredictionError != "" || config.ExecutionTime == 0 || config.ExecutionTime < head.Time {
		return nil, errors.New("DA quote used a different parent or protocol version")
	}
	return execution.DAFee(units, *config.PriceWei), nil
}

func (w *worker) checkBudget(ctx context.Context, head protocol.Head, p scheduler.Permission, tx *types.Transaction) (*txmanager.SpendingApproval, error) {
	if tx.Size()+signatureEncodingGrowth > poolTransactionLimit {
		return nil, fmt.Errorf("%w: transaction exceeds public pool byte limit", errWaiting)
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
	units, err := execution.MeterDA(tx, protocol.V1Rules().DAEnvelopeUnits)
	if err != nil {
		return nil, err
	}
	cost := tx.Cost()
	minimum := new(big.Int).Add(cost, margin)
	if err := checkFunds(minimum, balance, p.MaxNetworkFeeWei); err != nil {
		return nil, err
	}
	fee, err := w.nextDAFee(ctx, head, units)
	if err != nil {
		return nil, err
	}
	if err := checkFunds(new(big.Int).Add(minimum, fee), balance, p.MaxNetworkFeeWei); err != nil {
		return nil, err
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
	if estimate.DAFee == nil || estimate.Total == nil || estimate.Required == nil || estimate.Parent != head.BlockID || uint64(estimate.ProtocolVersion) != uint64(w.cfg.ProtocolVersion) || estimate.ExecutionTime == 0 || uint64(estimate.ExecutionTime) < head.Time || uint64(estimate.Height) != head.H+1 {
		return nil, errors.New("fee simulation used a different parent or protocol version")
	}
	if estimate.ProductionSource != "auction" && estimate.ProductionSource != "validator" || estimate.Coinbase == (common.Address{}) || uint64(estimate.EstimatedOpenTime) < head.Time || estimate.ExecutionTime < estimate.EstimatedOpenTime || estimate.ExecutionTime-estimate.EstimatedOpenTime > 1 {
		return nil, errors.New("invalid production context for fee simulation")
	}
	if uint64(estimate.Gas) > tx.Gas() {
		return nil, fmt.Errorf("%w: required gas exceeds transaction limit", errWaiting)
	}
	if uint64(estimate.DAGasUsed) != units {
		return nil, errors.New("fee quote differs from transaction DA meter")
	}
	estimated := estimate.DAFee.ToInt()
	if estimated.Cmp(fee) != 0 {
		return nil, errors.New("fee simulation differs from parent DA quote")
	}
	verifiedRequired := new(big.Int).Add(cost, estimated)
	if verifiedRequired.Cmp(estimate.Required.ToInt()) != 0 {
		return nil, errors.New("simulated DA and signed-field costs do not match required balance")
	}
	if err := checkFunds(new(big.Int).Add(minimum, estimated), balance, p.MaxNetworkFeeWei); err != nil {
		return nil, err
	}
	return &txmanager.SpendingApproval{Expires: p.Expires, Balance: balance, Daily: w.cfg.DailyBudgetWei, MinimumBalance: w.cfg.MinBalanceWei, Cumulative: p.CumulativeBudgetWei, DA: &txmanager.DAQuote{EstimatedOpenTime: uint64(estimate.EstimatedOpenTime), ProductionSource: estimate.ProductionSource, Coinbase: estimate.Coinbase, Parent: head.BlockID, ProtocolVersion: w.cfg.ProtocolVersion, ExecutionTime: uint64(estimate.ExecutionTime), EstimatedNetworkFeeWei: estimate.Total.ToInt(), Units: uint64(estimate.DAGasUsed), PriceWei: uint64(estimate.DAGasPrice), EstimateWei: estimated, ReserveWei: new(big.Int).Add(estimated, margin)}}, nil
}

func (w *worker) workingKey() signing.WorkingKey {
	return signing.WorkingKey{Sender: w.cfg.Domain.Sender, KMSKeyARN: w.cfg.KMSKeyARN, KeystoreFile: w.cfg.KeystoreFile, PasswordFile: w.cfg.PasswordFile}
}

func (w *worker) open(ctx context.Context) (result error) {
	cfg := w.cfg
	if cfg.Domain.AllowReorg || cfg.Source.TargetChainId == nil || cfg.Domain.ChainID == nil || cfg.Source.TargetChainId.Cmp(cfg.Domain.ChainID) != 0 || cfg.ProtocolVersion != protocol.ProtocolV1 || cfg.DispatcherCodeHash == (common.Hash{}) || cfg.FeeLedger == (common.Address{}) || cfg.Dispatcher == (common.Address{}) {
		return errors.New("invalid Metis execution domain")
	}
	policy, err := cfg.Recovery.Policy(false)
	if err != nil {
		return err
	}
	c, err := policy.Dial(ctx, cfg.RPC)
	if err != nil {
		return err
	}
	defer func() {
		if result != nil {
			c.Close()
		}
	}()
	w.client = c
	if err = w.loadMethods(); err != nil {
		return err
	}
	var backend txmanager.Backend
	if w.permit != "" {
		key := w.workingKey()
		if err = key.Validate(); err != nil {
			return err
		}
		backend = key
	}
	manager, err := txmanager.Open(cfg.JournalRoot, cfg.Domain, metisFeeChain{c}, backend)
	if err != nil {
		return err
	}
	manager.Policy = policy
	w.manager = manager
	return nil
}

func (w *worker) cycle(ctx context.Context) (result error) {
	w.recovery = ""
	w.budgetBlock = ""
	defer func() {
		enabled := false
		if w.permit != "" {
			_, e := w.readPermit()
			enabled = e == nil && w.recovery != txmanager.Wait
		}
		// A spending refusal is a normal wait for the scheduler, but operators
		// must see it when no other eligible transaction could be submitted.
		status := txmanager.Reason(result)
		if status == "" {
			status = w.budgetBlock
		}
		result = errors.Join(result, w.monitor.Publish(w.manager, w.cfg.DailyBudgetWei, w.cfg.BalanceWarningWei, nil, enabled, status))
	}()
	manager, cfg := w.manager, w.cfg
	_, view, err := w.head(ctx)
	if err != nil {
		return err
	}
	next, reconcileErr := manager.Reconcile(ctx, view)
	balance, balanceErr := w.client.BalanceAtHash(ctx, cfg.Domain.Sender, view.Block.Hash())
	w.monitor.Observe(view, next, reconcileErr, balance, balanceErr)
	// Balance is required for spending, but not for settling an inclusion.
	blocked := errors.Join(reconcileErr, balanceErr)
	if reconcileErr != nil && !errors.Is(reconcileErr, txmanager.ErrUnknownNonce) && !errors.Is(reconcileErr, txmanager.ErrUnattributedPending) {
		return blocked
	}
	n, due, err := manager.Unsettled()
	if err != nil {
		return errors.Join(blocked, err)
	}
	if due {
		if err = w.settle(ctx, n, io.Discard); err != nil {
			return errors.Join(blocked, err)
		}
	}
	if cfg.Indexed != nil {
		return w.scan(ctx, manager, view, next, reconcileErr, balanceErr, time.Now())
	}
	if blocked != nil || w.permit == "" {
		return blocked
	}
	return w.prepared(ctx, manager, view, next)
}

func (w *worker) planRecovery(view txmanager.View, r txmanager.Record, p scheduler.Permission) error {
	if len(r.Versions) == 0 {
		return nil
	}
	last := r.Versions[len(r.Versions)-1]
	tx, e := last.Request()
	if e != nil {
		return e
	}
	if p.Authorization != r.Intent.Authorization {
		w.recovery = txmanager.Wait
		return nil
	}
	now := time.Now()
	overBase := view.Block.BaseFee.Cmp(tx.GasFeeCap()) > 0
	w.recovery = r.Decide(now, w.manager.Policy, p.AllowRebroadcast, p.AllowAutoReplace, overBase)
	return nil
}

// A signed batch with a restricted member may only use its original bytes.
// Re-evaluate ordinary first-send or replay permission before any new quote.
func (w *worker) keepSigned(view txmanager.View, r txmanager.Record, p scheduler.Permission) error {
	if w.recovery != txmanager.Replace {
		return nil
	}
	p.AllowAutoReplace = false
	return w.planRecovery(view, r, p)
}

// Prepared calls do not pass through indexed batch selection. Check the
// matching signed task before requesting a replacement quote. Spending
// preflight still checks every member before submission.
func (w *worker) checkPreparedReplacement(ctx context.Context, view txmanager.View, r txmanager.Record, p scheduler.Permission, messages []scheduler.Message) error {
	if w.recovery != txmanager.Replace {
		return nil
	}
	for _, msg := range messages {
		err := w.messageReady(ctx, view, msg)
		if errors.Is(err, errDisabled) {
			return w.keepSigned(view, r, p)
		}
		if err != nil && !errors.Is(err, errWaiting) {
			return err
		}
	}
	return nil
}

func (w *worker) executionTx(ctx context.Context, m *txmanager.Manager, v txmanager.View, n uint64, p scheduler.Permission, calldata func() ([]byte, error), ids []common.Hash, replace bool) (*types.Transaction, error) {
	var old *types.Transaction
	r, err := m.Record(n)
	if err == nil {
		last := r.Versions[len(r.Versions)-1]
		if !slices.Equal(r.Intent.Messages, ids) || last.Purpose == txmanager.CancelPurpose || r.Intent.Authorization != p.Authorization {
			return nil, txmanager.ErrBusy
		}
		old, err = last.Request()
		if err != nil {
			return nil, err
		}
		if !replace {
			return old, nil
		}
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return nil, err
	}
	tip, err := w.client.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, err
	}
	q, err := txmanager.MarketQuote(v.Block.BaseFee, tip, nil, txmanager.Quote{Tip: p.TipCapWei, Fee: p.FeeCapWei}, old, m.Policy.PriceBumpPercent)
	if errors.Is(err, txmanager.ErrFeeCap) && w.recovery == txmanager.Replace && r.ReplayAfterFeeCap(time.Now(), m.Policy, p.AllowRebroadcast, old, v.Block.BaseFee, nil) {
		w.recovery = txmanager.Replay
		return old, nil
	}
	if err != nil {
		return nil, err
	}
	// Only a new transaction or an affordable replacement needs a fresh proof.
	data, err := calldata()
	if err != nil {
		return nil, err
	}
	return types.NewTx(&types.DynamicFeeTx{ChainID: w.cfg.Domain.ChainID, Nonce: n, Gas: p.GasLimit, GasFeeCap: q.Fee, GasTipCap: q.Tip, To: &w.cfg.Dispatcher, Data: data}), nil
}

// Only a preflight spending refusal may change an automatic bump into
// replay. Submit may already have persisted a new signing request.
func (w *worker) authorizeExecution(ctx context.Context, view txmanager.View, p scheduler.Permission, intent txmanager.Intent, tx *types.Transaction) (*types.Transaction, error) {
	err := w.authorize(ctx, view, intent, tx)
	if w.recovery != txmanager.Replace || !errors.Is(err, txmanager.ErrBudget) {
		return tx, err
	}
	r, e := w.manager.Record(tx.Nonce())
	if e != nil {
		return nil, e
	}
	old, e := r.Versions[len(r.Versions)-1].Request()
	if e != nil {
		return nil, e
	}
	if !r.ReplayAfterFeeCap(time.Now(), w.manager.Policy, p.AllowRebroadcast, old, view.Block.BaseFee, nil) {
		return nil, err
	}
	if p.Indexed {
		// The bump may have regenerated proofs at a newer origin.
		_, messages, e := w.decodeIndexedCall(old, intent.Messages)
		if e != nil {
			return nil, e
		}
		w.indexedMessages, w.indexedData = messages, old.Data()
	}
	w.recovery = txmanager.Replay
	return old, w.authorize(ctx, view, intent, old)
}

type preparedJob struct {
	task     scheduler.Task
	messages []scheduler.Message
}

// Validate every authorized call before submitting the first one.
func (w *worker) preparedJobs(tasks []scheduler.Task) ([]preparedJob, error) {
	jobs := make([]preparedJob, 0, len(tasks))
	for _, task := range tasks {
		messages, err := w.decodeCall(w.cfg.Source, task.Call, task.AssetServiceGas)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, preparedJob{task, messages})
	}
	slices.SortStableFunc(jobs, func(a, b preparedJob) int {
		return cmp.Compare(a.messages[0].SourceNonce, b.messages[0].SourceNonce)
	})
	return jobs, nil
}

func (w *worker) prepared(ctx context.Context, manager *txmanager.Manager, view txmanager.View, next uint64) error {
	cfg := w.cfg
	p, err := w.readPermit()
	if err != nil {
		return err
	}
	r, err := manager.Record(next)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return err
	}
	if err = w.planRecovery(view, r, p); err != nil || w.recovery == txmanager.Wait {
		return err
	}
	jobs, err := w.preparedJobs(p.Tasks)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		ids := messageIDs(j.messages)
		if slices.Equal(r.Intent.Messages, ids) {
			if err := w.checkPreparedReplacement(ctx, view, r, p, j.messages); err != nil || w.recovery == txmanager.Wait {
				return err
			}
		}
		tx, err := w.executionTx(ctx, manager, view, next, p, func() ([]byte, error) { return j.task.Call.Data, nil }, ids, w.recovery == txmanager.Replace)
		if errors.Is(err, txmanager.ErrBusy) {
			continue
		}
		if err != nil {
			return err
		}
		intent := txmanager.Intent{Purpose: purpose, ProtocolVersion: cfg.ProtocolVersion, Authorization: p.Authorization, Messages: ids}
		var hash common.Hash
		if w.recovery == txmanager.Replace {
			tx, err = w.authorizeExecution(ctx, view, p, intent, tx)
		}
		if err == nil {
			hash, err = w.submission(manager).Submit(ctx, view, intent, tx, w.recovery == txmanager.Replace)
		}
		if err == nil || errors.Is(err, txmanager.ErrBudget) {
			w.budgetBlock = txmanager.Reason(err)
		}
		if errors.Is(err, errWaiting) || errors.Is(err, txmanager.ErrBudget) || errors.Is(err, txmanager.ErrBusy) {
			_, _ = fmt.Fprintf(w.diagnostics, "%s: %v\n", j.messages[0].ID, err)
			continue
		}
		if hash != (common.Hash{}) {
			_, _ = fmt.Fprintf(w.out, "%s nonce=%d tx=%s\n", j.messages[0].ID, next, hash)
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
	Statuses        map[common.Hash]bridge.MessageStatus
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
	return json.NewEncoder(out).Encode(struct {
		*receiptReport
		Record txmanager.PublicRecord
	}{&result, result.Record.Public()})
}

// Account settlement can precede queue recovery by more than the node's
// retention window. Only an absent report requires historical RPC reads.
func (w *worker) queueReceipt(ctx context.Context, m *txmanager.Manager, n uint64, rec txmanager.Record) (receiptReport, error) {
	data, err := m.Task(txmanager.ReceiptKey(n))
	if errors.Is(err, pebble.ErrNotFound) {
		return w.receipt(ctx, m, n)
	}
	if err != nil {
		return receiptReport{}, err
	}
	return decodeSettlement(data, rec)
}

func decodeSettlement(data []byte, rec txmanager.Record) (receiptReport, error) {
	var saved receiptReport
	if err := json.Unmarshal(data, &saved); err != nil {
		return receiptReport{}, err
	}
	inc := saved.Record.Included
	if inc == nil || inc.Hash != rec.Included.Hash || inc.Block != rec.Included.Block || saved.Record.ID != rec.ID || !slices.Equal(saved.Record.Intent.Messages, rec.Intent.Messages) {
		return receiptReport{}, errors.New("settlement differs from nonce journal")
	}
	if err := validateNetworkReceipt(rec, saved.NetworkReceipt); err != nil {
		return receiptReport{}, err
	}
	for _, id := range rec.Intent.Messages {
		if status, ok := saved.Statuses[id]; !ok || status > bridge.StatusDisabled {
			return receiptReport{}, errors.New("settlement missing or invalid message status")
		}
	}
	return saved, nil
}

func validateNetworkReceipt(rec txmanager.Record, r *metisrpc.FeeReceipt) error {
	if r == nil || r.BlockHash != rec.Included.Block || r.TransactionHash != rec.Included.Hash || r.DAFee == nil || r.TotalNetworkFee == nil || new(big.Int).Add(rec.Included.ExecutionFee, r.DAFee.ToInt()).Cmp(r.TotalNetworkFee.ToInt()) != 0 {
		return errors.New("receipt inclusion or execution/DA fee mismatch")
	}
	if rec.Included.ActualDAWei != nil && r.DAFee.ToInt().Cmp(rec.Included.ActualDAWei) != 0 {
		return errors.New("canonical DA receipt differs from persisted charge")
	}
	return nil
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
		_, _ = fmt.Fprintf(w.diagnostics, "DA fee exceeded reservation: nonce=%d tx=%s authorization=%s overrunWei=%s\n", n, rec.Included.Hash, rec.Included.Authorization, over)
	}
	err = w.client.Client().CallContext(ctx, &result.NetworkReceipt, "eth_getTransactionReceipt", rec.Included.Hash)
	if err != nil {
		return receiptReport{}, err
	}
	r := result.NetworkReceipt
	if err := validateNetworkReceipt(rec, r); err != nil {
		return receiptReport{}, err
	}
	var executed map[common.Hash]bridge.MessageStatus
	if rec.Included.External {
		result.EarnedWei = new(big.Int)
	} else {
		executed, err = w.executionEvents(&result)
	}
	if err != nil {
		return receiptReport{}, err
	}
	result.Statuses = make(map[common.Hash]bridge.MessageStatus)
	for _, id := range rec.Intent.Messages {
		value, err := w.dispatcherAt(r.BlockHash).MessageStatus(ctx, id)
		if err != nil {
			return receiptReport{}, err
		}
		result.Statuses[id] = value
		if event, ok := executed[id]; ok && event != value {
			return receiptReport{}, errors.New("execution event differs from installed status")
		}
	}
	return result, nil
}

func (w *worker) executionEvents(result *receiptReport) (map[common.Hash]bridge.MessageStatus, error) {
	r := result.NetworkReceipt
	result.EarnedWei = new(big.Int)
	executed := make(map[common.Hash]bridge.MessageStatus)
	accrued := false
	for _, log := range r.Logs {
		switch {
		case len(log.Topics) == 0:
			continue
		case len(log.Topics) == 2 && log.Address == w.cfg.Dispatcher && log.Topics[0] == crypto.Keccak256Hash([]byte("MessageExecuted(bytes32,uint8)")):
			id := log.Topics[1]
			if _, seen := executed[id]; seen || !slices.Contains(result.Record.Intent.Messages, id) || len(log.Data) != 32 {
				return nil, errors.New("unexpected message outcome event")
			}
			status, err := bridge.DecodeMessageStatus(new(big.Int).SetBytes(log.Data))
			if err != nil || !status.IsTerminal() {
				return nil, errors.New("non-terminal execution event")
			}
			executed[id] = status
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

func (w *worker) allocateEarned(result *receiptReport, executed map[common.Hash]bridge.MessageStatus) error {
	included, err := includedTransaction(result.Record)
	if err != nil {
		return err
	}
	messages := result.Record.Intent.Messages
	envelopes, err := w.recordedEnvelopes(included, messages)
	if err != nil {
		return err
	}
	result.MessageEarned = make(map[common.Hash]*big.Int)
	total := new(big.Int)
	for i, env := range envelopes {
		id := messages[i]
		if _, ok := executed[id]; ok {
			result.MessageEarned[id] = env.SourceFee.AmountWei
			total.Add(total, env.SourceFee.AmountWei)
		}
	}
	if len(result.MessageEarned) != len(executed) || total.Cmp(result.EarnedWei) != 0 {
		return errors.New("fee ledger accrual differs from actual executed envelopes")
	}
	return nil
}

// Queue recovery and settlement follow the ordered journal intent even after an
// operator removes a source from the active scheduling configuration.
func (w *worker) recordedEnvelopes(tx *types.Transaction, expected []common.Hash) ([]bridge.Envelope, error) {
	parts, err := w.executionSegments(tx)
	if err != nil {
		return nil, err
	}
	envelopes := make([]bridge.Envelope, 0, len(expected))
	for _, part := range parts {
		for _, raw := range part.envelopes {
			if len(envelopes) >= len(expected) {
				return nil, errors.New("extra envelope in journaled delivery")
			}
			env, err := bridge.DecodeRecordedDelivery(part.domain, expected[len(envelopes)], raw)
			if err != nil {
				return nil, err
			}
			envelopes = append(envelopes, env)
		}
	}
	if len(envelopes) != len(expected) {
		return nil, errors.New("incomplete journaled delivery")
	}
	return envelopes, nil
}

type executionSegment struct {
	domain    common.Hash
	envelopes [][]byte
}

func (w *worker) executionSegments(tx *types.Transaction) ([]executionSegment, error) {
	if w.batchMethod.Sig == scheduler.ExecuteMessagesSignature && bytes.HasPrefix(tx.Data(), w.batchMethod.ID) {
		batch, err := scheduler.BatchInputs(w.batchMethod, tx.Data())
		if err != nil {
			return nil, err
		}
		parts := make([]executionSegment, len(batch.Ranges))
		for i, r := range batch.Ranges {
			if int64(r.RootIndex) >= int64(len(batch.Roots)) {
				return nil, errors.New("invalid execution root index")
			}
			parts[i] = executionSegment{batch.Roots[r.RootIndex].Identity.SourceDomain, r.Envelopes}
		}
		return parts, nil
	}
	method := w.method
	if w.rangeMethod.Sig == scheduler.ExecuteRangeSignature && bytes.HasPrefix(tx.Data(), w.rangeMethod.ID) {
		method = w.rangeMethod
	}
	if len(tx.Data()) < 4 || !bytes.Equal(method.ID, tx.Data()[:4]) {
		return nil, errors.New("unknown execution selector")
	}
	args, err := method.Inputs.Unpack(tx.Data()[4:])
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
		return nil, errors.New("unexpected dispatcher method")
	}
	root := abi.ConvertType(args[0], new(bridge.RootTuple)).(*bridge.RootTuple).Identity()
	return []executionSegment{{root.SourceDomain, raws}}, nil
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

func (w *worker) loadMethods() error {
	cfg := w.cfg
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
	w.method = method
	w.rangeMethod, w.batchMethod = api.Methods["executeRange"], api.Methods["executeMessages"]
	return nil
}
