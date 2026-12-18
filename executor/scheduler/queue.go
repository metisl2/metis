package scheduler

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"path/filepath"
	"slices"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txmanager"
)

const reservedBatchKey = "reserved-batch"
const settlementCursorKey = "settlement-cursor"
const spendingPrefix = "spending/"

// Queue owns a durable discovery cursor and a due-time index for each source
// instance. A waiting message therefore cannot hide a later source nonce.
type Queue struct{ db *pebble.DB }

type Due struct {
	Failures uint8
	Nonce    uint64
	At       uint64
	// TransactionNonce remains set until authoritative inclusion is reconciled.
	TransactionNonce *uint64
	// ProposedMessage identifies the Indexed row selected before Submit.
	// The journal determines whether the request actually took ownership.
	ProposedMessage common.Hash `json:",omitzero"`
}

func OpenQueue(path string, account txmanager.Domain) (*Queue, error) {
	if account.ChainID == nil || account.ChainID.Sign() <= 0 || account.Genesis == (common.Hash{}) || account.Sender == (common.Address{}) {
		return nil, errors.New("missing working-account domain for scheduling ledger")
	}
	// Preserve old signed liabilities when spending permission changes.
	dir := filepath.Join(path, account.Genesis.Hex(), account.ChainID.String(), account.Sender.Hex())
	db, err := pebble.Open(dir, &pebble.Options{})
	if err != nil {
		return nil, err
	}
	return &Queue{db}, nil
}

func (q *Queue) Close() error { return q.db.Close() }

func millis(t time.Time) uint64 {
	n := t.UnixMilli()
	if n <= 0 {
		return 0
	}
	return uint64(n)
}

func (d Due) ReadyAt(t time.Time) bool { return d.At <= millis(t) }

func duePrefix(domain common.Hash) []byte {
	return append([]byte("due/"), domain[:]...)
}

func cursorKey(domain common.Hash) []byte {
	return append([]byte("discovered/"), domain[:]...)
}

func dueKey(domain common.Hash, d Due) []byte {
	key := duePrefix(domain)
	key = binary.BigEndian.AppendUint64(key, d.At)
	return binary.BigEndian.AppendUint64(key, d.Nonce)
}

func earlyKey(domain common.Hash, nonce uint64) []byte {
	return binary.BigEndian.AppendUint64(append([]byte("early/"), domain[:]...), nonce)
}

func (q *Queue) discovered(domain common.Hash) (uint64, error) {
	return q.cursor(cursorKey(domain))
}

func (q *Queue) cursor(key []byte) (uint64, error) {
	v, c, err := q.db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = c.Close() }()
	if len(v) != 8 {
		return 0, errors.New("invalid queue cursor")
	}
	return binary.BigEndian.Uint64(v), nil
}

// Discover atomically registers a bounded prefix of previously unseen nonces.
func (q *Queue) Discover(domain common.Hash, count, limit uint64, now time.Time) error {
	next, err := q.discovered(domain)
	if err != nil {
		return err
	}
	if next > count {
		return errors.New("authenticated source count regressed")
	}
	b := q.db.NewBatch()
	defer func() { _ = b.Close() }()
	through := next + min(count-next, limit)
	if next == through {
		return nil
	}
	for n := next; n < through; n++ {
		// A restored journal row may already have settled by the time we reach it.
		key := earlyKey(domain, n)
		if _, closer, err := q.db.Get(key); err == nil {
			_ = closer.Close()
			if err := b.Delete(key, nil); err != nil {
				return err
			}
			continue
		} else if !errors.Is(err, pebble.ErrNotFound) {
			return err
		}
		if err = b.Set(dueKey(domain, Due{Nonce: n, At: millis(now)}), nil, nil); err != nil {
			return err
		}
	}
	if err = b.Set(cursorKey(domain), binary.BigEndian.AppendUint64(nil, through), nil); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

func (q *Queue) Ready(domain common.Hash, now time.Time, limit uint64) ([]Due, error) {
	return q.ReadyAfter(domain, now, limit, nil)
}

// ReadyAfter pages through a fixed observation window in (time, nonce,
// domain) order without rescheduling messages or changing retry counts.
func (q *Queue) ReadyAfter(domain common.Hash, now time.Time, limit uint64, after *Reservation) ([]Due, error) {
	prefix := duePrefix(domain)
	start := prefix
	if after != nil {
		start = dueKey(domain, after.Due)
		if domain.Cmp(after.Domain) <= 0 {
			start = append(start, 0)
		}
	}
	iter, err := q.db.NewIter(&pebble.IterOptions{LowerBound: start})
	if err != nil {
		return nil, err
	}
	defer func() { _ = iter.Close() }()
	var rows []Due
	for ok := iter.First(); ok && uint64(len(rows)) < limit; ok = iter.Next() {
		k := iter.Key()
		if !bytes.HasPrefix(k, prefix) {
			break
		}
		if len(k) != len(prefix)+16 {
			return nil, errors.New("invalid due index")
		}
		at := binary.BigEndian.Uint64(k[len(prefix):])
		if at > millis(now) {
			break
		}
		d := Due{Nonce: binary.BigEndian.Uint64(k[len(prefix)+8:]), At: at}
		if err := d.decodeValue(iter.Value()); err != nil {
			return nil, err
		}
		rows = append(rows, d)
	}
	return rows, iter.Error()
}

// LocalStop records a scheduling decision at an installed target block.
type LocalStop struct {
	Message                  common.Hash
	Reason                   string
	FirstObserved, BlockTime uint64
	Block                    common.Hash
}

const localStopPrefix = "local-stop/"

func noCodeSinceKey(domain common.Hash, nonce uint64) []byte {
	return binary.BigEndian.AppendUint64(append([]byte("no-code-since/"), domain[:]...), nonce)
}

// ObserveNoCode reschedules or retires an unreserved row after verified absence of target code.
func (q *Queue) ObserveNoCode(domain common.Hash, due Due, message, block common.Hash, blockTime uint64, wait uint32, retry time.Time) (*LocalStop, error) {
	if due.TransactionNonce != nil {
		return nil, errors.New("cannot stop an in-flight message")
	}
	sinceKey := noCodeSinceKey(domain, due.Nonce)
	first := blockTime
	raw, closer, err := q.db.Get(sinceKey)
	newObservation := errors.Is(err, pebble.ErrNotFound)
	if err == nil {
		defer func() { _ = closer.Close() }()
		if len(raw) != 8 {
			return nil, errors.New("invalid first no-code observation")
		}
		first = binary.BigEndian.Uint64(raw)
	} else if !newObservation {
		return nil, err
	}
	batch := q.db.NewBatch()
	defer func() { _ = batch.Close() }()
	if err := batch.Delete(spendingKey(domain, due.Nonce), nil); err != nil {
		return nil, err
	}
	if err := batch.Delete(dueKey(domain, due), nil); err != nil {
		return nil, err
	}
	if blockTime < first || blockTime-first < uint64(wait) {
		if newObservation {
			if err = batch.Set(sinceKey, binary.BigEndian.AppendUint64(nil, first), nil); err != nil {
				return nil, err
			}
		}
		due.At = millis(retry)
		if err = batch.Set(dueKey(domain, due), nil, nil); err != nil {
			return nil, err
		}
		return nil, batch.Commit(pebble.Sync)
	}

	stopped := &LocalStop{Message: message, Reason: "NoExecutableTarget", FirstObserved: first, BlockTime: blockTime, Block: block}
	record, err := json.Marshal(stopped)
	if err != nil {
		return nil, err
	}
	if err = batch.Set(append([]byte(localStopPrefix), message[:]...), record, nil); err != nil {
		return nil, err
	}
	if err = batch.Delete(sinceKey, nil); err != nil {
		return nil, err
	}
	return stopped, batch.Commit(pebble.Sync)
}

// Stopped returns the local scheduling record, independently of any transaction receipt.
func (q *Queue) Stopped(message common.Hash) (LocalStop, error) {
	raw, closer, err := q.db.Get(append([]byte(localStopPrefix), message[:]...))
	if err != nil {
		return LocalStop{}, err
	}
	defer func() { _ = closer.Close() }()
	var stop LocalStop
	err = json.Unmarshal(raw, &stop)
	return stop, err
}

// Outcome mirrors the dispatcher's permanent storage enum in AssetRetirement.sol.
type Outcome uint8

const (
	Unconsumed Outcome = iota
	Succeeded
	GenericFailedFinal
	FailedFinal
)

// MessageOutcome checks the terminal state at the pinned installed block.
// A failed Generic call is permanently consumed; a retired asset uses its
// own terminal branch and is reconciled by the refund index.
func MessageOutcome(kind uint8, word *big.Int) (Outcome, error) {
	if word == nil || !word.IsUint64() {
		return Unconsumed, errors.New("unsupported stored bridge outcome")
	}
	value := word.Uint64()
	if value > uint64(FailedFinal) {
		return Unconsumed, errors.New("unsupported stored bridge outcome")
	}
	outcome := Outcome(value)
	switch kind {
	case bridge.GenericCallKind:
		if outcome == FailedFinal {
			return Unconsumed, errors.New("asset retirement outcome on Generic message")
		}
	case bridge.AssetTransferKind:
		if outcome == GenericFailedFinal {
			return Unconsumed, errors.New("generic failure outcome on asset transfer")
		}
	default:
		return Unconsumed, errors.New("unsupported bridge message type")
	}
	return outcome, nil
}

type Settlement struct {
	Message, Transaction, Block          common.Hash
	Outcome                              Outcome
	ExecutionFeeWei, DAFeeWei, EarnedWei string
}

// Update removes only the serviced due row. Included no-ops and reverts can
// have actual network costs while their message remains scheduled for retry.
func (q *Queue) Update(domain common.Hash, old Due, at *time.Time, txNonce *uint64, settled *Settlement) error {
	return q.update(domain, old, at, txNonce, settled, 0)
}

// NextFailureCount saturates the persistent one-byte retry count.
func NextFailureCount(count uint8) uint8 {
	return min(count, math.MaxUint8-1) + 1
}

// Bound rows carry a retry count, transaction nonce and optionally the
// message ID proposed before the journal write.
func (d Due) value() []byte {
	b := []byte{d.Failures}
	if d.TransactionNonce != nil {
		b = binary.BigEndian.AppendUint64(b, *d.TransactionNonce)
		if d.ProposedMessage != (common.Hash{}) {
			b = append(b, d.ProposedMessage[:]...)
		}
	}
	return b
}

func (d *Due) decodeValue(value []byte) error {
	if len(value) == 9+common.HashLength {
		copy(d.ProposedMessage[:], value[9:])
		value = value[:9]
	}
	if len(value) == 1 || len(value) == 9 {
		d.Failures = value[0]
		value = value[1:]
	}
	if len(value) == 0 {
		return nil
	}
	if len(value) != 8 {
		return errors.New("invalid in-flight nonce")
	}
	n := binary.BigEndian.Uint64(value)
	d.TransactionNonce = &n
	return nil
}

func (q *Queue) queued(key []byte) (Due, error) {
	value, closer, err := q.db.Get(key)
	if err != nil {
		return Due{}, err
	}
	defer func() { _ = closer.Close() }()
	var d Due
	err = d.decodeValue(value)
	return d, err
}

// ReleaseUnsigned detaches a provisional row before a retry can move its
// due key. The caller checked that the journal has no request for this row.
// A false result means the scan no longer owns this due key.
func (q *Queue) ReleaseUnsigned(domain common.Hash, item Due) (bool, error) {
	nonce := *item.TransactionNonce
	key := dueKey(domain, item)
	held, err := q.heldBy(key, nonce)
	if err != nil || !held {
		return false, err
	}
	items, err := q.ReservedBatch(nonce)
	if err != nil {
		return false, err
	}
	b := q.db.NewBatch()
	defer func() { _ = b.Close() }()
	if err = b.Set(key, []byte{item.Failures}, nil); err != nil {
		return false, err
	}
	if len(items) > 0 {
		items = slices.DeleteFunc(items, func(r Reservation) bool { return r.Domain == domain && r.Due.Nonce == item.Nonce })
		if err = storeBatch(b, items); err != nil {
			return false, err
		}
	}
	err = b.Commit(pebble.Sync)
	return err == nil, err
}

func (q *Queue) Retry(domain common.Hash, old Due, at time.Time) error {
	// A submission may already have replaced this row with an in-flight reservation.
	current, err := q.queued(dueKey(domain, old))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	old.ProposedMessage = current.ProposedMessage
	return q.update(domain, old, &at, current.TransactionNonce, nil, NextFailureCount(current.Failures))
}

func (q *Queue) update(domain common.Hash, old Due, at *time.Time, txNonce *uint64, settled *Settlement, failures uint8) error {
	b := q.db.NewBatch()
	defer func() { _ = b.Close() }()
	if err := storeSettlement(b, settled); err != nil {
		return err
	}
	if failures == 0 {
		if err := b.Delete(spendingKey(domain, old.Nonce), nil); err != nil {
			return err
		}
	}
	old.Failures, old.TransactionNonce = failures, txNonce
	if err := updateDue(b, domain, old, at); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

func spendingDomain(domain common.Hash) []byte {
	return append([]byte(spendingPrefix), domain[:]...)
}

func spendingKey(domain common.Hash, nonce uint64) []byte {
	return binary.BigEndian.AppendUint64(spendingDomain(domain), nonce)
}

// UnreservedBlock reports an outstanding spending wait without scanning
// future due rows. Each source position can be rescheduled independently.
func (q *Queue) UnreservedBlock(domains []common.Hash) (string, error) {
	iter, err := q.db.NewIter(nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = iter.Close() }()
	for _, domain := range domains {
		prefix := spendingDomain(domain)
		if iter.SeekGE(prefix) && bytes.HasPrefix(iter.Key(), prefix) {
			return string(iter.Value()), iter.Error()
		}
		if err := iter.Error(); err != nil {
			return "", err
		}
	}
	return "", iter.Error()
}

// DeferSpending moves the selected rows and records their refusal in the
// same write, without reserving a transaction nonce.
func (q *Queue) DeferSpending(items []Reservation, next time.Time, reason string) error {
	b := q.db.NewBatch()
	defer func() { _ = b.Close() }()
	for _, item := range items {
		if err := b.Set(spendingKey(item.Domain, item.Due.Nonce), []byte(reason), nil); err != nil {
			return err
		}
		if err := updateDue(b, item.Domain, item.Due, &next); err != nil {
			return err
		}
	}
	return b.Commit(pebble.Sync)
}

func updateDue(b *pebble.Batch, domain common.Hash, item Due, at *time.Time) error {
	if err := b.Delete(dueKey(domain, item), nil); err != nil {
		return err
	}
	if at == nil {
		return b.Delete(noCodeSinceKey(domain, item.Nonce), nil)
	}
	item.At = millis(*at)
	return b.Set(dueKey(domain, item), item.value(), nil)
}

func storeSettlement(b *pebble.Batch, settled *Settlement) error {
	if settled == nil {
		return nil
	}
	raw, err := json.Marshal(settled)
	if err != nil {
		return err
	}
	key := append(append([]byte("receipt/"), settled.Transaction[:]...), settled.Message[:]...)
	return b.Set(key, raw, nil)
}

// SettlementCursor is independent of discovery and the current pending
// nonce. A new queue can replay every durable account receipt.
func (q *Queue) SettlementCursor() (uint64, error) {
	return q.cursor([]byte(settlementCursorKey))
}

// ImportSettlements publishes a complete prefix of account reports without
// changing live reservations or the retry state of unconsumed messages.
func (q *Queue) ImportSettlements(next uint64, settlements []Settlement) error {
	b := q.db.NewBatch()
	defer func() { _ = b.Close() }()
	for i := range settlements {
		if err := storeSettlement(b, &settlements[i]); err != nil {
			return err
		}
	}
	if err := b.Set([]byte(settlementCursorKey), binary.BigEndian.AppendUint64(nil, next), nil); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

func (q *Queue) Settled(hash, message common.Hash) (Settlement, error) {
	v, c, err := q.db.Get(append(append([]byte("receipt/"), hash[:]...), message[:]...))
	if err != nil {
		return Settlement{}, err
	}
	defer func() { _ = c.Close() }()
	var s Settlement
	err = json.Unmarshal(v, &s)
	return s, err
}

type Reservation struct {
	// The first row carries the spending refusal for the whole nonce.
	BlockedReason string `json:",omitempty"`
	// BlockedAfter counts journaled broadcast attempts at the refusal.
	BlockedAfter int `json:",omitempty"`
	Domain       common.Hash
	Due          Due
}

func (q *Queue) heldBy(key []byte, nonce uint64) (bool, error) {
	held, err := q.queued(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	return held.TransactionNonce != nil && *held.TransactionNonce == nonce, err
}

// An independent scan can move or release a row without changing the batch snapshot.
func (q *Queue) matchesBatch(stored, items []Reservation, nonce uint64) (bool, error) {
	if len(stored) != len(items) {
		return false, nil
	}
	for i, old := range stored {
		if old.Domain != items[i].Domain || old.Due.Nonce != items[i].Due.Nonce {
			return false, nil
		}
		held, err := q.heldBy(dueKey(old.Domain, old.Due), nonce)
		if err != nil || !held {
			return false, err
		}
	}
	return true, nil
}

// ResolvePrior returns the prior transaction's settlement for the selected
// message index, or nil for a verified proposal that never became its owner.
type ResolvePrior func(index int, prior Due) (*Settlement, error)

// RestoreBatch preserves the retry deadline only for the journal's ordered
// positions. A crash before journal submission can leave a different batch at N.
// Commit earlier settlements and new bindings together, even for future rows.
func (q *Queue) RestoreBatch(items []Reservation, next time.Time, nonce uint64, resolve ResolvePrior) error {
	stored, err := q.ReservedBatch(nonce)
	if err != nil {
		return err
	}
	matches, err := q.matchesBatch(stored, items, nonce)
	if err != nil {
		return err
	}
	if matches {
		copy(items, stored)
		return nil
	}
	b := q.db.NewBatch()
	defer func() { _ = b.Close() }()
	byDomain, err := q.releaseUnselected(b, stored, items, next, nonce)
	if err != nil {
		return err
	}
	for domain, positions := range byDomain {
		cursor, err := q.discovered(domain)
		if err != nil {
			return err
		}
		for n := range positions {
			if n >= cursor {
				if err := b.Set(earlyKey(domain, n), nil, nil); err != nil {
					return err
				}
			}
		}
		// Earlier restores can already have queued positions beyond the cursor.
		if err := q.deleteDuePositions(b, domain, positions, nonce, resolve); err != nil {
			return err
		}
	}
	return writeReservation(b, items, next, nonce, 0)
}

// After a crash before signing, a narrower scan can reuse this nonce
// for just one row. Release the other positions in the same WAL write.
func (q *Queue) releaseUnselected(b *pebble.Batch, stored, items []Reservation, next time.Time, nonce uint64) (map[common.Hash]map[uint64]int, error) {
	byDomain := make(map[common.Hash]map[uint64]int)
	for i, item := range items {
		if byDomain[item.Domain] == nil {
			byDomain[item.Domain] = make(map[uint64]int)
		}
		byDomain[item.Domain][item.Due.Nonce] = i
	}
	for _, old := range stored {
		if _, selected := byDomain[old.Domain][old.Due.Nonce]; selected {
			continue
		}
		if err := q.releaseStale(b, old, next, nonce); err != nil {
			return nil, err
		}
	}
	return byDomain, nil
}

// Only release a row still held by this reservation. A scan without a
// journal entry may already have rescheduled or retired it independently.
func (q *Queue) releaseStale(b *pebble.Batch, old Reservation, next time.Time, nonce uint64) error {
	key := dueKey(old.Domain, old.Due)
	held, err := q.heldBy(key, nonce)
	if err != nil || !held {
		return err
	}
	// A failed submission can leave a queue proposal without a journal
	// request. Detach it in place so nonce reuse cannot reset I/O backoff.
	if old.Due.Failures != 0 {
		return b.Set(key, []byte{old.Due.Failures}, nil)
	}
	if err := b.Delete(key, nil); err != nil {
		return err
	}
	return b.Set(dueKey(old.Domain, Due{Nonce: old.Due.Nonce, At: millis(next)}), nil, nil)
}

// Due keys sort by time first. Only queue reconstruction needs this scan.
func (q *Queue) deleteDuePositions(b *pebble.Batch, domain common.Hash, positions map[uint64]int, nonce uint64, resolve ResolvePrior) error {
	prefix := duePrefix(domain)
	iter, err := q.db.NewIter(&pebble.IterOptions{LowerBound: prefix})
	if err != nil {
		return err
	}
	defer func() { _ = iter.Close() }()
	for ok := iter.First(); ok && bytes.HasPrefix(iter.Key(), prefix); ok = iter.Next() {
		key := iter.Key()
		if len(key) != len(prefix)+16 {
			return errors.New("invalid due index")
		}
		n := binary.BigEndian.Uint64(key[len(prefix)+8:])
		index, selected := positions[n]
		if !selected {
			continue
		}
		prior := Due{Nonce: n, At: binary.BigEndian.Uint64(key[len(prefix):])}
		if err := prior.decodeValue(iter.Value()); err != nil {
			return err
		}
		if owner := prior.TransactionNonce; owner != nil && *owner != nonce {
			if *owner > nonce || resolve == nil {
				return txmanager.ErrBusy
			}
			settled, err := resolve(index, prior)
			if err != nil {
				return err
			}
			if err := storeSettlement(b, settled); err != nil {
				return err
			}
		}
		if err := b.Delete(key, nil); err != nil {
			return err
		}
	}
	return iter.Error()
}

// Reserve binds an entire ordinary transaction to its due rows in a single WAL write.
func (q *Queue) Reserve(items []Reservation, next time.Time, nonce uint64) error {
	var failures uint8
	for _, item := range items {
		failures = max(failures, item.Due.Failures)
	}
	b := q.db.NewBatch()
	defer func() { _ = b.Close() }()
	stored, err := q.ReservedBatch(nonce)
	if err != nil {
		return err
	}
	if len(stored) > 0 {
		if _, err = q.releaseUnselected(b, stored, items, next, nonce); err != nil {
			return err
		}
	}
	return writeReservation(b, items, next, nonce, failures)
}

// ClearSpendingBlock preserves the scheduling deadline and I/O backoff.
func (q *Queue) ClearSpendingBlock(nonce uint64) error {
	items, err := q.ReservedBatch(nonce)
	if err != nil || len(items) == 0 {
		return err
	}
	items[0].BlockedReason, items[0].BlockedAfter = "", 0
	b := q.db.NewBatch()
	defer func() { _ = b.Close() }()
	if err := storeBatch(b, items); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

func (q *Queue) RetryBatch(nonce uint64, next time.Time) error {
	items, err := q.ReservedBatch(nonce)
	if err != nil || len(items) == 0 {
		return err
	}
	items[0].Due.Failures = NextFailureCount(items[0].Due.Failures)
	return q.Reserve(items, next, nonce)
}

func writeReservation(b *pebble.Batch, items []Reservation, next time.Time, nonce uint64, failures uint8) error {
	for i, entry := range items {
		domain, item := entry.Domain, entry.Due
		if err := b.Delete(spendingKey(domain, item.Nonce), nil); err != nil {
			return err
		}
		if err := b.Delete(dueKey(domain, item), nil); err != nil {
			return err
		}
		item.Failures = failures
		item.At = millis(next)
		item.TransactionNonce = &nonce
		items[i].Due = item
		if err := b.Set(dueKey(domain, item), item.value(), nil); err != nil {
			return err
		}
	}
	// Only one unresolved transaction can be scheduled for this account.
	// Keep its ordered rows independently of the discovery scan window.
	if err := storeBatch(b, items); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

func storeBatch(b *pebble.Batch, items []Reservation) error {
	key := []byte(reservedBatchKey)
	if len(items) == 0 {
		return b.Delete(key, nil)
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	return b.Set(key, raw, nil)
}

func (q *Queue) ReservedBatch(nonce uint64) ([]Reservation, error) {
	raw, closer, err := q.db.Get([]byte(reservedBatchKey))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = closer.Close() }()
	var items []Reservation
	if err = json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	if len(items) == 0 || items[0].Due.TransactionNonce == nil || *items[0].Due.TransactionNonce != nonce {
		return nil, nil
	}
	return items, nil
}
