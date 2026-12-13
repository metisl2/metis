package txpool

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/gethconfig"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

// Pool serializes admission and refresh against the installed view.
type Pool struct {
	sourceMu                 sync.Mutex
	sources                  *lru.Cache[common.Hash, poolSource]
	mu                       sync.Mutex
	current                  func() View
	pool                     *legacypool.LegacyPool
	parent                   protocol.Head
	header                   *types.Header
	price                    *uint64
	index                    uint64
	globalSlots, globalQueue uint64
	Telemetry                *telemetry.Node
	OnAdmission              func(common.Hash)
}

func (p *Pool) CanEstimateFees() bool { return p.index != 0 }

// View supplies execution and fee inputs from a single installed parent.
type View interface {
	Head() protocol.Head
	ExecutionParameters() protocol.ExecutionParameters
	ExecutionChain() execution.Chain
	OpenExecutionPublication(*types.Header) (*protocol.SourcePublication, []byte, error)
	ParentProjection(*types.Header, common.Hash, []byte) ([]byte, error)
	NextDAPrice(*protocol.SourcePublication) uint64
	EstimateOpen(*types.Header, common.Hash, uint64) (protocol.Open, error)
	EstimateContext() execution.NormalContext
	SequencerBeneficiary(index, openTime uint64) (common.Address, error)
}

type poolChain struct{ current func() View }

func (c poolChain) Config() *params.ChainConfig { return c.current().ExecutionChain().Config() }

func (c poolChain) CurrentBlock() *types.Header {
	return c.current().ExecutionChain().CurrentHeader()
}

func (c poolChain) GetBlock(hash common.Hash, height uint64) *types.Block {
	return c.current().ExecutionChain().GetBlock(hash, height)
}

func (c poolChain) StateAt(root common.Hash, _ *big.Int, _ uint64) (*elstate.StateDB, error) {
	return c.current().ExecutionChain().StateAt(root, nil, 0)
}

const poolSourceCacheSize = 8

type poolSource struct {
	publication *protocol.SourcePublication
	input       []byte
	projection  []byte
	projected   bool
}

func New[V View](current func() V, index uint64) (*Pool, error) {
	return NewConfigured(current, index, Limits{})
}

type Limits struct{ AccountSlots, AccountQueue, GlobalSlots, GlobalQueue, PriceBump uint64 }

func NewConfigured[V View](current func() V, index uint64, limits Limits) (*Pool, error) {
	cfg := gethconfig.TxPool
	if limits.AccountSlots != 0 {
		cfg.AccountSlots = limits.AccountSlots
	}
	if limits.AccountQueue != 0 {
		cfg.AccountQueue = limits.AccountQueue
	}
	if limits.GlobalSlots != 0 {
		cfg.GlobalSlots = limits.GlobalSlots
	}
	if limits.GlobalQueue != 0 {
		cfg.GlobalQueue = limits.GlobalQueue
	}
	if limits.PriceBump != 0 {
		cfg.PriceBump = limits.PriceBump
	}
	view := current()
	read := func() View { return current() }
	pool := legacypool.New(cfg, poolChain{read})
	header := view.ExecutionChain().CurrentHeader()
	if err := pool.Init(cfg.PriceLimit, header, txpool.NewReservationTracker().NewHandle(0)); err != nil {
		return nil, err
	}
	return &Pool{
		globalSlots: cfg.GlobalSlots, globalQueue: cfg.GlobalQueue, current: read, pool: pool, parent: view.Head(), header: header, index: index,
		sources: lru.NewCache[common.Hash, poolSource](poolSourceCacheSize),
	}, nil
}
func (p *Pool) Close() error { return p.pool.Close() }

// SwitchState prevents an admission from retaining the old state while
// installing the replacement and resets geth's cached head StateDB.
func (p *Pool) SwitchState(publish func() (func() error, error)) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	cleanup, err := publish()
	if cleanup == nil {
		return err
	}
	view := p.current()
	p.header = view.ExecutionChain().CurrentHeader()
	p.pool.Reset(nil, p.header)
	p.parent, p.price = view.Head(), nil
	return errors.Join(err, cleanup())
}

func (p *Pool) refresh(view View) {
	if view.Head() == p.parent {
		return
	}
	header := p.header
	if p.parent.ExecutionHash != view.Head().ExecutionHash {
		header = view.ExecutionChain().CurrentHeader()
		p.pool.Reset(p.header, header)
	}
	p.parent, p.header, p.price = view.Head(), header, nil
}

// installedSource shares authenticated source data between admission and
// estimation. Projection is opened only when estimating execution.
func (p *Pool) installedSource(view View, header *types.Header, withProjection bool) (poolSource, error) {
	if header == nil {
		return poolSource{}, errors.New("missing installed execution header")
	}
	hash := header.Hash()
	if source, ok := p.sources.Get(hash); ok && (!withProjection || source.projected) {
		return source, nil
	}
	p.sourceMu.Lock()
	defer p.sourceMu.Unlock()
	source, ok := p.sources.Get(hash)
	if !ok {
		publication, input, err := view.OpenExecutionPublication(header)
		if err != nil {
			return poolSource{}, err
		}
		source = poolSource{publication: publication, input: input}
		p.sources.Add(hash, source)
	}
	if withProjection && !source.projected {
		projection, err := view.ParentProjection(header, source.publication.AnchorRoot, source.input)
		if err != nil {
			return poolSource{}, err
		}
		source.projection, source.projected, source.input = projection, true, nil
		p.sources.Add(hash, source)
	}
	return source, nil
}

// daPrice applies the native fee parameters of the refreshed common head.
func (p *Pool) daPrice(view View) (uint64, error) {
	if p.price == nil {
		source, err := p.installedSource(view, p.header, false)
		if err != nil {
			return 0, err
		}
		price := view.NextDAPrice(source.publication)
		p.price = &price
	}
	return *p.price, nil
}

// Submit accounts for the remaining signed transactions of this sender, including replacements.
func (p *Pool) Submit(raw []byte) (common.Hash, error) {
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		if p.Telemetry != nil {
			p.Telemetry.Admissions.WithLabelValues("rejected").Inc()
		}
		return common.Hash{}, err
	}
	return p.Admit(tx)
}

// Admit validates and inserts a decoded envelope against the current common head.
func (p *Pool) Admit(tx *types.Transaction) (common.Hash, error) {
	p.mu.Lock()
	hash, err := p.admit(tx)
	if p.Telemetry != nil {
		result := "accepted"
		if errors.Is(err, txpool.ErrAlreadyKnown) {
			result = "already_known"
		} else if err != nil {
			result = "rejected"
		}
		p.Telemetry.Admissions.WithLabelValues(result).Inc()
	}
	notify := p.OnAdmission
	p.mu.Unlock()
	if err == nil && notify != nil {
		notify(hash)
	}
	return hash, err
}

func (p *Pool) admit(tx *types.Transaction) (common.Hash, error) {
	view := p.current()
	p.refresh(view)
	limit, err := view.ExecutionParameters().AdmissionLimit(p.header.GasLimit)
	if err != nil {
		return common.Hash{}, err
	}
	if tx.Gas() > limit {
		return common.Hash{}, core.ErrGasLimitReached
	}
	if err := p.pool.ValidateTxBasics(tx); err != nil {
		return common.Hash{}, err
	}
	from, err := types.Sender(types.LatestSigner(view.ExecutionChain().Config()), tx)
	if err != nil {
		return common.Hash{}, err
	}
	db, err := view.ExecutionChain().StateAt(p.header.Root, nil, 0)
	if err != nil {
		return common.Hash{}, err
	}
	price, err := p.daPrice(view)
	if err != nil {
		return common.Hash{}, err
	}
	balance := db.GetBalance(from).ToBig()
	if err := db.Error(); err != nil {
		return common.Hash{}, err
	}
	if err := reserveTxBudget(tx, balance, price); err != nil {
		return common.Hash{}, err
	}
	pending, queued := p.pool.ContentFrom(from)
	for _, list := range [][]*types.Transaction{pending, queued} {
		for _, other := range list {
			if other.Nonce() == tx.Nonce() {
				continue
			}
			if err := reserveTxBudget(other, balance, price); err != nil {
				return common.Hash{}, err
			}
		}
	}
	if err := p.pool.Add([]*types.Transaction{tx}, true)[0]; err != nil {
		return common.Hash{}, err
	}
	return tx.Hash(), nil
}

// Select returns nonce-contiguous prefixes affordable under the candidate limits.
func (p *Pool) Select(parent protocol.Head, header *types.Header, maxBytes uint64) ([][]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	view := p.current()
	if view.Head() != parent {
		return nil, errors.New("candidate parent differs from installed head")
	}
	p.refresh(view)
	db, err := view.ExecutionChain().StateAt(p.header.Root, nil, 0)
	if err != nil {
		return nil, err
	}
	price, err := p.daPrice(view)
	if err != nil {
		return nil, err
	}
	policy := view.ExecutionParameters()
	return p.pending(min(maxBytes, policy.MaxCandidateBytes), policy.MaxTransactions, db, header, price)
}

type accountHead struct {
	tx      *types.Transaction
	tip     *big.Int
	balance *big.Int
	rest    []*txpool.LazyTransaction
}
type accountHeap []*accountHead

func (q accountHeap) Len() int { return len(q) }
func (q accountHeap) Less(i, j int) bool {
	a, b := q[i], q[j]
	if cmp := a.tip.Cmp(b.tip); cmp != 0 {
		return cmp > 0
	}
	if a.tx.Size() != b.tx.Size() {
		return a.tx.Size() < b.tx.Size()
	}
	return a.tx.Hash().Cmp(b.tx.Hash()) < 0
}
func (q accountHeap) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *accountHeap) Push(v any)   { *q = append(*q, v.(*accountHead)) }
func (q *accountHeap) Pop() any {
	i := len(*q) - 1
	item := (*q)[i]
	(*q)[i] = nil
	*q = (*q)[:i]
	return item
}

func (p *Pool) pending(maxBytes, maxCount uint64, db *elstate.StateDB, h *types.Header, price uint64) ([][]byte, error) {
	pending, _ := p.pool.Pending(txpool.PendingFilter{MinTip: common.U2560, BaseFee: uint256.MustFromBig(h.BaseFee)})
	q := make(accountHeap, 0, len(pending))
	advance := func(a *accountHead) {
		if len(a.rest) == 0 {
			return
		}
		a.tx, a.rest = a.rest[0].Resolve(), a.rest[1:]
		if a.tx == nil {
			return
		}
		tip, err := a.tx.EffectiveGasTip(h.BaseFee)
		if err != nil {
			return
		}
		a.tip = tip
		heap.Push(&q, a)
	}
	for addr, list := range pending {
		advance(&accountHead{balance: db.GetBalance(addr).ToBig(), rest: list})
	}
	fixed, err := protocol.SizeSSZ(&protocol.Input{})
	if err != nil {
		return nil, err
	}
	used := uint64(fixed) // #nosec G115 -- SizeSSZ returned a nonnegative byte count.
	gasLeft := h.GasLimit
	// Reserve a full Amsterdam header, empty ommers and maximum withdrawal list.
	header := types.CopyHeader(h)
	header.GasUsed = h.GasLimit
	header.WithdrawalsHash, header.RequestsHash, header.BlockAccessListHash = new(common.Hash), new(common.Hash), new(common.Hash)
	encoded, err := rlp.EncodeToBytes(header)
	if err != nil {
		return nil, err
	}
	const withdrawalBytes = 3*9 + common.AddressLength + 1 // three uint64s and an address
	overhead := uint64(len(encoded)) + 1 + rlp.ListSize(state.PaymentLimit*rlp.ListSize(withdrawalBytes))
	var txBytes uint64
	var out [][]byte
	for q.Len() > 0 && uint64(len(out)) < maxCount {
		a := heap.Pop(&q).(*accountHead)
		tx := a.tx
		size := tx.Size()
		extent := size
		if tx.Type() != types.LegacyTxType {
			extent = rlp.ListSize(size)
		}
		if size > protocol.MaxEncodedTxBytes || gasLeft < tx.Gas() || used+size+4 > maxBytes || rlp.ListSize(overhead+rlp.ListSize(txBytes+extent)) > params.MaxBlockSize {
			continue
		}
		if err := reserveTxBudget(tx, a.balance, price); err != nil {
			if errors.Is(err, core.ErrInsufficientFunds) {
				continue
			}
			return nil, err
		}
		raw, err := tx.MarshalBinary()
		if err != nil {
			return nil, err
		}
		gasLeft -= tx.Gas()
		txBytes += extent
		used += size + 4
		out = append(out, raw)
		advance(a)
	}
	if p.Telemetry != nil && len(pending) > 0 && q.Len() == 0 && uint64(len(out)) < maxCount && gasLeft >= params.TxGas {
		count, _ := p.pool.Stats()
		if len(out) < count {
			p.Telemetry.Logger.Warn("selectable transactions exhausted", "gas_left", gasLeft, "selected", len(out), "pending", count)
		}
	}
	return out, db.Error()
}

// PendingAccount returns the next executable nonce and splits the pool at the first ineligible transaction.
func (p *Pool) PendingAccount(addr common.Address) (uint64, types.Transactions, types.Transactions, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.current()
	p.refresh(n)
	baseFee := eip1559.CalcBaseFee(n.ExecutionChain().Config(), p.header)
	db, err := n.ExecutionChain().StateAt(p.header.Root, nil, 0)
	if err != nil {
		return 0, nil, nil, err
	}
	ready, queued := p.pool.ContentFrom(addr)
	balance := db.GetBalance(addr).ToBig()
	price, err := p.daPrice(n)
	if err != nil {
		return 0, nil, nil, err
	}
	next, err := n.ExecutionParameters().NextGasLimit(p.header.GasLimit)
	if err != nil {
		return 0, nil, nil, err
	}
	count := 0
	for _, tx := range ready {
		if tx.Gas() > min(next, params.MaxTxTotalGas) || tx.GasFeeCapIntCmp(baseFee) < 0 {
			break
		}
		err := reserveTxBudget(tx, balance, price)
		if errors.Is(err, core.ErrInsufficientFunds) {
			break
		}
		if err != nil {
			return 0, nil, nil, err
		}
		count++
	}
	return db.GetNonce(addr) + uint64(count), ready[:count], append(ready[count:], queued...), db.Error()
}

// reserveTxBudget consumes one nonce's execution, value and DA reservation.
func reserveTxBudget(tx *types.Transaction, balance *big.Int, price uint64) error {
	units, err := execution.MeterDA(tx)
	if err != nil {
		return err
	}
	cost := execution.DAFee(units, price)
	cost.Add(cost, tx.Cost())
	if balance.Cmp(cost) < 0 {
		return core.ErrInsufficientFunds
	}
	balance.Sub(balance, cost)
	return nil
}

// Estimate accepts the sender and canonical envelope (the signature may be empty).
func (p *Pool) Estimate(ctx context.Context, from common.Address, raw []byte, now uint64) (protocol.Open, *execution.FeeEstimate, error) {
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return protocol.Open{}, nil, err
	}
	view := p.current()
	parent := view.ExecutionChain().CurrentHeader()
	source, err := p.installedSource(view, parent, true)
	if err != nil {
		return protocol.Open{}, nil, err
	}
	o, err := view.EstimateOpen(parent, source.publication.AnchorRoot, now)
	if err != nil {
		return protocol.Open{}, nil, err
	}
	beneficiary, err := view.SequencerBeneficiary(p.index, o.OpenTime)
	if err != nil {
		return protocol.Open{}, nil, err
	}
	header, err := execution.NormalHeader(view.ExecutionChain().Config(), parent, protocol.ConsensusHeight(o.Parent.H), o.Parent.BlockID, o.ExecutionTime, beneficiary, view.ExecutionParameters())
	if err != nil {
		return protocol.Open{}, nil, err
	}
	frozen := view.EstimateContext()
	frozen.Price = uint256.NewInt(view.NextDAPrice(source.publication))
	frozen.ParentProjection = source.projection
	estimate, err := view.ExecutionChain().EstimateFees(ctx, parent, header, frozen, from, tx)
	if err != nil {
		return protocol.Open{}, nil, err
	}
	return o, estimate, nil
}

// PooledTransaction returns the immutable geth transaction at the current common head.
func (p *Pool) PooledTransaction(hash common.Hash) *types.Transaction {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refresh(p.current())
	return p.pool.Get(hash)
}

// PooledTransactionAt checks that the pool and the installed lookup use the
// same common head. A caller with an older view can retry from the live head.
func (p *Pool) PooledTransactionAt(hash common.Hash, head protocol.Head) (*types.Transaction, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	view := p.current()
	if view.Head() != head {
		return nil, false
	}
	p.refresh(view)
	return p.pool.Get(hash), true
}

// Inventory pages pending and queued transactions in stable hash order.
func (p *Pool) Inventory(after common.Hash, limit int) []*types.Transaction {
	p.mu.Lock()
	p.refresh(p.current())
	pending, queued := p.pool.Content()
	p.mu.Unlock()
	var entries []*types.Transaction
	for _, group := range []map[common.Address][]*types.Transaction{pending, queued} {
		for _, txs := range group {
			for _, tx := range txs {
				h := tx.Hash()
				if bytes.Compare(h[:], after[:]) > 0 {
					entries = append(entries, tx)
				}
			}
		}
	}
	slices.SortFunc(entries, func(a, b *types.Transaction) int { return a.Hash().Cmp(b.Hash()) })
	return entries[:min(limit, len(entries))]
}

func (p *Pool) Stats() (int, int) { return p.pool.Stats() }

// MonitorCapacity samples the local pool independently of signing and validation.
func (p *Pool) MonitorCapacity(ctx context.Context) {
	const slotBytes = 32 << 10 // geth legacypool.txSlotSize
	const sampleInterval = 15 * time.Second
	tick := time.NewTicker(sampleInterval)
	defer tick.Stop()
	var previous protocol.ExecutionParameters
	saturated := false
	for {
		policy := p.current().ExecutionParameters()
		pending, queued := p.pool.Content()
		var executable, waiting, occupied, pendingSlots, largest uint64
		for _, list := range pending {
			largest = max(largest, uint64(len(list)))
			executable += uint64(len(list))
			for _, tx := range list {
				pendingSlots += (tx.Size() + slotBytes - 1) / slotBytes
			}
		}
		occupied = pendingSlots
		for _, list := range queued {
			waiting += uint64(len(list))
			for _, tx := range list {
				occupied += (tx.Size() + slotBytes - 1) / slotBytes
			}
		}
		full := occupied >= p.globalSlots+p.globalQueue || pendingSlots >= p.globalSlots
		// Project the observed slot cost per transaction, with one slot as the lower bound.
		insufficient := p.globalSlots < policy.MaxTransactions || (executable > 0 && float64(p.globalSlots)/float64(policy.MaxTransactions) < float64(pendingSlots)/float64(executable))
		concentrated := executable >= policy.MaxTransactions && largest > executable/2
		level := slog.LevelDebug
		if policy != previous {
			level = slog.LevelInfo
		}
		if insufficient || concentrated || (full && saturated) {
			level = slog.LevelWarn
		}
		telemetry.Log(ctx, level, "transaction pool capacity", "slots", occupied, "pending_slots", pendingSlots, "pending", executable, "queued", waiting, "max_transactions", policy.MaxTransactions, "global_slots", p.globalSlots, "global_queue", p.globalQueue, "insufficient", insufficient, "saturated", full && saturated, "concentrated", concentrated)
		previous, saturated = policy, full
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
