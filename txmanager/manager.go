// Package txmanager coordinates one working account on a fixed chain instance.
// Keep the journal on durable storage and open it from a single active process.
package txmanager

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/metisl2/metis/protocol"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool/blobpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

var (
	ErrNewView             = errors.New("resample canonical head")
	ErrBusy                = errors.New("a different intent already reserves this nonce")
	ErrUnattributedPending = errors.New("pending nonce has no matching journal attempt")
	ErrUnknownNonce        = errors.New("canonical account nonce has an unknown occupant")
	ErrReorg               = errors.New("authenticated irreversible chain history changed")
)

type Domain struct {
	GenesisHeight uint64
	Genesis       common.Hash
	ChainID       *big.Int
	Sender        common.Address
	FirstNonce    uint64 // First nonce owned by this journal.
	AllowReorg    bool   // Ethereum only. A common Metis execution block cannot be reverted.
}

const CancelPurpose = "cancel"

type Intent struct {
	Publication     *Publication `json:",omitempty"`
	Cancels         common.Hash
	Purpose         string
	Authorization   common.Hash
	ProtocolVersion protocol.ProtocolVersion
	Messages        []common.Hash
}

// View is selected by the caller's authenticated canonical chain reader.
// For Metis it is a jointly installed CommonHead execution block.
type View struct {
	Block *types.Header
}

type Chain interface {
	PendingNonceAt(context.Context, common.Address) (uint64, error)
	TransactionByHash(context.Context, common.Hash) (*types.Transaction, bool, error)
	ChainID(context.Context) (*big.Int, error)
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	NonceAtHash(context.Context, common.Address, common.Hash) (uint64, error)
	TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error)
	SendTransaction(context.Context, *types.Transaction) error
}

type Backend interface {
	KeyID() string
	Address() common.Address
	SignTransaction(context.Context, SigningRequest) (*types.Transaction, error)
}

// A lazy backend authenticates its key before the journal binds a nonce
// to it. Opening the signer must never request a signature.
type signerOpener interface {
	OpenSigner(context.Context) (Backend, error)
}

// Authorize rechecks spending permission, destination/selector, frozen
// message membership, limits and balance before each signature and broadcast.
type Authorize func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error)

type Version struct {
	LastSeen, UnseenSince           time.Time
	IntentID                        common.Hash
	Created, AcceptedAt, NextReplay time.Time
	OperationID                     string
	History                         []Attempt
	SigningAttempts                 uint64 `json:",omitempty"`
	Reservation                     *Reservation
	Purpose                         string
	Authorization                   common.Hash
	KeyID                           string
	Unsigned                        []byte
	Digest                          common.Hash
	Raw                             []byte
	Hash                            common.Hash
	Attempts                        uint64
	BroadcastAccepted               bool
}

type Inclusion struct {
	External                           bool     `json:",omitempty"`
	ActualBlobWei                      *big.Int `json:",omitempty"`
	ActualDAWei, DAOverReserveWei      *big.Int `json:",omitempty"`
	Authorization                      common.Hash
	Hash, Block                        common.Hash
	Height, Status, GasUsed, BlockTime uint64
	ExecutionFee                       *big.Int
}

type Record struct {
	PublicationSource string `json:",omitempty"`
	PastInclusions    []Inclusion
	AutoReplacements  uint64
	ID                common.Hash
	Intent            Intent
	Versions          []Version
	Included          *Inclusion
}

type Manager struct {
	indexedPublication bool
	readOnly           bool
	sending            bool
	signSeconds        float64
	signErrors         uint64
	Policy             Policy
	OperationID        string
	mu                 sync.Mutex
	db                 *pebble.DB
	domain             Domain
	chain              Chain
	backend            Backend
}

// Submission binds a business decision to one call. The account owns nonce
// and budget history, never the policy or archive callback of the last job.
type Submission struct {
	*Manager
	Authorize Authorize
	// BeforeBroadcast finishes external work and supplies the view against
	// which the saved version must be reconciled before sending.
	BeforeBroadcast func(context.Context, *types.Transaction) (View, error)
}

func (d Domain) Directory(root string) string {
	return filepath.Join(root, d.Genesis.Hex(), d.ChainID.String(), d.Sender.Hex())
}

func (d Domain) Validate() error {
	if d.ChainID == nil || d.ChainID.Sign() <= 0 || d.ChainID.BitLen() > 256 || d.Genesis == (common.Hash{}) || d.Sender == (common.Address{}) {
		return errors.New("invalid working account domain")
	}
	return nil
}

func Initialize(ctx context.Context, root string, d Domain, c Chain, v View) error {
	if d.Validate() != nil || root == "" || c == nil {
		return errors.New("invalid initialization configuration")
	}
	dir := d.Directory(root)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(entries) > 0 {
		return errors.New("account directory must be empty")
	}
	m := Manager{domain: d, chain: c}
	if err = m.canonical(ctx, v); err != nil {
		return err
	}
	genesis, err := c.HeaderByNumber(ctx, new(big.Int).SetUint64(d.GenesisHeight))
	if err != nil {
		return err
	}
	id, err := c.ChainID(ctx)
	if err != nil {
		return err
	}
	if genesis.Hash() != d.Genesis || id.Cmp(d.ChainID) != 0 {
		return errors.New("wrong execution chain instance")
	}
	n, err := c.NonceAtHash(ctx, d.Sender, v.Block.Hash())
	if err != nil {
		return err
	}
	pending, err := c.PendingNonceAt(ctx, d.Sender)
	if err != nil {
		return err
	}
	if pending != n || d.FirstNonce != 0 && d.FirstNonce != n {
		return errors.New("unattributed account nonce")
	}
	if err = m.canonical(ctx, v); err != nil {
		return err
	}
	d.FirstNonce = n
	return createJournal(root, d)
}

func createJournal(root string, d Domain) (err error) {
	db, err := pebble.Open(d.Directory(root), &pebble.Options{ErrorIfExists: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	header, err := json.Marshal(d)
	if err != nil {
		return err
	}
	b := db.NewBatch()
	defer func() { _ = b.Close() }()
	if err = b.Set([]byte("domain"), header, nil); err != nil {
		return err
	}
	if err = setCursors(b, d.FirstNonce); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

func setCursors(b *pebble.Batch, next uint64) error {
	value := binary.BigEndian.AppendUint64(nil, next)
	if err := b.Set([]byte("next"), value, nil); err != nil {
		return err
	}
	return b.Set(spendCursor, value, nil)
}

func Open(root string, d Domain, c Chain, backend Backend) (*Manager, error) {
	if c == nil || backend != nil && (backend.Address() != d.Sender || backend.KeyID() == "") {
		return nil, errors.New("incomplete transaction coordinator configuration")
	}
	return verifiedJournal(root, d, c, backend, false)
}

func ReadOnly(root string, d Domain) (*Manager, error) {
	return verifiedJournal(root, d, nil, nil, true)
}

// Verify outstanding liabilities before making a restored account available.
// Historical settled records are read on demand during canonical reconciliation.
func verifiedJournal(root string, d Domain, c Chain, backend Backend, readonly bool) (*Manager, error) {
	m, err := openJournal(root, d, c, backend, readonly)
	if err != nil {
		return nil, err
	}
	next, err := m.nextNonce()
	if err == nil {
		signer := types.LatestSignerForChainID(d.ChainID)
		var invalid error
		err = m.eachPending(next, func(n uint64, r Record) {
			if invalid != nil {
				return
			}
			for j, v := range r.Versions {
				if !d.validOutstanding(signer, n, r, j, v) {
					invalid = fmt.Errorf("invalid outstanding nonce %d version %d", n, j+1)

					return
				}
			}
		})
		err = errors.Join(err, invalid)
	}
	if err != nil {
		_ = m.Close()
		return nil, err
	}
	return m, nil
}

func (d Domain) validOutstanding(signer types.Signer, n uint64, r Record, j int, v Version) bool {
	tx, e := v.Request()
	if e != nil || tx.To() == nil || tx.Nonce() != n || tx.ChainId().Cmp(d.ChainID) != 0 || signer.Hash(tx) != v.Digest || v.KeyID == "" || v.SigningAttempts == 0 || uint64(len(v.History)) != v.Attempts {
		return false
	}
	i := r.Intent
	if v.Purpose == CancelPurpose {
		if j == 0 || r.Intent.Publication != nil || v.Authorization == i.Authorization || *tx.To() != d.Sender || tx.Value().Sign() != 0 || len(tx.Data()) != 0 {
			return false
		}
		i = Intent{Purpose: CancelPurpose, Cancels: r.ID, Authorization: v.Authorization, ProtocolVersion: i.ProtocolVersion, Messages: i.Messages}
	} else if v.Authorization != i.Authorization || v.Purpose != i.Purpose || v.IntentID != r.ID {
		return false
	}
	id, e := d.IntentID(n, i, tx)
	if e != nil || id != v.IntentID {
		return false
	}
	if tx.Type() == types.BlobTxType {
		if checkBlob(tx, i.Publication) != nil || v.Reservation.DA != nil {
			return false
		}
	} else if tx.Type() != types.DynamicFeeTxType || i.Publication != nil || v.Reservation.DA == nil {
		return false
	}
	risk, e := reservation(tx, v.Reservation.DA)
	if e != nil || !reflect.DeepEqual(risk, v.Reservation) {
		return false
	}
	if len(v.Raw) > 0 {
		var signed types.Transaction
		if signed.UnmarshalBinary(v.Raw) != nil || signed.Hash() != v.Hash || signer.Hash(&signed) != v.Digest {
			return false
		}
		sender, e := types.Sender(signer, &signed)
		if e != nil || sender != d.Sender {
			return false
		}
	} else if v.Hash != (common.Hash{}) || v.Attempts != 0 {
		return false
	}
	return true
}

func openJournal(root string, d Domain, c Chain, backend Backend, readonly bool) (*Manager, error) {
	if root == "" || d.Validate() != nil {
		return nil, errors.New("missing journal root or invalid domain")
	}
	db, err := pebble.Open(d.Directory(root), &pebble.Options{ErrorIfNotExists: true, ReadOnly: readonly})
	if err != nil {
		return nil, err
	}
	stored, closer, err := db.Get([]byte("domain"))
	var actual Domain
	if err == nil {
		err = json.Unmarshal(stored, &actual)
		if d.FirstNonce == 0 {
			d.FirstNonce = actual.FirstNonce
		}
		header, e := json.Marshal(d)
		if e != nil || !bytes.Equal(stored, header) {
			err = errors.New("nonce journal belongs to a different domain")
		}
		_ = closer.Close()
	}
	m := &Manager{readOnly: readonly, db: db, domain: actual, chain: c, backend: backend, Policy: Defaults(false)}
	if err == nil {
		next, e := m.nextNonce()
		through, f := m.accountedThrough()
		if e != nil || f != nil || next < actual.FirstNonce || through != next {
			err = errors.New("inconsistent journal cursor")
		}
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return m, nil
}

func (m *Manager) Close() error { return m.db.Close() }

const (
	freezeKey         = "frozen"
	nonceRecordPrefix = "nonce/"
	nonceRecordEnd    = "nonce0"
	unsettledPrefix   = "unsettled/"
	unsettledEnd      = "unsettled0"
	watchPrefix       = "watch/"
	watchEnd          = "watch0"
)

func nonceKey(n uint64) []byte { return binary.BigEndian.AppendUint64([]byte(nonceRecordPrefix), n) }

// NextPending reads the liability blocking the account, if any. A later
// reservation above a gap cannot stand in for the journal's next nonce.
func (m *Manager) NextPending() (*Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, err := m.nextNonce()
	if err != nil {
		return nil, err
	}
	r, err := m.Record(n)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (m *Manager) Record(n uint64) (Record, error) {
	v, c, err := m.db.Get(nonceKey(n))
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = c.Close() }()
	r, err := decodeRecord(n, v)
	if err == nil && m.readOnly && r.Intent.Publication != nil && r.PublicationSource == "" {
		// Previews can be the first operation after an upgrade, including
		// after interruption between two legacy records.
		var legacy bool
		legacy, err = m.legacyPublications()
		if legacy {
			r.PublicationSource = Explicit
		}
	}
	return r, err
}

func decodeRecord(nonce uint64, raw []byte) (Record, error) {
	var r Record
	if err := json.Unmarshal(raw, &r); err != nil {
		return Record{}, err
	}
	if len(r.Versions) == 0 && (r.Included == nil || !r.Included.External) {
		return Record{}, errors.New("missing journal versions")
	}
	for i, version := range r.Versions {
		if version.Reservation == nil {
			return Record{}, fmt.Errorf("nonce %d version %d: missing fee reservation", nonce, i+1)
		}
		total := version.Reservation.OperatingTotalWei
		if total == nil || total.Sign() < 0 {
			return Record{}, errors.New("invalid fee reservation")
		}
	}
	return r, nil
}

// A cursor change applies or reverts r.Included. Use that same receipt for
// counters, spending and history before persisting the resulting record.
func (m *Manager) save(n uint64, r Record, next *uint64) error {
	b := m.db.NewBatch()
	defer func() { _ = b.Close() }()
	rewind := next != nil && *next == n
	if next != nil {
		if err := changeSpend(b, m.db, r.Included, rewind); err != nil {
			return err
		}
		if err := setCursors(b, *next); err != nil {
			return err
		}
	}
	if err := m.count(b, r, next, n); err != nil {
		return err
	}
	if rewind {
		if err := rewindRecord(b, n, &r); err != nil {
			return err
		}
	} else if next != nil {
		if err := m.advanceRecord(b, n, r); err != nil {
			return err
		}
	}
	if rewind && len(r.Versions) == 0 {
		if err := b.Delete(nonceKey(n), nil); err != nil {
			return err
		}
	} else {
		v, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if err = b.Set(nonceKey(n), v, nil); err != nil {
			return err
		}
	}
	return b.Commit(pebble.Sync)
}

func (m *Manager) advanceRecord(b *pebble.Batch, n uint64, r Record) error {
	// Local winners must also pass pending attribution before thawing.
	if r.Included.External {
		f, err := m.Frozen()
		if err != nil {
			return err
		}
		if f != nil && f.Reason == reasonUnknownNonce && f.Nonce == n {
			if err = b.Delete([]byte(freezeKey), nil); err != nil {
				return err
			}
		}
	}
	if i := r.Included; i.DAOverReserveWei != nil && i.DAOverReserveWei.Sign() > 0 {
		if err := b.Set(binary.BigEndian.AppendUint64(overageKey(i.Authorization), n), i.Hash[:], nil); err != nil {
			return err
		}
	}
	if !m.domain.AllowReorg && len(r.Intent.Messages) > 0 {
		return b.Set(unsettledKey(n), r.ID[:], nil)
	}
	return nil
}

func orphanKey(i Inclusion) []byte {
	return append(append([]byte("orphan/"), i.Hash[:]...), i.Block[:]...)
}

func rewindRecord(b *pebble.Batch, n uint64, r *Record) error {
	past := *r.Included
	r.PastInclusions = append(r.PastInclusions, past)
	r.Included = nil
	// External history must outlive the active nonce record, including
	// when a local publication is subsequently retired.
	if past.External {
		data, err := json.Marshal(past)
		if err != nil {
			return err
		}
		if err = b.Set(orphanKey(past), data, nil); err != nil {
			return err
		}
	}
	if past.DAOverReserveWei != nil && past.DAOverReserveWei.Sign() > 0 {
		return b.Delete(binary.BigEndian.AppendUint64(overageKey(past.Authorization), n), nil)
	}
	return nil
}

func (m *Manager) canonical(ctx context.Context, view View) error {
	if view.Block == nil || view.Block.Number == nil || !view.Block.Number.IsUint64() {
		return errors.New("missing authenticated execution head")
	}
	header, err := m.chain.HeaderByNumber(ctx, view.Block.Number)
	if err != nil {
		return err
	}
	if header.Hash() != view.Block.Hash() {
		return ErrNewView
	}
	return nil
}

// Reconcile returns the lowest unresolved nonce. Every consumed nonce must
// have a matching persisted version and a receipt in the pinned history.
// ErrUnknownNonce and ErrUnattributedPending return the journal cursor for
// observation only. Neither error permits submitting at that nonce.
func (m *Manager) Reconcile(ctx context.Context, view View) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reconcile(ctx, view)
}

func (m *Manager) reconcile(ctx context.Context, view View) (nonce uint64, result error) {
	defer func() { result = m.freezeConflict(ctx, view, result) }()
	observed, err := m.chainNonce(ctx, view)
	if err != nil {
		return 0, err
	}
	f, err := m.Frozen()
	if err != nil {
		return 0, err
	}
	if !m.domain.AllowReorg && f != nil && f.Reason == reasonUnknownNonce {
		if err := m.checkFrozenHead(ctx, view, f); err != nil {
			return f.Nonce, err
		}
	}
	next, err := m.rewind(ctx, view, observed)
	if err != nil {
		return next, err
	}
	if m.domain.AllowReorg && f != nil && f.Reason == reasonUnknownNonce && observed > f.Nonce && view.Block.Number.Uint64() < f.Height {
		return next, ErrNewView
	}
	const maxReconcile = 64
	for start := next; next < observed; {
		if next-start >= maxReconcile {
			return 0, ErrNewView
		}

		r, err := m.Record(next)
		if errors.Is(err, pebble.ErrNotFound) {
			return next, ErrUnknownNonce
		}
		if err != nil {
			return 0, err
		}
		r.Included, err = m.findInclusion(ctx, view, r.Versions)
		if err != nil {
			return 0, err
		}
		if r.Included == nil {
			return next, fmt.Errorf("%w: %d", ErrUnknownNonce, next)
		}
		if err = m.canonical(ctx, view); err != nil {
			return 0, err
		}
		advance := next + 1
		if err = m.save(next, r, &advance); err != nil {
			return 0, err
		}
		next = advance
	}
	n, err := m.reconcilePool(ctx, view, next)
	if err != nil || f == nil || f.Reason != reasonUnknownNonce || n <= f.Nonce || f.RequiresOperator {
		return n, err
	}
	if !m.domain.AllowReorg {
		return n, m.db.Delete([]byte(freezeKey), pebble.Sync)
	}
	// A late receipt on the original chain resolves missing evidence.
	// Only the operator may acknowledge a change of history.
	present, err := m.contains(ctx, view, Inclusion{Height: f.Height, Block: f.Head})
	if err != nil {
		return n, err
	}
	if err = m.canonical(ctx, view); err != nil {
		return n, err
	}
	if !present {
		f.RequiresOperator = true
		return n, m.saveFreeze(*f)
	}
	return n, m.db.Delete([]byte(freezeKey), pebble.Sync)
}

// A Metis CommonHead is irreversible even when the account has no earlier
// inclusion, or the delayed receipt is in a shared prefix of both histories.
func (m *Manager) checkFrozenHead(ctx context.Context, view View, f *Freeze) error {
	present, err := m.contains(ctx, view, Inclusion{Height: f.Height, Block: f.Head})
	if err != nil {
		return err
	}
	if !present {
		return ErrReorg
	}
	return nil
}

func (m *Manager) freezeConflict(ctx context.Context, view View, result error) error {
	if !errors.Is(result, ErrUnknownNonce) && !errors.Is(result, ErrReorg) {
		return result
	}
	if err := m.canonical(ctx, view); err != nil {
		result = err
		return result
	}
	reason := Reason(result)
	existing, err := m.Frozen()
	if err != nil {
		result = errors.Join(result, err)
		return result
	}
	if existing != nil && existing.Reason == reasonHistoryConflict {
		return result
	}
	n, e := m.nextNonce()
	if e != nil {
		result = errors.Join(result, e)
		return result
	}
	f := Freeze{Nonce: n, Height: view.Block.Number.Uint64(), Reason: reason, At: time.Now().UTC(), Head: view.Block.Hash()}
	if existing != nil && existing.Reason == reason {
		f.RequiresOperator = existing.RequiresOperator
		// A rewind to a lower unknown nonce already displaced the old history.
		if n < existing.Nonce {
			f.RequiresOperator = true
		} else {
			present, err := m.contains(ctx, view, Inclusion{Height: existing.Height, Block: existing.Head})
			if err != nil {
				return err
			}
			if present && n == existing.Nonce {
				return result
			}
			if err := m.canonical(ctx, view); err != nil {
				return err
			}
			f.RequiresOperator = f.RequiresOperator || !present
		}
	}
	if err := m.saveFreeze(f); err != nil {
		return errors.Join(result, err)
	}
	return result
}

func (m *Manager) saveFreeze(f Freeze) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return m.db.Set([]byte(freezeKey), b, pebble.Sync)
}

func (m *Manager) reconcilePool(ctx context.Context, view View, next uint64) (uint64, error) {
	// Attribute every pending nonce to a known hash. Pool observations can
	// pause signing but never advance the journal.
	pendingNonce, err := m.chain.PendingNonceAt(ctx, m.domain.Sender)
	if err != nil {
		return 0, err
	}
	for n := next; ; n++ {
		r, err := m.Record(n)
		if errors.Is(err, pebble.ErrNotFound) {
			if n < pendingNonce {
				return next, ErrUnattributedPending
			}
			break
		}
		if err != nil {
			return 0, err
		}
		if n == next {
			winner, err := m.findInclusion(ctx, view, r.Versions)
			if err != nil {
				return 0, err
			}
			if winner != nil {
				return 0, errors.New("receipt conflicts with account nonce")
			}
		}

		seenPending, err := m.observeVersions(ctx, view, n, r)
		if err != nil {
			return 0, err
		}
		if n < pendingNonce && !seenPending {
			return next, ErrUnattributedPending
		}
		if n >= pendingNonce || n+1 == pendingNonce {
			break
		}
	}
	return next, m.canonical(ctx, view)
}

func (m *Manager) observeVersions(ctx context.Context, view View, n uint64, r Record) (bool, error) {
	seenPending := false
	changed := false
	now := time.Now().UTC()
	for j := range r.Versions {
		v := &r.Versions[j]
		if len(v.Raw) == 0 {
			continue
		}
		tx, pending, err := m.chain.TransactionByHash(ctx, v.Hash)
		if errors.Is(err, ethereum.NotFound) {
			if v.UnseenSince.IsZero() {
				v.UnseenSince = now
				changed = true
			}
			continue
		}
		if err != nil {
			return false, err
		}
		if tx == nil || tx.Hash() != v.Hash || !pending {
			return false, ErrNewView
		}
		seenPending = seenPending || v.Attempts > 0
		v.LastSeen = now
		v.UnseenSince = time.Time{}
		if v.AcceptedAt.IsZero() {
			v.AcceptedAt = now
		}
		changed = true
	}
	// Preview checks the same pending hashes without persisting sightings
	// or starting an absence timer for automatic replay.
	if changed && !m.readOnly {
		if err := m.canonical(ctx, view); err != nil {
			return false, err
		}
		if err := m.save(n, r, nil); err != nil {
			return false, err
		}
	}
	return seenPending, nil
}

func (m *Manager) chainNonce(ctx context.Context, view View) (uint64, error) {
	id, err := m.chain.ChainID(ctx)
	if err != nil {
		return 0, err
	}
	genesis, err := m.chain.HeaderByNumber(ctx, new(big.Int).SetUint64(m.domain.GenesisHeight))
	if err != nil {
		return 0, err
	}
	if id.Cmp(m.domain.ChainID) != 0 || genesis.Hash() != m.domain.Genesis {
		return 0, errors.New("wrong execution chain instance")
	}
	if err = m.canonical(ctx, view); err != nil {
		return 0, err
	}
	if m.domain.AllowReorg {
		if _, err = m.observeEthereumFinality(ctx, view); err != nil {
			return 0, err
		}
	}
	observed, err := m.chain.NonceAtHash(ctx, m.domain.Sender, view.Block.Hash())
	if err != nil {
		return 0, err
	}
	if observed < m.domain.FirstNonce {
		// No managed nonce has been consumed in this view.
		return 0, ErrNewView
	}
	return observed, nil
}

func (m *Manager) rewind(ctx context.Context, view View, observed uint64) (uint64, error) {
	next, err := m.nextNonce()
	if err != nil {
		return 0, err
	}
	for start := next; next > m.domain.FirstNonce; {
		if start-next >= 64 {
			return 0, ErrNewView
		}
		n := next - 1
		r, err := m.Record(n)
		if err != nil {
			return 0, err
		}
		if r.Included == nil {
			return 0, errors.New("missing prior nonce inclusion")
		}
		present, err := m.contains(ctx, view, *r.Included)
		if err != nil {
			return 0, err
		}
		if present {
			if observed < next {
				return next, ErrUnknownNonce
			}
			break
		}
		if !m.domain.AllowReorg {
			return 0, ErrReorg
		}
		if m.readOnly {
			return 0, errors.New("prior inclusion changed, reconcile the account before proceeding")
		}
		if err = m.canonical(ctx, view); err != nil {
			return 0, err
		}
		if err = m.save(n, r, &n); err != nil {
			return 0, err
		}
		next = n
	}
	return next, nil
}

func (m *Manager) contains(ctx context.Context, view View, included Inclusion) (bool, error) {
	if included.Height > view.Block.Number.Uint64() {
		// A shorter RPC history cannot distinguish a reorg from sync lag.
		return false, ErrNewView
	}
	h, err := m.chain.HeaderByNumber(ctx, new(big.Int).SetUint64(included.Height))
	if err != nil {
		return false, err
	}
	return h.Hash() == included.Block, nil
}

func (m *Manager) findInclusion(ctx context.Context, view View, versions []Version) (*Inclusion, error) {
	var incomplete error
	var winner *Inclusion
	for _, version := range versions {
		if len(version.Raw) == 0 {
			continue
		}
		receipt, err := m.chain.TransactionReceipt(ctx, version.Hash)
		if errors.Is(err, ethereum.NotFound) {
			continue
		}
		if err != nil {
			incomplete = err
			continue
		}
		if receipt == nil || receipt.TxHash != version.Hash || receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() || !validAmount(receipt.EffectiveGasPrice) || receipt.Status > 1 {
			incomplete = errors.New("incomplete transaction receipt")
			continue
		}
		if receipt.BlockNumber.Cmp(view.Block.Number) > 0 {
			incomplete = ErrNewView
			continue
		}
		block, err := m.chain.HeaderByNumber(ctx, receipt.BlockNumber)
		if err != nil {
			incomplete = err
			continue
		}
		if block.Hash() != receipt.BlockHash {
			continue
		}
		if winner != nil {
			return nil, errors.New("conflicting canonical receipts")
		}
		i := &Inclusion{BlockTime: block.Time, Authorization: version.Authorization, Hash: receipt.TxHash, Block: receipt.BlockHash, Height: receipt.BlockNumber.Uint64(), Status: receipt.Status, GasUsed: receipt.GasUsed, ExecutionFee: new(big.Int).Mul(receipt.EffectiveGasPrice, new(big.Int).SetUint64(receipt.GasUsed))}

		if version.Reservation.BlobGas != 0 {
			if receipt.BlobGasUsed != version.Reservation.BlobGas || !validAmount(receipt.BlobGasPrice) {
				return nil, errors.New("missing blob fee evidence")
			}
			i.ActualBlobWei = new(big.Int).Mul(receipt.BlobGasPrice, new(big.Int).SetUint64(receipt.BlobGasUsed))
			if i.ActualBlobWei.Cmp(version.Reservation.MaxBlobFeeWei) > 0 {
				return nil, errors.New("blob cost exceeds signed maximum")
			}
		}
		if err = m.chargeInclusion(ctx, version, i); err != nil {
			return nil, err
		}
		winner = i
	}
	if winner != nil {
		return winner, nil
	}
	return nil, incomplete
}

// CheckpointEthereumFinality returns a durable finalized height for retiring
// publication watches. The tag may have advanced since nonce reconciliation.
func (m *Manager) CheckpointEthereumFinality(ctx context.Context, view View) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readOnly || !m.domain.AllowReorg {
		return 0, errors.New("finality checkpoint requires a writable Ethereum account")
	}
	if err := m.canonical(ctx, view); err != nil {
		return 0, err
	}
	height, err := m.observeEthereumFinality(ctx, view)
	return height, m.freezeConflict(ctx, view, err)
}

func (m *Manager) observeEthereumFinality(ctx context.Context, view View) (uint64, error) {
	final, err := m.chain.HeaderByNumber(ctx, big.NewInt(int64(gethrpc.FinalizedBlockNumber)))
	if err != nil {
		return 0, err
	}
	if err := m.checkpoint(ctx, view, final); err != nil {
		return 0, err
	}
	return final.Number.Uint64(), nil
}

// The Ethereum adapter supplies an authenticated finalized head. A rollback
// across that anchor freezes the domain even if no monitored nonce changed.
func (m *Manager) checkpoint(ctx context.Context, view View, final *types.Header) error {
	if final.Number.Cmp(view.Block.Number) > 0 {
		return ErrNewView
	}
	key := []byte("ethereum-finalized")
	stored, c, err := m.db.Get(key)
	switch {
	case err == nil:
		if len(stored) != 8+common.HashLength {
			_ = c.Close()
			return errors.New("corrupt finalized checkpoint")
		}
		height := binary.BigEndian.Uint64(stored)
		id := common.Hash(stored[8:])
		_ = c.Close()
		if final.Number.Uint64() == height && final.Hash() != id {
			return ErrReorg
		}
		// The tag may still be cached on an old branch. Check the numbered
		// history even when the tag exactly matches the checkpoint.
		present, err := m.contains(ctx, view, Inclusion{Height: height, Block: id})
		if err != nil {
			return err
		}
		if !present {
			return ErrReorg
		}
		if final.Number.Uint64() < height {
			return ErrNewView
		}
		if final.Number.Uint64() == height {
			return nil
		}
	case errors.Is(err, pebble.ErrNotFound):
	default:
		return err
	}
	h, err := m.chain.HeaderByNumber(ctx, final.Number)
	if err != nil {
		return err
	}
	if h.Hash() != final.Hash() {
		return ErrReorg
	}
	if m.readOnly {
		return nil
	}
	hash := final.Hash()
	return m.db.Set(key, append(binary.BigEndian.AppendUint64(nil, final.Number.Uint64()), hash[:]...), pebble.Sync)
}

// Submit reserves, signs and broadcasts a dynamic-fee call. Repeating the
// exact request rebroadcasts the persisted bytes. An explicit replacement
// can change fees, gas and proof after the authorization policy validates the frozen intent.
func (m Submission) Submit(ctx context.Context, view View, intent Intent, tx *types.Transaction, replace bool) (common.Hash, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if intent.Purpose == CancelPurpose || intent.Cancels != (common.Hash{}) {
		return common.Hash{}, errors.New("use the controlled cancellation operation")
	}
	return m.submit(ctx, view, intent, tx, replace)
}

// RecoverPublicationSignature retries a lost signing response at the exact
// journaled price. It never enters the archive or broadcast path.
func (m Submission) RecoverPublicationSignature(ctx context.Context, view View, nonce uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.backend == nil {
		return ErrBusy
	}
	next, err := m.reconcile(ctx, view)
	if err != nil {
		return err
	}
	if next != nonce {
		return ErrBusy
	}
	r, err := m.Record(nonce)
	if err != nil {
		return err
	}
	if version, _ := r.InterruptedPublication(); version == 0 {
		return ErrBusy
	}
	last := &r.Versions[len(r.Versions)-1]
	// A manually staged version still requires explicit operator recovery.
	if len(last.Raw) != 0 || last.SigningAttempts == 0 || (last.OperationID != "" && m.OperationID == "") {
		return ErrBusy
	}
	tx, err := last.Request()
	if err != nil {
		return err
	}
	return m.sign(ctx, view, nonce, &r, last, r.Intent, tx, types.LatestSignerForChainID(m.domain.ChainID))
}

// Cancel retains all signed versions and the original intent. The only cancellation
// transaction is a zero-value self-transfer at the same unresolved nonce.
func (m Submission) Cancel(ctx context.Context, view View, nonce uint64, original, authorization common.Hash, feeCap, tip *big.Int) (common.Hash, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.Record(nonce)
	if err != nil {
		return common.Hash{}, err
	}
	if original == (common.Hash{}) || original != rec.ID || len(rec.Versions) == 0 || (len(rec.Versions[0].Raw) == 0 && rec.Versions[0].SigningAttempts == 0) || authorization == rec.Intent.Authorization {
		return common.Hash{}, errors.New("cancellation requires the original signing request and an independent authorization")
	}
	if feeCap == nil || tip == nil || feeCap.Sign() < 0 || tip.Sign() < 0 {
		return common.Hash{}, errors.New("invalid cancellation fee")
	}
	cancel, tx := m.CancellationRequest(rec, nonce, authorization, Quote{Fee: feeCap, Tip: tip})
	return m.submit(ctx, view, cancel, tx, true)
}

// CancellationRequest constructs the same zero-value self-transfer for
// read-only preflight and submission under the original intent.
func (m *Manager) CancellationRequest(rec Record, nonce uint64, authorization common.Hash, q Quote) (Intent, *types.Transaction) {
	cancel := Intent{Purpose: CancelPurpose, Cancels: rec.ID, Authorization: authorization, ProtocolVersion: rec.Intent.ProtocolVersion, Messages: rec.Intent.Messages}
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: m.domain.ChainID, Nonce: nonce, Gas: params.TxGas, GasFeeCap: q.Fee, GasTipCap: q.Tip, To: &m.domain.Sender})
	return cancel, tx
}

func (m Submission) submit(ctx context.Context, view View, intent Intent, tx *types.Transaction, replace bool) (common.Hash, error) {
	if m.backend == nil {
		return common.Hash{}, errors.New("observation-only coordinator")
	}
	n, err := m.reconcile(ctx, view)
	if err != nil {
		return common.Hash{}, err
	}
	if f, e := m.Frozen(); e != nil {
		return common.Hash{}, e
	} else if f != nil {
		return common.Hash{}, errors.New("account frozen pending reconciliation")
	}
	if err = m.validateRequest(n, intent, tx); err != nil {
		return common.Hash{}, err
	}
	approval, err := m.authorizedReservation(ctx, view, intent, tx, nil)
	if err != nil {
		return common.Hash{}, err
	}
	rec, err := m.reserve(n, intent, tx)
	if err != nil {
		return common.Hash{}, err
	}
	if err = m.stage(&rec, intent, tx, replace, approval.Reservation); err != nil {
		return common.Hash{}, err
	}
	signer := types.LatestSignerForChainID(m.domain.ChainID)
	version := &rec.Versions[len(rec.Versions)-1]
	// The pool may have acquired the exact version since the worker
	// decided to replay it. Honor the newer observation from reconcile.
	if version.suppressReplay(m.OperationID) {
		return version.Hash, nil
	}
	if err = m.sign(ctx, view, n, &rec, version, intent, tx, signer); err != nil {
		return common.Hash{}, err
	}
	return m.broadcast(ctx, view, intent, tx, rec, signer)
}

func (m *Manager) validateRequest(n uint64, intent Intent, tx *types.Transaction) error {
	if tx == nil || tx.Nonce() != n || n == math.MaxUint64 || (tx.Type() != types.DynamicFeeTxType && tx.Type() != types.BlobTxType) || !validAmount(tx.GasFeeCap()) || !validAmount(tx.GasTipCap()) || !validAmount(tx.Value()) || tx.ChainId().Cmp(m.domain.ChainID) != 0 || tx.To() == nil || tx.GasFeeCap().Cmp(tx.GasTipCap()) < 0 {
		return errors.New("invalid transaction type, chain, destination, fee or nonce")
	}
	v, r, s := tx.RawSignatureValues()
	if v.Sign() != 0 || r.Sign() != 0 || s.Sign() != 0 {
		return errors.New("expected unsigned request")
	}
	if intent.Purpose == "" || intent.Authorization == (common.Hash{}) || (tx.Type() == types.DynamicFeeTxType && (intent.ProtocolVersion == 0 || len(intent.Messages) == 0 || intent.Publication != nil)) ||
		(tx.Type() == types.BlobTxType && intent.ProtocolVersion != 0) {
		return errors.New("incomplete transaction intent")
	}
	if tx.Type() == types.BlobTxType {
		if !m.domain.AllowReorg || len(intent.Messages) != 0 {
			return errors.New("invalid blob domain")
		}
		if err := checkBlob(tx, intent.Publication); err != nil {
			return err
		}
	}
	return nil
}

func (m Submission) broadcast(ctx context.Context, view View, intent Intent, tx *types.Transaction, rec Record, signer types.Signer) (common.Hash, error) {
	n := tx.Nonce()
	version := &rec.Versions[len(rec.Versions)-1]
	var err error
	var signed types.Transaction
	if err = signed.UnmarshalBinary(version.Raw); err != nil {
		return common.Hash{}, err
	}
	if signed.Hash() != version.Hash || signer.Hash(&signed) != signer.Hash(tx) {
		return common.Hash{}, errors.New("persisted signed version differs from request")
	}
	if err = m.canonical(ctx, view); err != nil {
		return version.Hash, err
	}
	if signed.Type() == types.BlobTxType {
		if err := checkBlob(&signed, intent.Publication); err != nil {
			return version.Hash, err
		}
	}
	if from, e := types.Sender(signer, &signed); e != nil || from != m.domain.Sender {
		return version.Hash, errors.New("wrong persisted sender")
	}
	if m.BeforeBroadcast != nil {
		view, err = m.BeforeBroadcast(ctx, &signed)
		if err != nil {
			return version.Hash, err
		}
		next, err := m.reconcile(ctx, view)
		if err != nil {
			return version.Hash, err
		}
		if next != n {
			return version.Hash, ErrNewView
		}
		// Reconciliation may have updated pool observations for any version.
		rec, err = m.Record(n)
		if err != nil {
			return version.Hash, err
		}
		version = &rec.Versions[len(rec.Versions)-1]
		if version.suppressReplay(m.OperationID) {
			return version.Hash, nil
		}
	}
	approval, err := m.recheck(ctx, view, intent, tx, version)
	if err != nil {
		return version.Hash, err
	}
	ctx, cancel := context.WithDeadline(ctx, approval.expires)
	defer cancel()
	if err = m.canonical(ctx, view); err != nil {
		return version.Hash, err
	}
	now := time.Now().UTC()
	delay := m.Policy.Backoff << min(version.Attempts, 10)

	version.NextReplay = now.Add(delay + time.Duration(rand.Int64N(int64(delay/10)+1))) // #nosec G404 -- retry jitter only.
	version.Attempts++
	version.History = append(version.History, Attempt{At: now, Result: Unknown, OperationID: m.OperationID})
	m.sending = true
	err = m.save(n, rec, nil)
	m.sending = false
	if err != nil {
		return version.Hash, err
	}
	if err := ctx.Err(); err != nil {
		return version.Hash, err
	}
	result := classify(m.chain.SendTransaction(ctx, &signed))
	version.History[len(version.History)-1].Result = result
	if result == Accepted {
		version.BroadcastAccepted = true
		if version.AcceptedAt.IsZero() {
			version.AcceptedAt = now
		}
	}
	if err = m.save(n, rec, nil); err != nil {
		return version.Hash, err
	}
	if result != Accepted {
		return version.Hash, fmt.Errorf("broadcast: %s", result)
	}
	return version.Hash, nil
}

func (m *Manager) reserve(n uint64, intent Intent, tx *types.Transaction) (Record, error) {
	id, err := m.domain.IntentID(n, intent, tx)
	if err != nil {
		return Record{}, err
	}
	rec, err := m.Record(n)
	if errors.Is(err, pebble.ErrNotFound) {
		// Rewinding an external occupant can leave a hole below a
		// signed request. Only existing obligations can be recovered.
		if err := m.requireLastNonce(n); err != nil {
			return Record{}, err
		}
		rec = Record{ID: id, Intent: intent}
		if intent.Publication != nil {
			rec.PublicationSource = PublicationSource(m.indexedPublication)
		}
	} else if err != nil {
		return Record{}, err
	}
	if intent.Publication != nil && rec.PublicationSource != PublicationSource(m.indexedPublication) {
		return Record{}, ErrBusy
	}
	if rec.ID != id && rec.ID != intent.Cancels {
		return Record{}, ErrBusy
	}
	return rec, nil
}

func (m *Manager) validateReplacement(last Version, intent Intent, tx *types.Transaction, replace bool) error {
	var prev types.Transaction
	if err := prev.UnmarshalBinary(last.Unsigned); err != nil {
		return err
	}
	cancelUnknown := intent.Purpose == CancelPurpose && last.SigningAttempts > 0
	pct := max(m.Policy.PriceBumpPercent, legacypool.DefaultConfig.PriceBump)
	if tx.Type() == types.BlobTxType {
		pct = max(pct, blobpool.DefaultConfig.PriceBump)
		if prev.Type() != tx.Type() || !bytes.Equal(tx.Data(), prev.Data()) || tx.Gas() != prev.Gas() || tx.BlobGasFeeCap().Cmp(bump(prev.BlobGasFeeCap(), pct)) < 0 {
			return errors.New("invalid blob replacement")
		}
	}
	if !replace || (len(last.Raw) == 0 && !cancelUnknown) || tx.GasFeeCap().Cmp(bump(prev.GasFeeCap(), pct)) < 0 || tx.GasTipCap().Cmp(bump(prev.GasTipCap(), pct)) < 0 {
		return errors.New("replacement requires a signed predecessor and higher fees")
	}
	return nil
}

// A deterministic signer would recreate the retired version hash, allowing
// an old operator command to match a new occupation of the same nonce.
func (m *Manager) checkRetiredDigest(tx *types.Transaction, digest common.Hash) error {
	if tx.Type() != types.BlobTxType {
		return nil
	}
	_, closer, err := m.db.Get(retiredKey(digest))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_ = closer.Close()
	return errors.New("publication request retired, different fee quote required")
}

func (m *Manager) stage(rec *Record, intent Intent, tx *types.Transaction, replace bool, risk *Reservation) error {
	unsigned, err := tx.MarshalBinary()
	if err != nil {
		return err
	}
	if len(rec.Versions) > 0 {
		last := rec.Versions[len(rec.Versions)-1]
		if last.Purpose == CancelPurpose && intent.Purpose != CancelPurpose {
			return ErrBusy
		}
		candidate := unsigned
		if tx.Type() == types.BlobTxType && len(last.Raw) > 0 {
			candidate, err = tx.WithoutBlobTxSidecar().MarshalBinary()
			if err != nil {
				return err
			}
		}
		if bytes.Equal(last.Unsigned, candidate) {
			if last.Purpose != intent.Purpose || last.Authorization != intent.Authorization {
				return errors.New("signed version has a different spending authorization")
			}
			return nil
		}
		if err = m.validateReplacement(last, intent, tx, replace); err != nil {
			return err
		}
	}
	digest := types.LatestSignerForChainID(m.domain.ChainID).Hash(tx)
	if err := m.checkRetiredDigest(tx, digest); err != nil {
		return err
	}
	id, err := m.domain.IntentID(tx.Nonce(), intent, tx)
	if err != nil {
		return err
	}
	if len(rec.Versions) > 0 && m.OperationID == "" && intent.Purpose != CancelPurpose {
		rec.AutoReplacements++
	}
	rec.Versions = append(rec.Versions, Version{Created: time.Now().UTC(), IntentID: id, OperationID: m.OperationID, Reservation: risk, Purpose: intent.Purpose, Authorization: intent.Authorization, KeyID: m.backend.KeyID(), Unsigned: unsigned, Digest: digest})
	// sign commits this version together with its first signing attempt.
	return nil
}

func (m Submission) sign(ctx context.Context, view View, n uint64, rec *Record, version *Version, intent Intent, tx *types.Transaction, signer types.Signer) error {
	if len(version.Raw) != 0 {
		return nil
	}
	if err := version.checkSigningKey(m.backend.KeyID()); err != nil {
		return err
	}
	approval, err := m.recheck(ctx, view, intent, tx, version)
	if err != nil {
		return err
	}
	if err := version.CheckSignLimit(m.Policy); err != nil {
		return err
	}
	backend := m.backend
	var opening time.Duration
	if opener, ok := backend.(signerOpener); ok {
		openCtx, cancel := context.WithDeadline(ctx, approval.expires)
		started := time.Now()
		backend, err = opener.OpenSigner(openCtx)
		opening = time.Since(started)
		cancel()
		if err == nil && (backend.KeyID() != version.KeyID || backend.Address() != m.domain.Sender) {
			err = errors.New("opened signer differs from requested key")
		}
		if err != nil {
			m.signSeconds = opening.Seconds()
			m.signErrors++
			return err
		}
		// Opening credentials can outlive a permission change. Recheck
		// the frozen request before binding the nonce and use the new expiry.
		approval, err = m.recheck(ctx, view, intent, tx, version)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithDeadline(ctx, approval.expires)
	defer cancel()
	if err := m.canonical(ctx, view); err != nil {
		return err
	}
	version.SigningAttempts++
	if err := m.save(n, *rec, nil); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	started := time.Now()
	signed, err := backend.SignTransaction(ctx, SigningRequest{Domain: m.domain, Nonce: n, IntentID: version.IntentID, Version: uint64(len(rec.Versions)), Unsigned: tx, KeyID: version.KeyID, Digest: version.Digest})
	m.signSeconds = (opening + time.Since(started)).Seconds()
	if err != nil {
		m.signErrors++
		return err
	}
	if signed == nil || signed.Type() != tx.Type() || signer.Hash(signed) != version.Digest {
		return errors.New("signer changed requested fields")
	}
	from, err := types.Sender(signer, signed)
	if err != nil || from != m.domain.Sender {
		return errors.New("signature does not recover working account")
	}
	if signed.Type() == types.BlobTxType {
		if err = checkBlob(signed, intent.Publication); err != nil {
			return err
		}
		version.Unsigned, err = tx.WithoutBlobTxSidecar().MarshalBinary()
		if err != nil {
			return err
		}
	}
	version.Raw, err = signed.MarshalBinary()
	if err != nil {
		return err
	}
	version.Hash = signed.Hash()
	return m.save(n, *rec, nil)
}

// Only the reservation is durable. Each action needs a fresh permission.
type approvedSpend struct {
	*Reservation
	expires time.Time
}

// A new quote cannot silently increase the operational reserve on an already
// frozen signature. A newly authorized replacement has its own reservation.
func (m Submission) recheck(ctx context.Context, view View, intent Intent, tx *types.Transaction, v *Version) (approvedSpend, error) {
	current, err := m.authorizedReservation(ctx, view, intent, tx, v.Reservation.OperatingTotalWei)
	if err != nil {
		return approvedSpend{}, err
	}
	if v.Reservation.DAExposure != current.DAExposure || (current.DA != nil && v.Reservation.DA.ReserveWei.Cmp(current.DA.EstimateWei) < 0) {
		return approvedSpend{}, errors.New("frozen fee reservation insufficient for active signing or broadcast")
	}
	return current, nil
}

func (m *Manager) nextNonce() (uint64, error) {
	v, c, err := m.db.Get([]byte("next"))
	if err != nil {
		return 0, err
	}
	if len(v) != 8 {
		_ = c.Close()
		return 0, errors.New("invalid journal cursor")
	}
	next := binary.BigEndian.Uint64(v)
	_ = c.Close()
	return next, nil
}

func (m Submission) authorizedReservation(ctx context.Context, view View, intent Intent, tx *types.Transaction, frozen *big.Int) (approvedSpend, error) {
	if f, e := m.Frozen(); e != nil {
		return approvedSpend{}, e
	} else if f != nil {
		return approvedSpend{}, ErrBusy
	}
	if m.Authorize == nil {
		return approvedSpend{}, errors.New("observation only")
	}
	if err := m.checkSpending(intent.Authorization); err != nil {
		return approvedSpend{}, err
	}
	q, err := m.Authorize(ctx, view, intent, tx)
	if err != nil {
		return approvedSpend{}, err
	}
	if q == nil || (tx.Type() == types.DynamicFeeTxType) != (q.DA != nil) || (q.DA != nil && q.DA.ProtocolVersion != intent.ProtocolVersion) {
		return approvedSpend{}, errors.New("missing approval or wrong fee evidence")
	}
	risk, err := reservation(tx, q.DA)
	if err != nil {
		return approvedSpend{}, err
	}
	total := risk.OperatingTotalWei
	if frozen != nil && frozen.Cmp(total) > 0 {
		total = frozen
	}
	if err = m.authorizeSpend(ctx, view, intent.Authorization, tx.Nonce(), total, q); err != nil {
		return approvedSpend{}, err
	}
	if !time.Now().Before(q.Expires) {
		return approvedSpend{}, errors.New("spending permission expired")
	}
	return approvedSpend{risk, q.Expires}, nil
}

const publicationSourcesKey = "publication-sources"

func (m *Manager) legacyPublications() (bool, error) {
	_, closer, err := m.db.Get([]byte(publicationSourcesKey))
	if errors.Is(err, pebble.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, closer.Close()
}

// ConfigurePublication runs under the exclusive journal lock. Signed records
// contain whole Blob sidecars, so persist one nonce at a time. Until the final
// marker commits, a restart can safely resume by skipping labeled records.
func (m *Manager) ConfigurePublication(indexed bool) error {
	m.indexedPublication = indexed
	legacy, err := m.legacyPublications()
	if err != nil || !legacy {
		return err
	}
	it, err := m.db.NewIter(&pebble.IterOptions{LowerBound: nonceKey(0), UpperBound: []byte(nonceRecordEnd)})
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	for ok := it.First(); ok; ok = it.Next() {
		var r Record
		if err = json.Unmarshal(it.Value(), &r); err != nil {
			return err
		}
		if r.Intent.Publication == nil || r.PublicationSource != "" {
			continue
		}
		r.PublicationSource = Explicit
		b, e := json.Marshal(r)
		if e != nil {
			return e
		}
		if e = m.db.Set(it.Key(), b, pebble.Sync); e != nil {
			return e
		}
	}
	if err = it.Error(); err != nil {
		return err
	}
	return m.db.Set([]byte(publicationSourcesKey), []byte{1}, pebble.Sync)
}

const (
	Explicit = "Explicit"
	Indexed  = "Indexed"
)

func PublicationSource(indexed bool) string {
	if indexed {
		return Indexed
	}
	return Explicit
}
