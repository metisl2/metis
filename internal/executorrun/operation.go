package executorrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txmanager"
)

func Transaction(ctx context.Context, out io.Writer, file, permit string, op txmanager.Operation) error {
	svc, err := loadService(file)
	if err != nil {
		return err
	}
	if svc.Execution == nil || svc.Execution.Config == "" {
		return errors.New("missing execution account")
	}
	cfg, err := jsonfile.Strict[scheduler.Configuration](svc.Execution.Config)
	if err != nil {
		return err
	}
	if cfg.Domain.AllowReorg {
		return errors.New("expected irreversible Metis history")
	}
	policy, err := cfg.Recovery.Policy(false)
	if err != nil {
		return err
	}
	w := worker{preview: !op.Apply, cfg: cfg, permit: permit, out: out, diagnostics: io.Discard}
	if op.Action == txmanager.ActionInit {
		c, err := policy.Dial(ctx, cfg.RPC)
		if err != nil {
			return err
		}
		defer c.Close()
		w.client = c
		_, v, err := w.head(ctx)
		if err != nil {
			return err
		}
		return txmanager.Initialize(ctx, cfg.JournalRoot, cfg.Domain, c, v)
	}
	if !op.Apply {
		return w.previewOperation(ctx, out, op, policy)
	}
	if found, e := w.recordedOperation(op, out); e != nil || found {
		return e
	}
	if err = w.open(ctx); err != nil {
		return err
	}
	defer func() { _ = w.manager.Close() }()
	defer w.client.Close()
	p, err := w.operationPermission(op)
	if err != nil {
		return err
	}
	return w.manager.Apply(op, p.Authorization, out, func(out io.Writer) error {
		return w.runOperation(ctx, out, op, p)
	})
}

func (w *worker) previewOperation(ctx context.Context, out io.Writer, op txmanager.Operation, policy txmanager.Policy) error {
	cfg := w.cfg
	m, err := txmanager.ReadOnly(cfg.JournalRoot, cfg.Domain)
	if err != nil {
		return err
	}
	defer func() { _ = m.Close() }()
	w.manager = m
	m.Policy = policy
	if op.Action == txmanager.ActionReport {
		return w.operationReport(out, op.Nonce)
	}
	c, err := policy.Dial(ctx, cfg.RPC)
	if err != nil {
		return err
	}
	w.client = c
	defer c.Close()
	if op.Action != txmanager.ActionReconcile {
		if err = w.loadMethods(); err != nil {
			return err
		}
	}
	p, err := w.operationPermission(op)
	if err != nil {
		return err
	}
	return w.runOperation(ctx, out, op, p)
}

func (w *worker) operationPermission(op txmanager.Operation) (scheduler.Permission, error) {
	if op.Action == txmanager.ActionReconcile {
		return scheduler.Permission{}, nil
	}
	p, err := w.readPermit()
	// Cancellation replay names the original intent and needs no queue.
	// Check delivery settings before Apply can claim an operation ID.
	if err == nil && p.Indexed && (op.Action == txmanager.Replace || op.Action == txmanager.Replay && op.Intent == (common.Hash{})) {
		err = w.validateIndexedQueue()
	}
	return p, err
}

func (w *worker) validateIndexedQueue() error {
	cfg := w.cfg.Indexed
	if cfg == nil || cfg.Queue == "" || cfg.RetrySeconds == 0 || cfg.RetrySeconds > w.cfg.MaxRetrySeconds {
		return errors.New("indexed recovery requires a queue and retry interval")
	}
	return nil
}

func (w *worker) recordedOperation(op txmanager.Operation, out io.Writer) (bool, error) {
	var auth common.Hash
	if op.Action != txmanager.ActionReconcile {
		p, err := jsonfile.Strict[scheduler.Permission](w.permit)
		if err != nil {
			return false, err
		}
		auth = p.Authorization
	}
	return txmanager.RecordedOperation(w.cfg.JournalRoot, w.cfg.Domain, op, auth, out)
}

func (w *worker) operationReport(out io.Writer, n uint64) error {
	m := w.manager
	b, e := m.Task(txmanager.ReceiptKey(n))
	if e == nil {
		_, err := out.Write(b)
		return err
	}
	if !errors.Is(e, pebble.ErrNotFound) {
		return e
	}
	r, e := m.Record(n)
	if e != nil {
		return e
	}
	pending, err := m.PendingSettlement(n)
	if err != nil {
		return err
	}
	version, digest := r.InterruptedCancellation()
	return json.NewEncoder(out).Encode(struct {
		Record            txmanager.PublicRecord
		PendingSettlement bool
		SigningVersion    uint64      `json:",omitempty"`
		SigningDigest     common.Hash `json:",omitzero"`
	}{r.Public(), pending, version, digest})
}

func (w *worker) runOperation(ctx context.Context, out io.Writer, op txmanager.Operation, p scheduler.Permission) error {
	m := w.manager
	r, err := m.Target(op)
	if err != nil {
		return err
	}
	_, v, err := w.head(ctx)
	if err != nil {
		return err
	}

	if op.Action == txmanager.ActionReconcile {
		return w.reconcileOperation(ctx, out, op, r, v)
	}
	if op.Apply {
		n, e := m.Reconcile(ctx, v)
		if e != nil {
			return e
		}

		if n != op.Nonce {
			return txmanager.ErrBusy
		}
	}
	last := r.Versions[len(r.Versions)-1]
	old, err := last.Request()
	if err != nil {
		return err
	}

	if op.Action == txmanager.ActionCancel || last.Purpose == txmanager.CancelPurpose {
		return w.cancelOperation(ctx, out, op, p, r, v, old)
	}
	if p.Authorization != r.Intent.Authorization || old.To() == nil || *old.To() != w.cfg.Dispatcher {
		return txmanager.ErrBusy
	}
	action := r.ManualAction(op.Action)
	tx := old
	if action == txmanager.Replace {
		tx, err = w.repriceOperation(ctx, v, p, r, old)
		if err != nil {
			return err
		}
	}
	if p.Indexed {
		// Bind approval to the messages decoded from the final calldata.
		_, messages, e := w.decodeIndexedCall(tx, r.Intent.Messages)
		if e != nil {
			return e
		}
		w.indexedMessages, w.indexedData = messages, tx.Data()
	}
	if !op.Apply {
		risk, e := m.Preview(ctx, metisFeeChain{w.client}, w.spendingQuote, v, r.Intent, tx)
		if e != nil {
			return e
		}
		return json.NewEncoder(out).Encode(struct {
			Record         txmanager.PublicRecord
			FeeWei, TipWei string
			Reservation    *txmanager.Reservation
		}{r.Public(), tx.GasFeeCap().String(), tx.GasTipCap().String(), risk})
	}
	var hash common.Hash
	if p.Indexed {
		hash, err = w.submitManualMessages(ctx, v, r, tx, action == txmanager.Replace)
	} else {
		hash, err = m.Submit(ctx, v, r.Intent, tx, action == txmanager.Replace)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(map[string]common.Hash{"hash": hash})
}

func (w *worker) repriceOperation(ctx context.Context, v txmanager.View, p scheduler.Permission, r txmanager.Record, old *types.Transaction) (*types.Transaction, error) {
	data := old.Data()
	if p.Indexed {
		members, _, err := w.decodeIndexedCall(old, r.Intent.Messages)
		if err != nil {
			return nil, err
		}
		data, err = w.rebuildIndexedCall(ctx, v, members)
		if err != nil {
			return nil, err
		}
	} else {
		for _, task := range p.Tasks {
			messages, e := w.decodeCall(w.cfg.Source, task.Call, task.AssetServiceGas)
			if e != nil {
				return nil, e
			}
			if slices.Equal(messageIDs(messages), r.Intent.Messages) {
				data = task.Call.Data
				break
			}
		}
	}
	return w.executionTx(ctx, w.manager, v, old.Nonce(), p, func() ([]byte, error) { return data, nil }, r.Intent.Messages, true)
}

// Regenerate only the proof material. The signed envelopes supply every
// member in order, independently of the current queue and scan limit.
func (w *worker) rebuildIndexedCall(ctx context.Context, v txmanager.View, members []batchMember) ([]byte, error) {
	cfg := w.cfg.Indexed
	if cfg == nil || cfg.Directory == "" {
		return nil, errors.New("indexed replacement requires the Ethereum index")
	}
	open := indexer.Open
	if w.preview {
		open = indexer.OpenReadOnly
	}
	x, err := open(cfg.Directory)
	if err != nil {
		return nil, err
	}
	defer func() { _ = x.Close() }()
	round := scanRound{worker: w, index: x, view: v}
	defer func() {
		if round.source != nil {
			round.source.Close()
		}
	}()
	if err = round.resolveOrigin(ctx); err != nil {
		return nil, err
	}
	for i, m := range members {
		root, e := round.domainRoot(m.root.SourceDomain)
		if e != nil {
			return nil, e
		}
		if m.item.Nonce >= root.RootGlobalCount {
			return nil, errWaiting
		}
		members[i].root = root
	}
	return round.batchData(ctx, members)
}

func (w *worker) reconcileOperation(ctx context.Context, out io.Writer, op txmanager.Operation, r txmanager.Record, v txmanager.View) error {
	cfg, m := w.cfg, w.manager
	if !op.Apply {
		n, e := w.client.NonceAtHash(ctx, cfg.Domain.Sender, v.Block.Hash())
		if e != nil {
			return e
		}
		return json.NewEncoder(out).Encode(struct {
			Nonce  uint64
			Record txmanager.PublicRecord
		}{n, r.Public()})
	}

	n, e := m.Reconcile(ctx, v)
	if errors.Is(e, txmanager.ErrUnknownNonce) {
		i, e := m.ResolveExternal(ctx, v, op.Nonce, func(r txmanager.Record, block common.Hash) error {
			for _, id := range r.Intent.Messages {
				if _, err := w.readWord(ctx, cfg.Dispatcher, outcomesSelector, id[:], block); err != nil {
					return err
				}
			}
			return nil
		})
		if e != nil {
			return e
		}
		return json.NewEncoder(out).Encode(i)
	}
	if e != nil {
		return e
	}

	if n > op.Nonce {
		return w.settle(ctx, op.Nonce, out)
	}
	return json.NewEncoder(out).Encode(r.Public())
}

func (w *worker) cancelOperation(ctx context.Context, out io.Writer, op txmanager.Operation, p scheduler.Permission, r txmanager.Record, v txmanager.View, old *types.Transaction) error {
	m := w.manager
	if p.Cancel == nil || p.Cancel.Nonce != op.Nonce || p.Cancel.Intent != op.Intent || p.Authorization == r.Intent.Authorization {
		return errors.New("independent cancellation permission required")
	}
	// Target bound the latest cancellation by digest or signed hash.
	// Reuse the saved fees so Cancel selects that exact request.
	q := txmanager.Quote{Fee: old.GasFeeCap(), Tip: old.GasTipCap()}
	if op.Action == txmanager.Replay || op.Action == txmanager.ActionResumeSigning {
		if p.Authorization != r.Versions[len(r.Versions)-1].Authorization {
			return txmanager.ErrBusy
		}
	} else {
		tip, e := w.client.SuggestGasTipCap(ctx)
		if e != nil {
			return e
		}
		q, e = txmanager.MarketQuote(v.Block.BaseFee, tip, nil, txmanager.Quote{Fee: p.FeeCapWei, Tip: p.TipCapWei}, old, m.Policy.PriceBumpPercent)
		if e != nil {
			return e
		}
	}
	if !op.Apply {
		cancel, candidate := m.CancellationRequest(r, op.Nonce, p.Authorization, q)
		risk, e := m.Preview(ctx, metisFeeChain{w.client}, w.spendingQuote, v, cancel, candidate)
		if e != nil {
			return e
		}
		return json.NewEncoder(out).Encode(struct {
			Record      txmanager.PublicRecord
			Quote       txmanager.Quote
			Reservation *txmanager.Reservation
		}{r.Public(), q, risk})
	}
	hash, err := m.Cancel(ctx, v, op.Nonce, op.Intent, p.Authorization, q.Fee, q.Tip)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(map[string]common.Hash{"hash": hash})
}

func (w *worker) decodeIndexedCall(tx *types.Transaction, expected []common.Hash) ([]batchMember, []scheduler.Message, error) {
	var members []batchMember
	var messages []scheduler.Message
	segments, e := w.executionSegments(tx)
	if e != nil {
		return nil, nil, e
	}
	for _, part := range segments {
		for _, src := range w.sources() {
			domain, e := src.Hash()
			if e != nil {
				return nil, nil, e
			}
			if domain != part.domain {
				continue
			}
			for _, raw := range part.envelopes {
				env, commit, e := bridge.DecodeAppended(src, raw)
				if e != nil {
					return nil, nil, e
				}
				msg, _, e := scheduler.DecodeMessage(src, raw, env.SourceFee.ServiceGasUnits)
				if e != nil {
					return nil, nil, e
				}
				messages = append(messages, msg)
				job := candidate{source: src, item: scheduler.Due{Nonce: env.SourceNonce}, root: bridge.RootIdentity{SourceDomain: domain}}
				members = append(members, batchMember{job, raw, commit, env.SourceFee.ServiceGasUnits})
			}
		}
	}
	if !slices.Equal(messageIDs(messages), expected) {
		return nil, nil, txmanager.ErrBusy
	}
	return members, messages, nil
}

// A manual send can be the first Indexed operation after losing the
// queue. Persist all bindings before submission, even if the reply is lost.
func (w *worker) submitManualMessages(ctx context.Context, v txmanager.View, r txmanager.Record, tx *types.Transaction, replace bool) (common.Hash, error) {
	cfg := w.cfg
	if err := w.authorize(ctx, v, r.Intent, tx); err != nil {
		return common.Hash{}, err
	}
	q, err := scheduler.OpenQueue(cfg.Indexed.Queue, cfg.Domain)
	if err != nil {
		return common.Hash{}, err
	}
	err = w.bindManualMessages(ctx, q, tx.Nonce())
	if err = errors.Join(err, q.Close()); err != nil {
		return common.Hash{}, err
	}
	// Only the journal owns the result once a send may have occurred.
	return w.manager.Submit(ctx, v, r.Intent, tx, replace)
}

func (w *worker) bindManualMessages(ctx context.Context, q *scheduler.Queue, nonce uint64) error {
	now := time.Now()
	round := scanRound{worker: w, manager: w.manager, queue: q, nonce: nonce, now: now, receipts: make(map[uint64]receiptReport)}
	marks, err := round.restoreMessages(ctx, w.indexedMessages)
	if err != nil {
		return err
	}
	retry := now.Add(time.Duration(w.cfg.Indexed.RetrySeconds) * time.Second)
	if marks[0].BlockedReason != "" {
		marks[0].PendingOperation = w.manager.OperationID
	}
	if marks[0].Due.ReadyAt(retry) {
		return q.Reserve(marks, retry, nonce)
	}
	if marks[0].PendingOperation != "" {
		return q.SetPendingOperation(nonce, marks[0].PendingOperation)
	}
	return nil
}

func (w *worker) settle(ctx context.Context, n uint64, out io.Writer) error {
	var b bytes.Buffer
	if err := w.report(ctx, w.manager, n, &b); err != nil {
		return err
	}
	if err := w.manager.Settle(n, b.Bytes()); err != nil {
		return err
	}
	_, err := out.Write(b.Bytes())
	return err
}
