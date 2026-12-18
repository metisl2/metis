package dapublisher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/txmanager"
)

type envelope struct {
	Task
	Domain         txmanager.Domain
	Network, Route string
}

func Enqueue(out io.Writer, file string, t Task) error {
	c, err := jsonfile.Strict[Configuration](file)
	if err != nil {
		return err
	}
	if c.TaskDirectory == "" || c.Domain.Validate() != nil || !c.Domain.AllowReorg || c.Network == "" || c.Route == "" || t.BatchID == (common.Hash{}) || t.Index >= da.MaxBatchBlobs {
		return errors.New("invalid task configuration")
	}
	if err = os.MkdirAll(c.TaskDirectory, 0700); err != nil {
		return err
	}
	e := envelope{t, c.Domain, c.Network, c.Route}
	path := filepath.Join(c.TaskDirectory, fmt.Sprintf("%s-%d.json", t.BatchID, t.Index))
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(c.TaskDirectory, ".incoming-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Link(f.Name(), path); errors.Is(err, os.ErrExist) {
		existing, e := os.ReadFile(path) // #nosec G304 -- configured directory and canonical task name.
		if e != nil || !bytes.Equal(existing, b) {
			return errors.New("conflicting queued task")
		}
	} else if err != nil {
		return err
	}
	dir, err := os.Open(c.TaskDirectory)
	if err != nil {
		return err
	}
	if err = errors.Join(dir.Sync(), dir.Close()); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct{ Queued Task }{t})
}

func (a *account) ingest() error {
	if err := os.MkdirAll(a.TaskDirectory, 0700); err != nil {
		return err
	}
	dir, err := os.Open(a.TaskDirectory)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	var permission Permission
	var waiting error
	for {
		names, err := dir.Readdirnames(32)
		if len(names) == 0 && errors.Is(err, io.EOF) {
			return waiting
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		for _, name := range names {
			if !strings.HasSuffix(name, ".json") {
				continue
			}

			err = a.acceptTask(name, &permission)
			if errors.Is(err, errOutsidePermission) {
				waiting = err
				continue
			}
			return err
		}
	}
}

var errOutsidePermission = errors.New("publication position outside permission")

func (a *account) acceptTask(name string, permission *Permission) error {
	path := filepath.Join(a.TaskDirectory, name)
	e, err := jsonfile.Strict[envelope](path)
	a.intake = &intake{Task: e.Task, State: "waiting"}
	if err != nil || !reflect.DeepEqual(e.Domain, a.Domain) || e.Network != a.Network || e.Route != a.Route || e.BatchID == (common.Hash{}) || e.Index >= da.MaxBatchBlobs || name != fmt.Sprintf("%s-%d.json", e.BatchID, e.Index) {
		a.intake.State = "rejected"
		if err = os.Rename(path, path+".rejected"); err != nil {
			return err
		}
		return errors.New("rejected publication task")
	}
	if a.permit != "" {
		if permission.FirstIndex == nil {
			*permission, err = a.permissionFor(nil)
			if err != nil {
				return err
			}
		}
		if !permission.covers(e.Index) {
			return errOutsidePermission
		}
	}
	o := publicationObservation{BatchID: e.BatchID, Index: e.Index, Publisher: a.Domain.Sender, Target: a.view.SettlementTarget, Network: a.view.Network}
	if err = o.load(a.manager); err != nil {
		return err
	}
	if err = o.saveTracked(a.manager, true); err != nil {
		return err
	}
	a.intake.State = "accepted"
	return os.Remove(path)
}

func loadAccount(file, permit string) (*account, error) {
	c, err := jsonfile.Strict[Configuration](file)
	if err != nil {
		return nil, err
	}
	return configuredAccount(c, permit)
}

func configuredAccount(c Configuration, permit string) (*account, error) {
	if c.Network == "" || c.Route == "" {
		return nil, errors.New("missing approved network or route")
	}
	image, err := genesis.BuildInstalled(c.Network, "contracts/out")
	if err != nil {
		return nil, err
	}
	return &account{Configuration: c, permit: permit, readView: func(ctx context.Context) (settlementView, error) {
		return readSettlementView(ctx, c.Route, image)
	}}, nil
}

func Run(ctx context.Context, out io.Writer, file, permit string, t *Task) error {
	a, err := loadAccount(file, permit)
	if err != nil {
		return err
	}
	return a.run(ctx, out, t)
}

func (a *account) run(ctx context.Context, out io.Writer, t *Task) error {
	if t == nil && a.TaskDirectory == "" {
		return errors.New("missing TaskDirectory")
	}
	if t != nil {
		if t.BatchID == (common.Hash{}) || t.Index >= da.MaxBatchBlobs || a.permit == "" {
			return errors.New("batch and permission required")
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
	}
	defer a.close()
	if err := a.open(ctx, false); err != nil {
		return err
	}
	if a.StatusFile == "" {
		a.StatusFile = a.JournalRoot + "." + a.Domain.Sender.Hex() + ".status.json"
	}
	monitor, err := telemetry.StartWorker(a.MetricsListen, a.StatusFile, "publisher")
	if err != nil {
		return err
	}
	defer monitor.Close()
	if t == nil {
		observer := account{Configuration: a.Configuration, readView: a.readView, client: a.client}
		monitor.WatchBalance(ctx, a.manager.Policy, func(ctx context.Context) (*big.Int, error) {
			if err := observer.sample(ctx); err != nil {
				return nil, err
			}
			return observer.client.BalanceAtHash(ctx, observer.Domain.Sender, observer.view.Head.Hash())
		})
	}
	return a.poll(ctx, out, t, monitor)
}

func (a *account) poll(ctx context.Context, out io.Writer, t *Task, monitor *telemetry.Worker) error {
	var after string
	for {
		err := a.round(ctx, t, &after, monitor)

		if e := a.publishStatus(monitor, err); e != nil {
			return e
		}
		if t != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				_ = json.NewEncoder(out).Encode(map[string]string{"state": "pending"})
				return context.DeadlineExceeded
			}
			switch {
			case errors.Is(err, errViewChanged):
				continue
			case errors.Is(err, txmanager.ErrNewView), errors.Is(err, l1source.ErrReferencePending):
				// Give a lagging RPC time to catch up before resampling.
			case err != nil || a.task != nil && a.task.Included != nil:
				return a.publishResult(out, *t, err)
			}
		}
		delay := a.manager.Policy.PollInterval
		if t != nil {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			if t != nil {
				_ = json.NewEncoder(out).Encode(map[string]string{"state": "pending"})
				return ctx.Err()
			}
			return nil
		case <-time.After(delay):
		}
	}
}

func (a *account) publishStatus(monitor *telemetry.Worker, err error) error {
	task, e := json.Marshal(struct {
		*publicationObservation
		Intake *intake `json:",omitempty"`
	}{a.task, a.intake})
	if e != nil {
		return e
	}
	enabled := false
	if a.permit != "" {
		_, approvalErr := a.permission()
		enabled = approvalErr == nil
	}
	reason := txmanager.Reason(err)
	if reason == "" && a.task != nil && a.task.operatorRecoveryRequired {
		reason = "operator_recovery_required"
	}
	return monitor.Publish(a.manager, a.DailyBudgetWei, a.BalanceWarningWei, task, enabled, reason)
}

func (a *account) publishResult(out io.Writer, t Task, err error) error {
	if err != nil {
		var timeout interface{ Timeout() bool }
		if errors.As(err, &timeout) && timeout.Timeout() {
			_ = json.NewEncoder(out).Encode(map[string]string{"state": "pending"})
		}
		return err
	}

	snapshot, e := a.manager.Snapshot(0, nil)
	if e != nil {
		return e
	}
	return json.NewEncoder(out).Encode(struct {
		BatchID common.Hash `json:"batchID"`
		Index   uint32      `json:"index"`
		Carrier common.Hash `json:"carrierTxHash"`
		Pending bool        `json:"accountPending"`
	}{t.BatchID, t.Index, a.task.Included.TxHash, snapshot.Pending != 0 || snapshot.Frozen != nil})
}

func (a *account) round(parent context.Context, t *Task, after *string, monitor *telemetry.Worker) (result error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	a.task = nil
	if err := a.sample(ctx); err != nil {
		return err
	}
	view := txmanager.View{Block: a.view.Head}
	n, reconcileErr := a.manager.Reconcile(ctx, view)
	balance, balanceErr := a.client.BalanceAtHash(ctx, a.Domain.Sender, view.Block.Hash())
	monitor.Observe(view, n, reconcileErr, balance, balanceErr)
	if balanceErr != nil {
		defer func() { result = errors.Join(balanceErr, result) }()
	}
	// A balance outage disables spending but leaves the reconciled nonce
	// and the independent finality check available to every observer.
	process := func(ctx context.Context, task Task, observeOnly bool) error {
		if !observeOnly && balanceErr == nil {
			return a.process(ctx, task, n, reconcileErr, txmanager.Operation{})
		}
		observer := *a
		observer.permit = ""
		observer.rotating = observeOnly
		err := observer.process(ctx, task, n, reconcileErr, txmanager.Operation{})
		if a.task == nil {
			a.task = observer.task
		}
		return err
	}
	if t != nil {
		return process(ctx, *t, false)
	}
	ingestErr := a.ingest()
	defer func() { result = errors.Join(ingestErr, result) }()
	var primaryErr error
	var occupied bool
	if reconcileErr == nil {
		r, err := a.manager.Record(n)
		if err == nil && r.Intent.Publication != nil {
			occupied = true
			p := r.Intent.Publication
			if p.Target != a.view.Key() {
				// A different target blocks spending, not finality checks.
				primaryErr = txmanager.ErrBusy
			} else {
				primaryErr = process(ctx, Task{p.BatchID, p.Index}, false)
			}
		} else if err != nil && !errors.Is(err, pebble.ErrNotFound) {
			return err
		}
	}
	key, err := a.manager.NextTask(*after)
	if err != nil || key == "" {
		return errors.Join(primaryErr, reconcileErr, err)
	}
	*after = key
	if a.task != nil && key == a.task.key() {
		return primaryErr
	}
	raw, err := a.manager.Task(key)
	if err != nil {
		return errors.Join(primaryErr, err)
	}
	var o publicationObservation
	if err = json.Unmarshal(raw, &o); err != nil {
		return errors.Join(primaryErr, err)
	}
	if o.Target != a.view.SettlementTarget || o.Network != a.view.Network || o.Publisher != a.Domain.Sender || key != o.key() {
		return errors.Join(primaryErr, txmanager.ErrBusy)
	}
	if occupied {
		// Rotate through coverage independently of the lowest unresolved nonce.
		// Only the priority task may sign or broadcast in this round.
		// Coverage and finality each get a fresh RPC window even after
		// the send deadline expires. Shutdown still cancels both.
		return errors.Join(primaryErr, process(parent, Task{o.BatchID, o.Index}, true))
	}
	return process(ctx, Task{o.BatchID, o.Index}, false)
}

func Transaction(ctx context.Context, out io.Writer, file, permit string, op txmanager.Operation) error {
	if !op.Apply && op.Action != txmanager.ActionInit {
		return previewTransaction(ctx, out, file, permit, op)
	}
	c, err := jsonfile.Strict[Configuration](file)
	if err != nil {
		return err
	}
	var auth common.Hash
	if permit != "" {
		p, e := jsonfile.Strict[Permission](permit)
		if e != nil {
			return e
		}
		auth = p.Authorization
	}
	if op.Apply {
		if found, e := txmanager.RecordedOperation(c.JournalRoot, c.Domain, op, auth, out); e != nil || found {
			return e
		}
	}
	a, err := configuredAccount(c, permit)
	if err != nil {
		return err
	}
	defer a.close()
	if err = a.open(ctx, op.Action == txmanager.ActionInit); err != nil || op.Action == txmanager.ActionInit {
		return err
	}
	if err = a.sample(ctx); err != nil {
		return err
	}
	return a.manager.Apply(op, auth, out, func(out io.Writer) error {
		return a.applyTransaction(ctx, out, op)
	})
}

func previewTransaction(ctx context.Context, out io.Writer, file, permit string, op txmanager.Operation) error {
	c, err := jsonfile.Strict[Configuration](file)
	if err != nil {
		return err
	}
	m, err := txmanager.ReadOnly(c.JournalRoot, c.Domain)
	if err != nil {
		return err
	}
	defer func() { _ = m.Close() }()
	r, err := m.Target(op)
	if err != nil {
		return err
	}
	if op.Action == txmanager.ActionReport {
		// Only the local DA report identifies an outstanding signing request.
		if version, digest := r.InterruptedPublication(); version != 0 {
			return json.NewEncoder(out).Encode(struct {
				txmanager.PublicRecord
				SigningVersion uint64
				SigningDigest  common.Hash
			}{r.Public(), version, digest})
		}
		return json.NewEncoder(out).Encode(r.Public())
	}
	a, err := configuredAccount(c, permit)
	if err != nil {
		return err
	}
	defer a.close()
	m.Policy, err = c.Recovery.Policy(true)
	if err != nil {
		return err
	}
	a.client, err = m.Policy.Dial(ctx, c.RPC)
	if err != nil {
		return err
	}
	if err = a.sample(ctx); err != nil {
		return err
	}
	a.manager = m
	defer func() { a.manager = nil }()
	return a.preview(ctx, out, op, r)
}

func (a *account) preview(ctx context.Context, out io.Writer, op txmanager.Operation, r txmanager.Record) error {
	m := a.manager
	if op.RetireUnexposed {
		return a.retire(ctx, out, op, r)
	}
	if op.Action == txmanager.ActionReconcile {
		n, e := a.client.NonceAtHash(ctx, a.Domain.Sender, a.view.Head.Hash())
		if e != nil {
			return e
		}
		frozen, e := m.Frozen()
		if e != nil {
			return e
		}
		pending, e := a.client.PendingNonceAt(ctx, a.Domain.Sender)
		if e != nil {
			return e
		}
		return json.NewEncoder(out).Encode(struct {
			Nonce, PendingNonce uint64
			Frozen              *txmanager.Freeze
			Record              txmanager.PublicRecord
		}{n, pending, frozen, r.Public()})
	}
	pub := r.Intent.Publication
	if pub == nil || pub.Target != a.view.Key() || pub.Network != a.view.Network {
		return txmanager.ErrBusy
	}
	a.manual = true
	a.acknowledgeDuplicate = op.AcknowledgeDuplicate
	a.action = r.ManualAction(op.Action)
	a.task = &publicationObservation{Network: pub.Network, Target: a.view.SettlementTarget, Publisher: a.Domain.Sender, BatchID: pub.BatchID, Index: pub.Index}
	if err := a.task.load(m); err != nil {
		return err
	}
	if !a.task.matches(pub) {
		return txmanager.ErrBusy
	}
	a.task.adopt(op.Nonce, r)
	if err := a.observe(ctx, a.task); err != nil {
		return err
	}
	p, err := a.permission()
	if err != nil {
		return err
	}
	tx, err := a.prepare(ctx, op.Nonce, p, r)
	if err != nil {
		return err
	}
	risk, err := m.Preview(ctx, a.client, a.authorize, a.workingKey().KeyID(), txmanager.View{Block: a.view.Head}, r.Intent, tx)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		Record                  txmanager.PublicRecord
		FeeWei, TipWei, BlobWei string
		Reservation             *txmanager.Reservation
		DuplicateSpend          bool
		SignatureOnly           bool `json:",omitempty"`
	}{r.Public(), tx.GasFeeCap().String(), tx.GasTipCap().String(), tx.BlobGasFeeCap().String(), risk, a.task.Included != nil, a.signatureOnly})
}

func (a *account) applyTransaction(ctx context.Context, out io.Writer, op txmanager.Operation) error {
	r, err := a.manager.Target(op)
	if err != nil {
		return err
	}
	if op.RetireUnexposed {
		return a.retire(ctx, out, op, r)
	}
	view := txmanager.View{Block: a.view.Head}
	if op.Action == txmanager.ActionReconcile {
		n, err := a.manager.ReconcileOperator(ctx, view, op)
		if errors.Is(err, txmanager.ErrUnknownNonce) {
			i, e := a.manager.ResolveExternal(ctx, view, op.Nonce, func(r txmanager.Record, _ common.Hash) error {
				return a.observeExternal(ctx, r)
			})
			if e != nil {
				return e
			}
			return json.NewEncoder(out).Encode(i)
		}
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(map[string]uint64{"nextNonce": n})
	}
	n, err := a.manager.Reconcile(ctx, view)
	if err != nil {
		return err
	}
	p := r.Intent.Publication
	if n != op.Nonce || p == nil || p.Target != a.view.Key() || p.Network != a.view.Network {
		return txmanager.ErrBusy
	}
	if err = a.process(ctx, Task{p.BatchID, p.Index}, n, nil, op); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		*publicationObservation
		SignatureOnly bool `json:",omitempty"`
	}{a.task, a.signatureOnly})
}

func (a *account) observeExternal(ctx context.Context, r txmanager.Record) error {
	p := r.Intent.Publication
	if p == nil {
		return nil
	}
	if p.Target != a.view.Key() || p.Network != a.view.Network {
		return txmanager.ErrBusy
	}
	o := publicationObservation{Network: p.Network, Target: a.view.SettlementTarget, Publisher: a.Domain.Sender, BatchID: p.BatchID, Index: p.Index}
	if e := o.load(a.manager); e != nil {
		return e
	}
	if e := a.observe(ctx, &o); e != nil {
		return e
	}
	return o.save(a.manager)
}

func (a *account) retire(ctx context.Context, out io.Writer, op txmanager.Operation, r txmanager.Record) error {
	p := r.Intent.Publication
	if p == nil || p.Target != a.view.Key() || p.Network != a.view.Network {
		return txmanager.ErrBusy
	}
	o := publicationObservation{BatchID: p.BatchID, Index: p.Index, Publisher: a.Domain.Sender, Network: p.Network, Target: a.view.SettlementTarget}
	if err := o.load(a.manager); err != nil {
		return err
	}
	// Target binds the lowest journal nonce and expected signed hash.
	// A reorg may have left the observation on a different round.
	if !o.matches(p) {
		return txmanager.ErrBusy
	}
	if err := a.observe(ctx, &o); err != nil {
		return err
	}
	if o.Included == nil {
		return errors.New("retirement requires verified external coverage")
	}
	// Detach only the retired round. Its predecessor still constrains
	// renewal and can become payable again after a reorg.
	o.SignedVersions = slices.DeleteFunc(o.SignedVersions, func(hash common.Hash) bool {
		return slices.ContainsFunc(r.Versions, func(v txmanager.Version) bool { return v.Hash == hash })
	})
	o.Nonce, o.LatestNonce = nil, nil
	o.Authorization = common.Hash{}
	if count := len(o.PreviousNonces); count > 0 {
		prior := o.PreviousNonces[count-1]
		record, err := a.manager.Record(prior)
		if err != nil {
			return err
		}
		if !o.matches(record.Intent.Publication) {
			return txmanager.ErrBusy
		}
		o.PreviousNonces = o.PreviousNonces[:count-1]
		o.adopt(prior, record)
	}
	task, err := json.Marshal(o)
	if err != nil {
		return err
	}
	if err = a.manager.RetireUnexposed(ctx, a.client, txmanager.View{Block: a.view.Head}, op, o.Included.TxHash, o.key(), task); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		Retired bool
		Carrier common.Hash
		Record  txmanager.PublicRecord
	}{op.Apply, o.Included.TxHash, r.Public()})
}
