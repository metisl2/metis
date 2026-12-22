package txmanager

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

type Operation struct {
	RetireUnexposed      bool
	Action               Action
	Nonce                uint64
	ExpectedHash, Intent common.Hash
	ID                   string
	Apply                bool

	// Keep unrelated operation bindings independent of signing recovery.
	AcknowledgeDuplicate bool        `json:",omitzero"`
	Version              uint64      `json:",omitzero"`
	ExpectedDigest       common.Hash `json:",omitzero"`
}

// Spending previews and retirement both depend on the previous inclusion.
// A fork can preserve the account nonce while changing its occupant or cost.
func (reader *Manager) checkOperationNonce(ctx context.Context, v View, expected uint64) error {
	n, err := reader.chainNonce(ctx, v)
	if err != nil {
		return err
	}
	if n != expected {
		return ErrBusy
	}
	if reader.domain.AllowReorg {
		next, err := reader.rewind(ctx, v, n)
		if err != nil {
			return err
		}
		if next != n {
			return errors.New("reconcile the account before proceeding")
		}
	}
	return nil
}

// Preview performs online checks against a read-only journal without a signer.
func (m *Manager) Preview(ctx context.Context, c Chain, authorize Authorize, keyID string, v View, i Intent, tx *types.Transaction) (*Reservation, error) {
	reader := Submission{Manager: &Manager{readOnly: true, db: m.db, domain: m.domain, chain: c}, Authorize: authorize}
	n := tx.Nonce()
	if err := reader.checkOperationNonce(ctx, v, n); err != nil {
		return nil, err
	}
	if _, err := reader.reconcilePool(ctx, v, n); err != nil {
		return nil, err
	}
	// The latest signing digest identifies exact retries, even before a
	// signature exists. Only a new request can take a fresh reservation.
	r, err := reader.Record(n)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return nil, err
	}
	digest := types.LatestSignerForChainID(m.domain.ChainID).Hash(tx)
	if len(r.Versions) > 0 {
		last := &r.Versions[len(r.Versions)-1]
		if digest == last.Digest {
			if last.Authorization != i.Authorization || last.Purpose != i.Purpose {
				return nil, ErrBusy
			}
			if err := last.checkSigningKey(keyID); err != nil {
				return nil, err
			}
			if err := last.CheckSignLimit(m.Policy); err != nil {
				return nil, err
			}
			a, err := reader.recheck(ctx, v, i, tx, last)
			return a.Reservation, err
		}
	}
	if err := reader.checkRetiredDigest(tx, digest); err != nil {
		return nil, err
	}
	a, err := reader.authorizedReservation(ctx, v, i, tx, nil)
	return a.Reservation, err
}

type PublicVersion struct {
	Gas                                 uint64
	FeeCapWei, TipCapWei, BlobFeeCapWei string `json:",omitempty"`

	IntentID, Hash, Authorization  common.Hash
	Purpose                        string
	SigningAttempts, Attempts      uint64
	BroadcastAccepted              bool
	History                        []Attempt
	AcceptedAt, NextReplay         time.Time
	Created, LastSeen, UnseenSince time.Time
	Reservation                    *Reservation
}

type PublicRecord struct {
	PublicationSource string `json:",omitempty"`
	ID                common.Hash
	Intent            Intent
	Versions          []PublicVersion
	Included          *Inclusion
	PastInclusions    []Inclusion
}

func (r Record) Public() PublicRecord {
	out := PublicRecord{PublicationSource: r.PublicationSource, ID: r.ID, Intent: r.Intent, Included: r.Included, PastInclusions: r.PastInclusions}
	for _, v := range r.Versions {
		pv := PublicVersion{Created: v.Created, LastSeen: v.LastSeen, UnseenSince: v.UnseenSince, IntentID: v.IntentID, Hash: v.Hash, Authorization: v.Authorization, Purpose: v.Purpose, SigningAttempts: v.SigningAttempts, Attempts: v.Attempts, BroadcastAccepted: v.BroadcastAccepted, History: v.History, AcceptedAt: v.AcceptedAt, NextReplay: v.NextReplay, Reservation: v.Reservation}
		var tx types.Transaction
		if tx.UnmarshalBinary(v.Unsigned) == nil {
			pv.Gas = tx.Gas()
			pv.FeeCapWei = tx.GasFeeCap().String()
			pv.TipCapWei = tx.GasTipCap().String()
			if tx.Type() == types.BlobTxType {
				pv.BlobFeeCapWei = tx.BlobGasFeeCap().String()
			}
		}
		out.Versions = append(out.Versions, pv)
	}
	return out
}

func (v Version) Request() (*types.Transaction, error) {
	var tx types.Transaction
	if err := tx.UnmarshalBinary(v.Unsigned); err != nil {
		return nil, err
	}
	if tx.Type() == types.BlobTxType && len(v.Raw) > 0 {
		var signed types.Transaction
		if err := signed.UnmarshalBinary(v.Raw); err != nil {
			return nil, err
		}
		txWithSidecar := tx.WithBlobTxSidecar(signed.BlobTxSidecar())
		return txWithSidecar, nil
	}
	return &tx, nil
}

// ManualAction retries an interrupted manual replacement without repricing
// the frozen request. Only a new replace operation may authorize another sign.
func (r Record) ManualAction(action Action) Action {
	if action == Replace && len(r.Versions) > 1 {
		last := r.Versions[len(r.Versions)-1]
		if last.OperationID != "" && len(last.Raw) == 0 && last.Purpose != CancelPurpose {
			return ResumeReplacement
		}
	}
	return action
}

// RecoveredPublicationSignature identifies a lost signing response followed
// by a saved signature. Such a nonce cannot be retired as unexposed.
func (r Record) RecoveredPublicationSignature() bool {
	return r.Intent.Publication != nil && slices.ContainsFunc(r.Versions, func(v Version) bool {
		return v.SigningAttempts > 1 && len(v.Raw) > 0
	})
}

// InterruptedPublication identifies the original request even when no hash
// was returned. After a successful retry an archive failure can still leave
// the signed bytes pending their first broadcast.
func (r Record) InterruptedPublication() (uint64, common.Hash) {
	if r.Intent.Publication == nil || r.Included != nil || len(r.Versions) == 0 {
		return 0, common.Hash{}
	}
	last := r.Versions[len(r.Versions)-1]
	// An earlier version can have a lost response even if the latest
	// replacement was signed once. Never retire that exposure or recreate
	// the old version. Target the latest request until its first broadcast.
	if last.Attempts != 0 {
		return 0, common.Hash{}
	}
	if len(last.Raw) > 0 && (r.HasBroadcastAttempt() || !r.RecoveredPublicationSignature()) {
		return 0, common.Hash{}
	}
	return uint64(len(r.Versions)), last.Digest
}

// InterruptedCancellation is exposed only in the local operator report.
// Once raw bytes exist the operator must target the signed hash instead.
func (r Record) InterruptedCancellation() (uint64, common.Hash) {
	if r.Included != nil || len(r.Versions) == 0 {
		return 0, common.Hash{}
	}
	last := r.Versions[len(r.Versions)-1]
	if last.Purpose != CancelPurpose || len(last.Raw) != 0 {
		return 0, common.Hash{}
	}
	return uint64(len(r.Versions)), last.Digest
}

func (r Record) matchesSigningTarget(op Operation) bool {
	var version uint64
	var digest common.Hash
	if op.AcknowledgeDuplicate {
		version, digest = r.InterruptedPublication()
	} else {
		version, digest = r.InterruptedCancellation()
	}
	return version != 0 && op.Intent == r.ID && op.Version == version && op.ExpectedDigest == digest
}

func (m *Manager) Target(op Operation) (Record, error) {
	next, err := m.nextNonce()
	if err != nil {
		return Record{}, err
	}
	if op.Action != ActionReport && next != op.Nonce {
		return Record{}, errors.New("not the lowest unresolved nonce")
	}
	r, err := m.Record(op.Nonce)
	if op.Action == ActionReconcile && !op.RetireUnexposed && errors.Is(err, pebble.ErrNotFound) {
		return Record{}, nil
	}
	if err != nil {
		return Record{}, err
	}
	if op.Action == ActionReport || op.Action == ActionReconcile && !op.RetireUnexposed {
		return r, nil
	}
	if len(r.Versions) == 0 {
		return Record{}, errors.New("missing signed request")
	}
	last := r.Versions[len(r.Versions)-1]
	if op.Action == ActionResumeSigning {
		if !r.matchesSigningTarget(op) {
			return Record{}, ErrBusy
		}
		return r, nil
	}
	// Until the signature returns, the immediately preceding transaction
	// is the only signed hash the operator can target.
	if op.Action == Replace && r.ManualAction(op.Action) == ResumeReplacement {
		last = r.Versions[len(r.Versions)-2]
	}
	if op.Action == ActionCancel {
		if op.Intent == (common.Hash{}) || op.Intent != r.ID || r.Intent.Publication != nil {
			return Record{}, ErrBusy
		}
		return r, nil
	}
	if op.ExpectedHash == (common.Hash{}) || last.Hash != op.ExpectedHash {
		return Record{}, ErrBusy
	}
	if last.Purpose == CancelPurpose {
		if op.Action != Replay || op.Intent != r.ID || len(last.Raw) == 0 {
			return Record{}, ErrBusy
		}
	} else if op.Intent != (common.Hash{}) {
		return Record{}, ErrBusy
	}
	return r, nil
}

type operationEntry struct {
	Binding   json.RawMessage
	Started   time.Time
	Completed *time.Time      `json:",omitempty"`
	Result    json.RawMessage `json:",omitempty"`
	Failure   string          `json:",omitempty"`
}

func (m *Manager) finish(output []byte, actionErr error) error {
	key := operationKey(m.OperationID)
	b, c, e := m.db.Get(key)
	if e != nil {
		return e
	}
	var entry operationEntry
	e = json.Unmarshal(b, &entry)
	_ = c.Close()
	if e != nil {
		return e
	}
	if entry.Completed != nil {
		return errors.New("operation already completed")
	}
	now := time.Now().UTC()
	entry.Completed = &now
	if actionErr != nil {
		entry.Failure = Reason(actionErr)
	} else {
		entry.Result = bytes.TrimSpace(output)
	}
	b, e = json.Marshal(entry)
	if e != nil {
		return e
	}
	return m.db.Set(key, b, pebble.Sync)
}

func taskKey(key string) []byte     { return []byte("task/" + key) }
func unsettledKey(n uint64) []byte  { return binary.BigEndian.AppendUint64([]byte(unsettledPrefix), n) }
func operationKey(id string) []byte { return []byte("operation/" + id) }

func (entry operationEntry) write(out io.Writer, id string) error {
	if entry.Completed == nil {
		return json.NewEncoder(out).Encode(map[string]string{"operationId": id, "state": "pending"})
	}
	if entry.Failure != "" {
		return fmt.Errorf("recorded operation failed: %s", entry.Failure)
	}
	return json.NewEncoder(out).Encode(entry.Result)
}

// For a new operation return its proposed binding without claiming it.
func (m *Manager) operation(op Operation, auth common.Hash) (operationEntry, bool, error) {
	binding, err := json.Marshal(struct {
		Operation
		Authorization common.Hash
	}{op, auth})
	if err != nil {
		return operationEntry{}, false, err
	}
	data, c, err := m.db.Get(operationKey(op.ID))
	if errors.Is(err, pebble.ErrNotFound) {
		return operationEntry{Binding: binding}, false, nil
	}
	if err != nil {
		return operationEntry{}, false, err
	}
	defer func() { _ = c.Close() }()
	var entry operationEntry
	if err = json.Unmarshal(data, &entry); err != nil {
		return operationEntry{}, false, err
	}
	if !bytes.Equal(binding, entry.Binding) {
		return operationEntry{}, false, errors.New("operation ID conflict")
	}
	return entry, true, nil
}

// RecordedOperation checks the local binding before opening any live dependencies.
// Apply checks again under the writer lock before starting a new operation.
func RecordedOperation(root string, d Domain, op Operation, auth common.Hash, out io.Writer) (bool, error) {
	m, err := openJournal(root, d, nil, nil, true)
	if err != nil {
		return false, err
	}
	defer func() { _ = m.Close() }()
	entry, found, err := m.operation(op, auth)
	if err != nil || !found {
		return false, err
	}
	return true, entry.write(out, op.ID)
}

// Apply binds the action before any effect and returns the prior result on retry.
func (m *Manager) Apply(op Operation, auth common.Hash, out io.Writer, run func(io.Writer) error) error {
	claimed, e := m.Claim(op, auth)
	if e != nil {
		return e
	}
	if !claimed {
		entry, _, err := m.operation(op, auth)
		if err != nil {
			return err
		}
		return entry.write(out, op.ID)
	}
	defer func() { m.OperationID = "" }()
	var buf bytes.Buffer
	e = run(&buf)
	if err := m.finish(buf.Bytes(), e); err != nil {
		return errors.Join(e, err)
	}
	if e != nil {
		return e
	}
	_, e = buf.WriteTo(out)
	return e
}

// Claim records a manual operation before reconciliation or signing. An
// interrupted operation remains claimed. A retry can only inspect its record.
func (m *Manager) Claim(op Operation, auth common.Hash) (bool, error) {
	if !op.Apply || op.ID == "" {
		return false, errors.New("apply and operation ID required")
	}
	prior, found, err := m.operation(op, auth)
	if err != nil || found {
		return false, err
	}
	r, err := m.Target(op)
	if err != nil {
		return false, err
	}
	if m.backend != nil && (op.Action == ActionResumeSigning || r.ManualAction(op.Action) == ResumeReplacement) {
		if err := r.Versions[len(r.Versions)-1].checkSigningKey(m.backend.KeyID()); err != nil {
			return false, err
		}
	}
	prior.Started = time.Now().UTC()
	entry, err := json.Marshal(prior)
	if err != nil {
		return false, err
	}
	if err = m.db.Set(operationKey(op.ID), entry, pebble.Sync); err != nil {
		return false, err
	}
	m.OperationID = op.ID
	return true, nil
}

func (m *Manager) Task(key string) ([]byte, error) {
	b, c, err := m.db.Get(taskKey(key))
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	return bytes.Clone(b), nil
}

func (m *Manager) SaveTask(key string, b []byte) error {
	return m.db.Set(taskKey(key), b, pebble.Sync)
}

// TrackedTask stores an observation and its watch membership together.
type TrackedTask struct {
	Key    string
	Data   []byte
	Active bool
}

func putTracked(b *pebble.Batch, updates []TrackedTask) error {
	for _, t := range updates {
		if err := b.Set(taskKey(t.Key), t.Data, nil); err != nil {
			return err
		}
		k := []byte(watchPrefix + t.Key)
		if t.Active {
			if err := b.Set(k, nil, nil); err != nil {
				return err
			}
		} else if err := b.Delete(k, nil); err != nil {
			return err
		}
	}
	return nil
}

// SaveTrackedTasks commits all positions of a publication in a single synced write.
func (m *Manager) SaveTrackedTasks(updates ...TrackedTask) error {
	b := m.db.NewBatch()
	defer func() { _ = b.Close() }()
	if err := putTracked(b, updates); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

func (m *Manager) Tracked(key string) (bool, error) {
	_, closer, err := m.db.Get([]byte(watchPrefix + key))
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, closer.Close()
}

func (m *Manager) NextTask(after string) (string, error) {
	prefix := []byte(watchPrefix)
	it, err := m.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: []byte(watchEnd)})
	if err != nil {
		return "", err
	}
	defer func() { _ = it.Close() }()
	if !it.SeekGE(append([]byte(watchPrefix+after), 0)) && !it.First() {
		return "", it.Error()
	}
	return string(it.Key()[len(prefix):]), nil
}

type Freeze struct {
	RequiresOperator bool `json:",omitempty"`
	Height           uint64
	Nonce            uint64
	Reason           string
	At               time.Time
	Head             common.Hash
}

func (m *Manager) Frozen() (*Freeze, error) {
	v, c, e := m.db.Get([]byte(freezeKey))
	if errors.Is(e, pebble.ErrNotFound) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	defer func() { _ = c.Close() }()
	var f Freeze
	if e = json.Unmarshal(v, &f); e != nil {
		return nil, e
	}
	return &f, nil
}

// SettlementRange returns the half-open prefix of consumed account nonces
// for which no application settlement is outstanding.
func (m *Manager) SettlementRange() (first, end uint64, err error) {
	end, pending, err := m.Unsettled()
	if err == nil && !pending {
		end, err = m.nextNonce()
	}
	return m.domain.FirstNonce, end, err
}

func (m *Manager) PendingSettlement(n uint64) (bool, error) {
	_, closer, err := m.db.Get(unsettledKey(n))
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, closer.Close()
}

func (m *Manager) Unsettled() (uint64, bool, error) {
	it, e := m.db.NewIter(&pebble.IterOptions{LowerBound: []byte(unsettledPrefix), UpperBound: []byte(unsettledEnd)})
	if e != nil {
		return 0, false, e
	}
	defer func() { _ = it.Close() }()
	if !it.First() {
		return 0, false, it.Error()
	}
	k := it.Key()[len(unsettledPrefix):]
	if len(k) != 8 {
		return 0, false, errors.New("invalid settlement cursor")
	}
	return binary.BigEndian.Uint64(k), true, nil
}

func ReceiptKey(n uint64) string { return fmt.Sprintf("receipt/%d", n) }

func (m *Manager) Settle(n uint64, report []byte) error {
	b := m.db.NewBatch()
	defer func() { _ = b.Close() }()
	if err := b.Set(taskKey(ReceiptKey(n)), report, nil); err != nil {
		return err
	}
	if err := b.Delete(unsettledKey(n), nil); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

func (r Record) checkUnexposed(ctx context.Context, c Chain, carrier common.Hash) error {
	if r.Intent.Publication == nil || r.Included != nil || r.HasBroadcastAttempt() {
		return ErrBusy
	}
	// A removed external occupant never carried the local signed bytes.
	for _, past := range r.PastInclusions {
		if !past.External {
			return ErrBusy
		}
	}
	for _, v := range r.Versions {
		if len(v.Raw) == 0 || v.SigningAttempts != 1 || len(v.History) != 0 || !v.LastSeen.IsZero() || !v.AcceptedAt.IsZero() || carrier == v.Hash {
			return ErrBusy
		}
		if _, err := c.TransactionReceipt(ctx, v.Hash); !errors.Is(err, ethereum.NotFound) {
			if err != nil {
				return err
			}
			return ErrBusy
		}
		if _, _, err := c.TransactionByHash(ctx, v.Hash); !errors.Is(err, ethereum.NotFound) {
			if err != nil {
				return err
			}
			return ErrBusy
		}
	}
	return nil
}

// RetireUnexposed releases a covered publication only after operator
// attestation and an independent check of every version and account cursor.
// The caller supplies the verified group carrier and its detached watch.
func (m *Manager) RetireUnexposed(ctx context.Context, c Chain, view View, op Operation, carrier common.Hash, update TrackedTask) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !op.RetireUnexposed || op.Action != ActionReconcile || !m.domain.AllowReorg || carrier == (common.Hash{}) || (op.Apply && (m.readOnly || op.ID == "" || op.ID != m.OperationID)) {
		return ErrBusy
	}
	r, err := m.Target(op)
	if err != nil {
		return err
	}
	if r.Intent.Publication == nil || update.Key == "" {
		return ErrBusy
	}
	if err = r.checkUnexposed(ctx, c, carrier); err != nil {
		return err
	}
	frozen, err := m.Frozen()
	if err != nil {
		return err
	}
	if frozen != nil {
		return ErrBusy
	}
	if err := m.requireLastNonce(op.Nonce); err != nil {
		return err
	}
	reader := Manager{domain: m.domain, chain: c, db: m.db, readOnly: true}
	if err := reader.checkOperationNonce(ctx, view, op.Nonce); err != nil {
		// Retirement never rewinds the ledger. An applying writer must
		// still remember an irreversible conflict across restarts.
		if op.Apply && errors.Is(err, ErrReorg) {
			return m.freezeConflict(ctx, view, err)
		}
		return err
	}
	pending, err := c.PendingNonceAt(ctx, m.domain.Sender)
	if err != nil {
		return err
	}
	if pending != op.Nonce {
		return ErrBusy
	}
	if !op.Apply {
		return reader.canonical(ctx, view)
	}
	audit, err := json.Marshal(struct {
		OperationID string
		Carrier     common.Hash
		Record      PublicRecord
	}{op.ID, carrier, r.Public()})
	if err != nil {
		return err
	}
	b := m.db.NewBatch()
	defer func() { _ = b.Close() }()
	for _, v := range r.Versions {
		if err = b.Set(retiredKey(v.Digest), audit, nil); err != nil {
			return err
		}
	}
	if err = b.Delete(nonceKey(op.Nonce), nil); err != nil {
		return err
	}
	if err = putTracked(b, []TrackedTask{update}); err != nil {
		return err
	}
	if err := reader.canonical(ctx, view); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

func retiredKey(digest common.Hash) []byte { return append([]byte("retired/"), digest[:]...) }

func (m *Manager) requireLastNonce(n uint64) error {
	it, err := m.db.NewIter(&pebble.IterOptions{LowerBound: nonceKey(n), UpperBound: []byte(nonceRecordEnd)})
	if err != nil {
		return err
	}
	extra := it.Last() && !bytes.Equal(it.Key(), nonceKey(n))
	if err = it.Close(); err != nil {
		return err
	}
	if extra {
		return ErrBusy
	}
	return nil
}
