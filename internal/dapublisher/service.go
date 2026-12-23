package dapublisher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/txmanager"
)

type envelope struct {
	BatchID        common.Hash
	GroupIndex     *uint32
	Domain         txmanager.Domain
	Network, Route string
}

func (t Task) filename() string {
	return fmt.Sprintf("%s-group-%d.json", t.BatchID, t.GroupIndex)
}

func Enqueue(out io.Writer, file string, t Task) error {
	c, err := jsonfile.Strict[Configuration](file)
	if err != nil {
		return err
	}
	if c.Indexed || c.TaskDirectory == "" || c.Domain.Validate() != nil || !c.Domain.AllowReorg || c.Network == "" || c.Route == "" || !t.valid() || t.All {
		return errors.New("invalid task configuration")
	}
	if err = os.MkdirAll(c.TaskDirectory, 0700); err != nil {
		return err
	}
	e := envelope{t.BatchID, &t.GroupIndex, c.Domain, c.Network, c.Route}
	path := filepath.Join(c.TaskDirectory, t.filename())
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

func (a *publicationRound) ingest(ctx context.Context) error {
	if err := os.MkdirAll(a.TaskDirectory, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(a.TaskDirectory)
	if err != nil {
		return err
	}
	// Resume after the last file checked, even if Prepared stalled. A slow
	// group must not monopolize the next round or block a pending nonce.
	start := sort.Search(len(entries), func(i int) bool { return entries[i].Name() > a.queueAfter })
	var permission Permission
	var waiting error
	var accepted *intake
	for i := range min(32, len(entries)) {
		name := entries[(start+i)%len(entries)].Name()
		a.queueAfter = name
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		err = a.acceptTask(ctx, name, &permission)
		switch {
		case err == nil:
			accepted = a.intake
		case errors.Is(err, errOutsidePermission), prepared.TemporarilyUnavailable(err):
			waiting = err
		default:
			return err
		}
		if ctx.Err() != nil {
			break
		}
	}
	if accepted != nil {
		a.intake = accepted
		return nil
	}
	return waiting
}

var errOutsidePermission = errors.New("publication group outside permission")

func (a *publicationRound) acceptTask(ctx context.Context, name string, permission *Permission) error {
	path := filepath.Join(a.TaskDirectory, name)
	e, err := jsonfile.Strict[envelope](path)
	t := Task{BatchID: e.BatchID}
	if e.GroupIndex != nil {
		t.GroupIndex = *e.GroupIndex
	}
	a.intake = &intake{Task: t, State: "waiting"}
	if err != nil || !reflect.DeepEqual(e.Domain, a.Domain) || e.Network != a.Network || e.Route != a.Route || e.GroupIndex == nil || !t.valid() || name != t.filename() {
		a.intake.State = "rejected"
		if err = os.Rename(path, path+".rejected"); err != nil {
			return err
		}
		return errors.New("rejected publication task")
	}
	o := a.position(t.BatchID, t.GroupIndex)
	err = o.load(a.manager)
	o.Indexed = false
	if err == nil && a.permit != "" {
		if permission.FirstGroup == nil {
			*permission, err = a.permissionFor(nil)
			if err != nil {
				return err
			}
		}
		if !permission.covers(t.GroupIndex) {
			return errOutsidePermission
		}
	}
	if err == nil {
		err = a.reader().loadIndex(ctx, o)
	}
	if err == nil {
		err = o.saveTracked(a.manager, true)
	}
	if err != nil {
		if errors.Is(err, errInvalidRange) {
			a.intake.State = "rejected"
			return errors.Join(err, os.Rename(path, path+".rejected"))
		}
		return err
	}
	a.intake.State = "accepted"
	return os.Remove(path)
}

func loadAccount(file, permit string) (*publicationRound, error) {
	c, err := jsonfile.Strict[Configuration](file)
	if err != nil {
		return nil, err
	}
	return configuredAccount(c, permit)
}

func configuredAccount(c Configuration, permit string) (*publicationRound, error) {
	if c.Network == "" || c.Route == "" {
		return nil, errors.New("missing approved network or route")
	}
	image, err := genesis.BuildInstalled(c.Network, "contracts/out")
	if err != nil {
		return nil, err
	}
	return &publicationRound{account: &account{Configuration: c, permit: permit, readView: func(ctx context.Context) (settlementView, error) {
		return readSettlementView(ctx, c.Route, image)
	}}}, nil
}

func Run(ctx context.Context, out io.Writer, file, permit string, t *Task) error {
	a, err := loadAccount(file, permit)
	if err != nil {
		return err
	}
	return a.run(ctx, out, t)
}

func (a *publicationRound) run(ctx context.Context, out io.Writer, t *Task) error {
	if a.Indexed && a.source == nil {
		u, err := url.Parse(a.Prepared)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("indexed mode requires an online Prepared URL")
		}
	}
	if a.Indexed && t != nil {
		return errors.New("indexed mode requires a resident worker")
	}
	if !a.Indexed && t == nil && a.TaskDirectory == "" {
		return errors.New("missing TaskDirectory")
	}
	if t != nil && (!t.valid() || a.permit == "") {
		return errors.New("batch and permission required")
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
	if a.live != nil {
		a.live.PublisherRunning()
	}
	if a.Indexed {
		defer func() {
			if a.live != nil {
				a.live.Stop("Publisher")
			}
			a.progress.Known = false
			_ = a.publishStatus(monitor, context.Canceled)
		}()
	}
	if t == nil {
		observer := publicationRound{account: a.account, view: a.view}
		monitor.WatchBalance(ctx, a.manager.Policy, func(ctx context.Context) (*big.Int, error) {
			if err := observer.sample(ctx); err != nil {
				return nil, err
			}
			return observer.client.BalanceAtHash(ctx, observer.Domain.Sender, observer.view.Head.Hash())
		})
	}
	return a.poll(ctx, out, t, monitor)
}

func (a *publicationRound) poll(ctx context.Context, out io.Writer, t *Task, monitor *telemetry.Worker) error {
	var after string
	a.result, a.confirmation = nil, nil
	for {
		err := a.round(ctx, t, &after, monitor)

		if e := a.publishStatus(monitor, err); e != nil {
			return e
		}
		if t != nil {
			if ctx.Err() != nil {
				a.pending(out, *t)
				return ctx.Err()
			}
			switch {
			case errors.Is(err, errViewChanged):
				continue
			case errors.Is(err, errCarrierUnavailable), errors.Is(err, context.DeadlineExceeded), errors.Is(err, txmanager.ErrNewView), errors.Is(err, l1source.ErrReferencePending):
				// A carrier can be temporarily unavailable or a round can time out before the
				// request. Resample and reconcile before doing more work.
			case err != nil || a.result != nil && a.result.State == "included":
				return a.publishResult(out, t, err)
			}
		}
		delay := a.manager.Policy.PollInterval
		if t != nil {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			if t != nil {
				a.pending(out, *t)
				return ctx.Err()
			}
			return nil
		case <-a.wake:
		case <-time.After(delay):
		}
	}
}

func publicationReason(err error) string {
	switch {
	case errors.Is(err, prepared.ErrNotAvailable):
		return "prepared_unavailable"
	case errors.Is(err, errSource):
		return "source_mismatch"
	case errors.Is(err, prepared.ErrChanged):
		return "selection_changed"
	case errors.Is(err, errRegistrationMissing):
		return "waiting_for_registration"
	case errors.Is(err, errCapacity):
		return "blob_capacity"
	case errors.Is(err, errPermission), errors.Is(err, errOutsidePermission):
		return "permission"
	default:
		return txmanager.Reason(err)
	}
}

// Recovery belongs to the nonce owner, even when another group supplied
// the last receipt displayed by an all-groups request.
func (a *publicationRound) recoveryReason() string {
	r, err := a.manager.NextPending()
	if err != nil {
		return txmanager.Reason(err)
	}
	if r == nil || r.Intent.Publication == nil {
		return ""
	}
	if err := r.Versions[len(r.Versions)-1].CheckSignLimit(a.manager.Policy); err != nil {
		return txmanager.Reason(err)
	}
	if r.ManualRecoveryRequired(time.Now(), a.manager.Policy) {
		return "operator_recovery_required"
	}
	if !r.HasBroadcastAttempt() {
		o, err := a.fromPublication(r.Intent.Publication)
		if err != nil {
			return publicationReason(err)
		}
		if o.Included != nil {
			return "operator_recovery_required"
		}
	}
	return ""
}

// A failed coverage check must reach the caller, but an existing block on
// the nonce owner takes priority in the worker status.
type observationFailure struct {
	error
	primary error
}

func (e *observationFailure) Unwrap() error { return e.error }

func (a *publicationRound) statusReason(err error) string {
	if failure, ok := errors.AsType[*observationFailure](err); ok {
		if failure.primary != nil {
			return publicationReason(failure.primary)
		}
		if reason := a.recoveryReason(); reason != "" {
			return reason
		}
	}
	if err != nil {
		return publicationReason(err)
	}
	return a.recoveryReason()
}

func (a *publicationRound) publishStatus(monitor *telemetry.Worker, err error) error {
	deployment := "Standalone"
	if a.live != nil {
		deployment = "Integrated"
	}
	var selected *progress
	var builder *prepared.Health
	if a.Indexed {
		current := a.progress
		selected = &current
	}
	if a.live != nil {
		h := a.live.Health()
		builder = &h
		if selected != nil && h.State != "Ready" {
			selected.Known = false
		}
	}
	var waiting *uint64
	if a.reported != nil && !a.reported.pendingSince.IsZero() {
		seconds := uint64(max(0, time.Since(a.reported.pendingSince)/time.Second))
		waiting = &seconds
	}
	task, e := json.Marshal(struct {
		WaitingSeconds   *uint64          `json:",omitempty"`
		Builder          *prepared.Health `json:",omitempty"`
		Mode, Deployment string
		Progress         *progress `json:",omitempty"`
		*publicationObservation
		Intake *intake `json:",omitempty"`
	}{waiting, builder, txmanager.PublicationSource(a.Indexed), deployment, selected, a.reported, a.intake})
	if e != nil {
		return e
	}
	enabled := false
	if a.permit != "" {
		_, approvalErr := a.permissionFor(nil)
		enabled = approvalErr == nil
	}
	if selected != nil && !selected.Known {
		enabled = false
	}
	return monitor.Publish(a.manager, a.DailyBudgetWei, a.BalanceWarningWei, task, enabled, a.statusReason(err))
}

func (a *publicationRound) publishResult(out io.Writer, t *Task, err error) error {
	if err != nil {
		var timeout interface{ Timeout() bool }
		if errors.As(err, &timeout) && timeout.Timeout() {
			a.pending(out, *t)
		}
		return err
	}

	snapshot, e := a.manager.Snapshot(0, nil)
	if e != nil {
		return e
	}
	a.result.AccountPending = snapshot.Pending != 0 || snapshot.Frozen != nil
	return json.NewEncoder(out).Encode(a.result)
}

func (a *publicationRound) round(parent context.Context, t *Task, after *string, monitor *telemetry.Worker) (result error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	a.reported = nil
	a.result = nil

	a.plan = nil
	a.progress.Known = false
	if a.Indexed {
		// Discovery can grant credit before a later check loses the branch.
		// Revoke it together with the reported progress at the end of the round.
		defer func() {
			if errors.Is(result, prepared.ErrChanged) || errors.Is(result, prepared.ErrNotAvailable) || errors.Is(result, errViewChanged) ||
				a.live != nil && a.live.Health().State != "Ready" {
				a.progress.Known = false
			}
			if a.live != nil && !a.progress.Known {
				a.live.Progress(prepared.Cursor{})
			}
		}()
	}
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
	process := func(ctx context.Context, task Task) error {
		if balanceErr != nil {
			o := a.position(task.BatchID, task.GroupIndex)
			a.reported = o
			_, err := (&positionCheck{a.reader(), o, observeOnly}).inspect(ctx, n, reconcileErr)
			return err
		}
		return a.process(ctx, task, n, reconcileErr)
	}
	if t != nil {
		target, err := a.nextRequested(ctx, t, n, reconcileErr)
		if err != nil || target == nil {
			return err
		}
		return process(ctx, *target)
	}
	return a.runQueued(parent, ctx, after, n, reconcileErr, process)
}

func (a *publicationRound) runQueued(parent, ctx context.Context, after *string, n uint64, reconcileErr error, process func(context.Context, Task) error) (result error) {
	if a.Indexed {
		primary := a.runIndexed(parent, ctx, n, reconcileErr, process)
		return a.rotate(parent, ctx, after, n, true, primary, reconcileErr, process)
	}
	intakeCtx, cancel := context.WithTimeout(ctx, a.manager.Policy.RPCTimeout)
	ingestErr := a.ingest(intakeCtx)
	cancel()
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
				o, e := a.fromPublication(p)
				if e != nil {
					primaryErr = e
				} else {
					primaryErr = process(ctx, Task{BatchID: p.BatchID, GroupIndex: o.GroupIndex})
				}
			}
		} else if err != nil && !errors.Is(err, pebble.ErrNotFound) {
			return err
		}
	}
	return a.rotate(parent, ctx, after, n, occupied, primaryErr, reconcileErr, process)
}

func (a *publicationRound) rotate(parent, ctx context.Context, after *string, n uint64, occupied bool, primaryErr, reconcileErr error, process func(context.Context, Task) error) error {
	// A stalled nonce may pause sends while other groups still need observation.
	if occupied {
		after = &a.watchAfter
	}
	combine := func(watchErr error) error {
		if watchErr == nil {
			return primaryErr
		}
		if occupied {
			return &observationFailure{errors.Join(primaryErr, watchErr), primaryErr}
		}
		return watchErr
	}
	key, err := a.manager.NextTask(*after)
	if err != nil || key == "" {
		return combine(errors.Join(reconcileErr, err))
	}
	*after = key
	if a.reported != nil && key == a.reported.key() {
		return primaryErr
	}
	raw, err := a.manager.Task(key)
	if err != nil {
		return combine(err)
	}
	var o publicationObservation
	if err = json.Unmarshal(raw, &o); err != nil {
		return combine(err)
	}
	if o.Target != a.view.SettlementTarget || o.Network != a.view.Network || o.Publisher != a.Domain.Sender || key != o.key() {
		return combine(txmanager.ErrBusy)
	}
	if occupied || o.Indexed {
		// Rotate through coverage independently of the lowest unresolved nonce.
		// Only the priority task may sign or broadcast in this round.
		// Coverage and finality each get a fresh RPC window even after
		// the send deadline expires. Shutdown still cancels both.
		return combine(a.watch(parent, Task{BatchID: o.BatchID, GroupIndex: o.GroupIndex}, n, reconcileErr))
	}
	err = process(ctx, Task{BatchID: o.BatchID, GroupIndex: o.GroupIndex})
	return err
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
	m.Policy, err = c.Recovery.Policy(true)
	if err != nil {
		return err
	}
	a.client, err = m.Policy.Dial(ctx, c.RPC)
	if err != nil {
		return err
	}
	defer a.client.Close()
	if err = a.sample(ctx); err != nil {
		return err
	}
	a.manager = m
	return a.preview(ctx, out, op, r)
}

func (a *publicationRound) preview(ctx context.Context, out io.Writer, op txmanager.Operation, r txmanager.Record) error {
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
	o, err := a.fromPublication(pub)
	if err != nil {
		return err
	}
	decision := publicationAction{publicationRound: a, task: o, operation: op, action: r.ManualAction(op.Action)}
	decision.task.adopt(op.Nonce, r)
	if err := decision.reader().observe(ctx, decision.task); err != nil {
		return err
	}
	p, err := decision.permission()
	if err != nil {
		return err
	}
	tx, err := decision.prepare(ctx, op.Nonce, p, r)
	if err != nil {
		return err
	}
	risk, err := m.Preview(ctx, decision.client, decision.authorize, decision.workingKey().KeyID(), txmanager.View{Block: decision.view.Head}, r.Intent, tx)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		Record                  txmanager.PublicRecord
		FeeWei, TipWei, BlobWei string
		Reservation             *txmanager.Reservation
		GroupIndex              uint32
		DuplicateSpend          bool
		SelectionChecked        bool
		SignatureOnly           bool `json:",omitempty"`
	}{
		Record: r.Public(), GroupIndex: decision.task.GroupIndex, Reservation: risk,
		FeeWei: tx.GasFeeCap().String(), TipWei: tx.GasTipCap().String(), BlobWei: tx.BlobGasFeeCap().String(),
		DuplicateSpend: decision.duplicate, SelectionChecked: false, SignatureOnly: decision.signatureOnly,
	})
}

func (a *publicationRound) applyTransaction(ctx context.Context, out io.Writer, op txmanager.Operation) error {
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
	o, err := a.fromPublication(p)
	if err != nil {
		return err
	}
	decision, err := a.choose(ctx, Task{BatchID: p.BatchID, GroupIndex: o.GroupIndex}, n, nil, op)
	if err != nil {
		return err
	}
	if decision == nil {
		return txmanager.ErrBusy
	}
	if err = decision.commit(ctx); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		*publicationObservation
		SignatureOnly bool `json:",omitempty"`
	}{decision.task, decision.signatureOnly})
}

func (a *publicationRound) observeExternal(ctx context.Context, r txmanager.Record) error {
	p := r.Intent.Publication
	if p == nil {
		return nil
	}
	if p.Target != a.view.Key() || p.Network != a.view.Network {
		return txmanager.ErrBusy
	}
	o, err := a.fromPublication(p)
	if err != nil {
		return err
	}
	if err = a.reader().observe(ctx, o); err != nil {
		return err
	}
	return o.saveTracked(a.manager, true)
}

func (a *publicationRound) retire(ctx context.Context, out io.Writer, op txmanager.Operation, r txmanager.Record) error {
	p := r.Intent.Publication
	if p == nil || p.Target != a.view.Key() || p.Network != a.view.Network {
		return txmanager.ErrBusy
	}
	o, err := a.fromPublication(p)
	if err != nil {
		return err
	}
	if err = a.reader().observe(ctx, o); err != nil {
		return err
	}
	if o.Included == nil {
		return errors.New("retirement requires verified external coverage")
	}
	carrier := o.Included.TxHash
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
	update, err := o.tracked(true)
	if err != nil {
		return err
	}
	if err = a.manager.RetireUnexposed(ctx, a.client, txmanager.View{Block: a.view.Head}, op, carrier, update); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		Retired bool
		Carrier common.Hash
		Record  txmanager.PublicRecord
	}{op.Apply, carrier, r.Public()})
}

func RunLocal(ctx context.Context, c Configuration, permit string, live *prepared.Live) error {
	a, e := configuredAccount(c, permit)
	if e != nil {
		return e
	}
	a.source = live
	a.live = live
	a.wake = live.Wake()
	return a.run(ctx, io.Discard, nil)
}
