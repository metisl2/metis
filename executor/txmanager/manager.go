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
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

var (
	ErrBusy         = errors.New("a different intent already reserves this nonce")
	ErrUnknownNonce = errors.New("canonical account nonce has an unknown occupant")
	ErrReorg        = errors.New("authenticated irreversible chain history changed")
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
	Cancels       common.Hash
	Purpose       string
	Authorization common.Hash
	Profile       common.Hash
	Messages      []common.Hash
}

// View is selected by the caller's authenticated canonical chain reader.
// For Metis it is a jointly installed CommonHead execution block.
type View struct {
	Block *types.Header
}

type Chain interface {
	ChainID(context.Context) (*big.Int, error)
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	NonceAtHash(context.Context, common.Address, common.Hash) (uint64, error)
	TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error)
	SendTransaction(context.Context, *types.Transaction) error
}

type Backend interface {
	KeyID() string
	SignTx(context.Context, *types.Transaction, types.Signer) (*types.Transaction, error)
}

// Authorize rechecks spending permission, destination/selector, frozen
// message membership, limits and balance before each signature and broadcast.
type Authorize func(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error)

type Version struct {
	SigningAttempts   uint64 `json:",omitempty"`
	Reservation       *Reservation
	Purpose           string
	Authorization     common.Hash
	KeyID             string
	Unsigned          []byte
	Digest            common.Hash
	Raw               []byte
	Hash              common.Hash
	Attempts          uint64
	BroadcastAccepted bool
}

type Inclusion struct {
	ActualDAWei, DAOverReserveWei      *big.Int `json:",omitempty"`
	Authorization                      common.Hash
	Hash, Block                        common.Hash
	Height, Status, GasUsed, BlockTime uint64
	ExecutionFee                       *big.Int
}

type Record struct {
	ID       common.Hash
	Intent   Intent
	Versions []Version
	Included *Inclusion
}

type Manager struct {
	mu        sync.Mutex
	db        *pebble.DB
	domain    Domain
	chain     Chain
	backend   Backend
	authorize Authorize
}

func Open(dir string, domain Domain, chain Chain, backend Backend, authorize Authorize) (*Manager, error) {
	if domain.ChainID == nil || domain.ChainID.Sign() <= 0 || domain.Genesis == (common.Hash{}) || domain.Sender == (common.Address{}) || chain == nil || (backend == nil) != (authorize == nil) {
		return nil, errors.New("incomplete transaction coordinator configuration")
	}
	domain.ChainID = new(big.Int).Set(domain.ChainID)
	db, err := pebble.Open(dir, &pebble.Options{})
	if err != nil {
		return nil, err
	}
	header, err := json.Marshal(domain)
	if err == nil {
		stored, closer, e := db.Get([]byte("domain"))
		switch {
		case errors.Is(e, pebble.ErrNotFound):
			b := db.NewBatch()
			err = b.Set([]byte("domain"), header, nil)
			if err == nil {
				err = b.Set([]byte("next"), binary.BigEndian.AppendUint64(nil, domain.FirstNonce), nil)
			}
			if err == nil {
				err = b.Commit(pebble.Sync)
			}
			_ = b.Close()
		case e != nil:
			err = e
		default:
			if !bytes.Equal(stored, header) {
				err = errors.New("nonce journal belongs to a different domain")
			}
			_ = closer.Close()
		}
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Manager{db: db, domain: domain, chain: chain, backend: backend, authorize: authorize}, nil
}

func (m *Manager) Close() error { return m.db.Close() }

const nonceRecordPrefix = "nonce/"

func nonceKey(n uint64) []byte { return binary.BigEndian.AppendUint64([]byte(nonceRecordPrefix), n) }

func (m *Manager) Record(n uint64) (Record, error) {
	v, c, err := m.db.Get(nonceKey(n))
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = c.Close() }()
	return decodeRecord(n, v)
}

func decodeRecord(nonce uint64, raw []byte) (Record, error) {
	var r Record
	if err := json.Unmarshal(raw, &r); err != nil {
		return Record{}, err
	}
	for i, version := range r.Versions {
		if version.Reservation == nil {
			return Record{}, fmt.Errorf("nonce %d version %d: missing fee reservation", nonce, i+1)
		}
	}
	return r, nil
}

func (m *Manager) save(n uint64, r Record, next *uint64) error {
	v, err := json.Marshal(r)
	if err != nil {
		return err
	}
	b := m.db.NewBatch()
	defer func() { _ = b.Close() }()
	if err = b.Set(nonceKey(n), v, nil); err != nil {
		return err
	}
	if next != nil {
		if *next == n {
			if err = m.rollbackSpend(b, n); err != nil {
				return err
			}
		}
		if err = updateOverage(b, n, r, *next == n); err != nil {
			return err
		}
		if err = b.Set([]byte("next"), binary.BigEndian.AppendUint64(nil, *next), nil); err != nil {
			return err
		}
	}
	return b.Commit(pebble.Sync)
}

func updateOverage(b *pebble.Batch, n uint64, r Record, rewind bool) error {
	if r.Included != nil && r.Included.DAOverReserveWei != nil && r.Included.DAOverReserveWei.Sign() > 0 {
		i := r.Included
		if err := b.Set(binary.BigEndian.AppendUint64(overageKey(i.Authorization), n), i.Hash[:], nil); err != nil {
			return err
		}
	} else if rewind {
		for _, v := range r.Versions {
			if err := b.Delete(binary.BigEndian.AppendUint64(overageKey(v.Authorization), n), nil); err != nil {
				return err
			}
		}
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
		return errors.New("pinned execution view changed")
	}
	return nil
}

// Reconcile returns the lowest unresolved nonce. Every consumed nonce must
// have a matching persisted version and a receipt in the pinned history.
func (m *Manager) Reconcile(ctx context.Context, view View) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reconcile(ctx, view)
}

func (m *Manager) reconcile(ctx context.Context, view View) (uint64, error) {
	observed, err := m.chainNonce(ctx, view)
	if err != nil {
		return 0, err
	}
	next, err := m.rewind(ctx, view, observed)
	if err != nil {
		return 0, err
	}
	for next < observed {
		r, err := m.Record(next)
		if errors.Is(err, pebble.ErrNotFound) {
			return 0, ErrUnknownNonce
		}
		if err != nil {
			return 0, err
		}
		r.Included, err = m.findInclusion(ctx, view, r.Versions)
		if err != nil {
			return 0, err
		}
		if r.Included == nil {
			return 0, fmt.Errorf("%w: %d", ErrUnknownNonce, next)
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
	return next, m.canonical(ctx, view)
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
		if err = m.observeEthereumFinality(ctx, view); err != nil {
			return 0, err
		}
	}
	observed, err := m.chain.NonceAtHash(ctx, m.domain.Sender, view.Block.Hash())
	if err != nil {
		return 0, err
	}
	if observed < m.domain.FirstNonce {
		return 0, ErrUnknownNonce
	}
	return observed, nil
}

func (m *Manager) rewind(ctx context.Context, view View, observed uint64) (uint64, error) {
	next, err := m.nextNonce()
	if err != nil {
		return 0, err
	}
	for next > m.domain.FirstNonce {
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
				return 0, ErrUnknownNonce
			}
			break
		}
		if !m.domain.AllowReorg {
			return 0, ErrReorg
		}
		if err = m.canonical(ctx, view); err != nil {
			return 0, err
		}
		r.Included = nil
		if err = m.save(n, r, &n); err != nil {
			return 0, err
		}
		next = n
	}
	return next, nil
}

func (m *Manager) contains(ctx context.Context, view View, included Inclusion) (bool, error) {
	if included.Height > view.Block.Number.Uint64() {
		tip, err := m.chain.HeaderByNumber(ctx, nil)
		if err != nil {
			return false, err
		}
		if tip.Number.Cmp(view.Block.Number) > 0 {
			return false, errors.New("execution view predates recorded canonical inclusion")
		}
		return false, nil
	}
	h, err := m.chain.HeaderByNumber(ctx, new(big.Int).SetUint64(included.Height))
	if err != nil {
		return false, err
	}
	return h.Hash() == included.Block, nil
}

func (m *Manager) findInclusion(ctx context.Context, view View, versions []Version) (*Inclusion, error) {
	for _, version := range versions {
		if len(version.Raw) == 0 {
			continue
		}
		receipt, err := m.chain.TransactionReceipt(ctx, version.Hash)
		if errors.Is(err, ethereum.NotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if receipt.TxHash != version.Hash || receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() || receipt.EffectiveGasPrice == nil {
			return nil, errors.New("incomplete transaction receipt")
		}
		if receipt.BlockNumber.Cmp(view.Block.Number) > 0 {
			continue
		}
		block, err := m.chain.HeaderByNumber(ctx, receipt.BlockNumber)
		if err != nil {
			return nil, err
		}
		if block.Hash() != receipt.BlockHash {
			continue
		}
		i := &Inclusion{BlockTime: block.Time, Authorization: version.Authorization, Hash: receipt.TxHash, Block: receipt.BlockHash, Height: receipt.BlockNumber.Uint64(), Status: receipt.Status, GasUsed: receipt.GasUsed, ExecutionFee: new(big.Int).Mul(receipt.EffectiveGasPrice, new(big.Int).SetUint64(receipt.GasUsed))}
		return i, m.chargeInclusion(ctx, version, i)
	}
	return nil, nil
}

// The Ethereum adapter supplies an authenticated finalized head. A rollback
// across that anchor freezes the domain even if no monitored nonce changed.
func (m *Manager) observeEthereumFinality(ctx context.Context, view View) error {
	final, err := m.chain.HeaderByNumber(ctx, big.NewInt(int64(gethrpc.FinalizedBlockNumber)))
	if err != nil {
		return err
	}
	if final.Number.Cmp(view.Block.Number) > 0 {
		return errors.New("pinned head predates Ethereum finality")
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
		if final.Number.Uint64() < height {
			return ErrReorg
		}
		if final.Number.Uint64() == height {
			if final.Hash() != id {
				return ErrReorg
			}
			return nil
		}
		prev, err := m.chain.HeaderByNumber(ctx, new(big.Int).SetUint64(height))
		if err != nil {
			return err
		}
		if prev.Hash() != id {
			return ErrReorg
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
	hash := final.Hash()
	return m.db.Set(key, append(binary.BigEndian.AppendUint64(nil, final.Number.Uint64()), hash[:]...), pebble.Sync)
}

// Submit reserves, signs and broadcasts a dynamic-fee call. Repeating the
// exact request rebroadcasts the persisted bytes. An explicit replacement
// can change fees, gas and proof after the authorization policy validates the frozen intent.
func (m *Manager) Submit(ctx context.Context, view View, intent Intent, tx *types.Transaction, replace bool) (common.Hash, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if intent.Purpose == CancelPurpose || intent.Cancels != (common.Hash{}) {
		return common.Hash{}, errors.New("use the controlled cancellation operation")
	}
	return m.submit(ctx, view, intent, tx, replace)
}

// Cancel retains all signed versions and the original intent. The only cancellation
// transaction is a zero-value self-transfer at the same unresolved nonce.
func (m *Manager) Cancel(ctx context.Context, view View, nonce uint64, original, authorization common.Hash, feeCap, tip *big.Int) (common.Hash, error) {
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
	cancel := Intent{Purpose: CancelPurpose, Cancels: original, Authorization: authorization, Profile: rec.Intent.Profile, Messages: rec.Intent.Messages}
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: m.domain.ChainID, Nonce: nonce, Gas: params.TxGas, GasFeeCap: feeCap, GasTipCap: tip, To: &m.domain.Sender})
	return m.submit(ctx, view, cancel, tx, true)
}

func (m *Manager) submit(ctx context.Context, view View, intent Intent, tx *types.Transaction, replace bool) (common.Hash, error) {
	if m.backend == nil {
		return common.Hash{}, errors.New("observation-only coordinator")
	}
	n, err := m.reconcile(ctx, view)
	if err != nil {
		return common.Hash{}, err
	}
	if tx == nil || tx.Nonce() != n || n == math.MaxUint64 || tx.Type() != types.DynamicFeeTxType || tx.ChainId().Cmp(m.domain.ChainID) != 0 || tx.To() == nil || tx.GasFeeCap().Cmp(tx.GasTipCap()) < 0 {
		return common.Hash{}, errors.New("invalid transaction type, chain, destination, fee or nonce")
	}
	v, r, s := tx.RawSignatureValues()
	if v.Sign() != 0 || r.Sign() != 0 || s.Sign() != 0 {
		return common.Hash{}, errors.New("expected unsigned request")
	}
	if intent.Purpose == "" || intent.Authorization == (common.Hash{}) || intent.Profile == (common.Hash{}) || len(intent.Messages) == 0 {
		return common.Hash{}, errors.New("incomplete transaction intent")
	}
	risk, err := m.authorizedReservation(ctx, view, intent, tx, nil)
	if err != nil {
		return common.Hash{}, err
	}
	rec, err := m.reserve(n, intent, tx)
	if err != nil {
		return common.Hash{}, err
	}
	if err = m.stage(&rec, intent, tx, replace, risk); err != nil {
		return common.Hash{}, err
	}
	signer := types.LatestSignerForChainID(m.domain.ChainID)
	version := &rec.Versions[len(rec.Versions)-1]
	if err = m.sign(ctx, view, n, &rec, version, intent, tx, signer); err != nil {
		return common.Hash{}, err
	}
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
	if err = m.recheck(ctx, view, intent, tx, version); err != nil {
		return version.Hash, err
	}
	version.Attempts++
	if err = m.save(n, rec, nil); err != nil {
		return version.Hash, err
	}
	if err = m.chain.SendTransaction(ctx, &signed); err != nil {
		return version.Hash, err
	}
	version.BroadcastAccepted = true
	return version.Hash, m.save(n, rec, nil)
}

func (m *Manager) reserve(n uint64, intent Intent, tx *types.Transaction) (Record, error) {
	enc, err := rlp.EncodeToBytes(struct {
		Tag     string
		Genesis common.Hash
		Chain   *big.Int
		Sender  common.Address
		Nonce   uint64
		Intent  Intent
		To      common.Address
		Value   *big.Int
	}{"METIS_EXECUTOR_TX_INTENT_V1", m.domain.Genesis, m.domain.ChainID, m.domain.Sender, n, intent, *tx.To(), tx.Value()})
	if err != nil {
		return Record{}, err
	}
	id := crypto.Keccak256Hash(enc)
	rec, err := m.Record(n)
	if errors.Is(err, pebble.ErrNotFound) {
		rec = Record{ID: id, Intent: intent}
	} else if err != nil {
		return Record{}, err
	}
	if rec.ID != id && rec.ID != intent.Cancels {
		return Record{}, ErrBusy
	}
	return rec, nil
}
func (m *Manager) stage(rec *Record, intent Intent, tx *types.Transaction, replace bool, risk *Reservation) error {
	unsigned, err := tx.MarshalBinary()
	if err != nil {
		return err
	}
	signer := types.LatestSignerForChainID(m.domain.ChainID)
	if len(rec.Versions) > 0 {
		last := rec.Versions[len(rec.Versions)-1]
		if bytes.Equal(last.Unsigned, unsigned) && (last.Purpose != intent.Purpose || last.Authorization != intent.Authorization) {
			return errors.New("signed version has a different spending authorization")
		}
		if !bytes.Equal(last.Unsigned, unsigned) {
			var prev types.Transaction
			if err = prev.UnmarshalBinary(last.Unsigned); err != nil {
				return err
			}
			cancelUnknown := intent.Purpose == CancelPurpose && last.SigningAttempts > 0
			if !replace || (len(last.Raw) == 0 && !cancelUnknown) || tx.GasFeeCap().Cmp(prev.GasFeeCap()) <= 0 || tx.GasTipCap().Cmp(prev.GasTipCap()) <= 0 {
				return errors.New("replacement requires a signed predecessor and higher fees")
			}
		}
	}
	if len(rec.Versions) == 0 || !bytes.Equal(rec.Versions[len(rec.Versions)-1].Unsigned, unsigned) {
		rec.Versions = append(rec.Versions, Version{Reservation: risk, Purpose: intent.Purpose, Authorization: intent.Authorization, KeyID: m.backend.KeyID(), Unsigned: unsigned, Digest: signer.Hash(tx)})
		// sign commits this version together with its first signing attempt.
	}
	return nil
}
func (m *Manager) sign(ctx context.Context, view View, n uint64, rec *Record, version *Version, intent Intent, tx *types.Transaction, signer types.Signer) error {
	if len(version.Raw) == 0 {
		if version.KeyID != m.backend.KeyID() {
			return errors.New("pending sign request belongs to a different key")
		}
		if err := m.recheck(ctx, view, intent, tx, version); err != nil {
			return err
		}
		version.SigningAttempts++
		if err := m.save(n, *rec, nil); err != nil {
			return err
		}
		signed, err := m.backend.SignTx(ctx, tx, signer)
		if err != nil {
			return err
		}
		if signed == nil || signed.Type() != tx.Type() || signer.Hash(signed) != version.Digest {
			return errors.New("signer changed requested fields")
		}
		from, err := types.Sender(signer, signed)
		if err != nil || from != m.domain.Sender {
			return errors.New("signature does not recover working account")
		}
		version.Raw, err = signed.MarshalBinary()
		if err != nil {
			return err
		}
		version.Hash = signed.Hash()
		if err = m.save(n, *rec, nil); err != nil {
			return err
		}
	}
	return nil
}

// A new quote cannot silently increase the operational reserve on an already
// frozen signature. A newly authorized replacement has its own reservation.
func (m *Manager) recheck(ctx context.Context, view View, intent Intent, tx *types.Transaction, v *Version) error {
	current, err := m.authorizedReservation(ctx, view, intent, tx, v.Reservation.OperatingTotalWei)
	if err != nil {
		return err
	}
	if v.Reservation.DAExposure != current.DAExposure || (current.DA != nil && v.Reservation.DA.ReserveWei.Cmp(current.DA.EstimateWei) < 0) {
		return errors.New("frozen fee reservation insufficient for active signing or broadcast")
	}
	return nil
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

func (m *Manager) authorizedReservation(ctx context.Context, view View, intent Intent, tx *types.Transaction, frozen *big.Int) (*Reservation, error) {
	if err := m.checkSpending(intent.Authorization); err != nil {
		return nil, err
	}
	q, err := m.authorize(ctx, view, intent, tx)
	if err != nil {
		return nil, err
	}
	if q == nil {
		return reservation(tx, nil)
	}
	risk, err := reservation(tx, q.DA)
	if err != nil {
		return nil, err
	}
	total := risk.OperatingTotalWei
	if frozen != nil && frozen.Cmp(total) > 0 {
		total = frozen
	}
	if err = m.authorizeSpend(ctx, view, intent.Authorization, tx.Nonce(), total, q); err != nil {
		return nil, err
	}
	return risk, nil
}
