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
	index                    *uint64
	globalSlots, globalQueue uint64
	Telemetry                *telemetry.Node
	OnAdmission              func(common.Hash)
}

// View supplies execution and fee inputs from a single installed parent.
type View interface {
	Head() protocol.Head
	ExecutionParameters() protocol.ExecutionParameters
	ExecutionChain() execution.Chain
	OpenExecutionPublication(*types.Header) (*protocol.SourcePublication, []byte, error)
	ParentProjection(*types.Header, common.Hash, []byte) ([]byte, error)
	NextDAPrice(*protocol.SourcePublication) uint64
	EstimateBuild(*types.Header, common.Hash, uint64) (protocol.BuildContext, error)
	EstimateContext() execution.NormalContext
	EstimateProducer(*uint64, uint64) (string, common.Address, error)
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

func New[V View](current func() V, index *uint64) (*Pool, error) {
	return NewConfigured(current, index, Limits{})
}

type Limits struct{ AccountSlots, AccountQueue, GlobalSlots, GlobalQueue, PriceBump uint64 }

func NewConfigured[V View](current func() V, index *uint64, limits Limits) (*Pool, error) {
	if index != nil {
		index = new(*index)
	}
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
	p.parent = view.Head()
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
	p.parent, p.header = view.Head(), header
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

type daTerms struct {
	price         uint64
	envelopeUnits uint32
}

// Only source facts are cached. Select the meter and price again for
// each prediction or actual attempt on the installed parent.
func (p *Pool) daTerms(view View, candidate *types.Header) (daTerms, error) {
	source, err := p.installedSource(view, p.header, false)
	if err != nil {
		return daTerms{}, err
	}
	var at uint64
	if candidate == nil {
		o, err := view.EstimateBuild(p.header, source.publication.AnchorRoot, uint64(time.Now().Unix())) // #nosec G115 -- current Unix time
		if err != nil {
			return daTerms{}, err
		}
		at = o.ExecutionTime
	} else {
		if candidate.ParentHash != p.parent.ExecutionHash {
			return daTerms{}, errors.New("stale candidate execution context")
		}
		at = candidate.Time
	}
	frozen := view.EstimateContext()
	if _, err := frozen.ExecutionUpgrades(view.ExecutionChain().Config(), p.header, at); err != nil {
		return daTerms{}, err
	}
	return daTerms{view.NextDAPrice(source.publication), frozen.Schedule.RulesAt(at).DAEnvelopeUnits}, nil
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
	terms, err := p.daTerms(view, nil)
	if err != nil {
		return common.Hash{}, err
	}
	balance := db.GetBalance(from).ToBig()
	if err := db.Error(); err != nil {
		return common.Hash{}, err
	}
	if err := terms.reserveTxBudget(tx, balance); err != nil {
		return common.Hash{}, err
	}
	pending, queued := p.pool.ContentFrom(from)
	for _, list := range [][]*types.Transaction{pending, queued} {
		for _, other := range list {
			if other.Nonce() == tx.Nonce() {
				continue
			}
			if err := terms.reserveTxBudget(other, balance); err != nil {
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
// The caller owns the returned slice and each freshly encoded envelope.
// The pool retains neither and will not reuse them in a later selection.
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
	terms, err := p.daTerms(view, header)
	if err != nil {
		return nil, err
	}
	policy := view.ExecutionParameters()
	return p.pending(min(maxBytes, policy.MaxCandidateBytes), policy.MaxTransactions, db, header, terms)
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

func (p *Pool) pending(maxBytes, maxCount uint64, db *elstate.StateDB, h *types.Header, terms daTerms) ([][]byte, error) {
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
	fixed, err := protocol.SizeSSZ(&protocol.CandidateInput{})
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
		if err := terms.reserveTxBudget(tx, a.balance); err != nil {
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
	view, err := p.pendingView()
	if err != nil {
		return 0, nil, nil, err
	}
	ready, queued := p.pool.ContentFrom(addr)
	count, err := view.executablePrefix(addr, ready)
	if err != nil {
		return 0, nil, nil, err
	}
	return view.db.GetNonce(addr) + count, ready[:count], append(ready[count:], queued...), view.db.Error()
}

type pendingView struct {
	db       *elstate.StateDB
	baseFee  *big.Int
	terms    daTerms
	gasLimit uint64
	policy   protocol.ExecutionParameters
}

// The caller holds p.mu while using the refreshed pool and its parent state.
func (p *Pool) pendingView() (pendingView, error) {
	n := p.current()
	p.refresh(n)
	db, err := n.ExecutionChain().StateAt(p.header.Root, nil, 0)
	if err != nil {
		return pendingView{}, err
	}
	terms, err := p.daTerms(n, nil)
	if err != nil {
		return pendingView{}, err
	}
	policy := n.ExecutionParameters()
	next, err := policy.NextGasLimit(p.header.GasLimit)
	if err != nil {
		return pendingView{}, err
	}
	return pendingView{db, eip1559.CalcBaseFee(n.ExecutionChain().Config(), p.header), terms, min(next, params.MaxTxTotalGas), policy}, nil
}

// geth supplies a nonce-contiguous list. The first ineligible entry blocks its suffix.
func (v pendingView) executablePrefix(addr common.Address, ready types.Transactions) (uint64, error) {
	balance := v.db.GetBalance(addr).ToBig()
	for i, tx := range ready {
		if tx.Gas() > v.gasLimit || tx.GasFeeCapIntCmp(v.baseFee) < 0 {
			return uint64(i), v.db.Error()
		}
		err := v.terms.reserveTxBudget(tx, balance)
		if errors.Is(err, core.ErrInsufficientFunds) {
			return uint64(i), v.db.Error()
		}
		if err != nil {
			return 0, err
		}
	}
	return uint64(len(ready)), v.db.Error()
}

// reserveTxBudget consumes one nonce's execution, value and DA reservation.
func (terms daTerms) reserveTxBudget(tx *types.Transaction, balance *big.Int) error {
	units, err := execution.MeterDA(tx, terms.envelopeUnits)
	if err != nil {
		return err
	}
	cost := execution.DAFee(units, terms.price)
	cost.Add(cost, tx.Cost())
	if balance.Cmp(cost) < 0 {
		return core.ErrInsufficientFunds
	}
	balance.Sub(balance, cost)
	return nil
}

// Estimate simulates a signed or unsigned envelope on the caller's pinned view.
func (p *Pool) Estimate(ctx context.Context, view View, from common.Address, raw []byte, now uint64) (protocol.BuildContext, *execution.FeeEstimate, error) {
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return protocol.BuildContext{}, nil, err
	}
	parent := view.ExecutionChain().CurrentHeader()
	source, err := p.installedSource(view, parent, true)
	if err != nil {
		return protocol.BuildContext{}, nil, err
	}
	o, err := view.EstimateBuild(parent, source.publication.AnchorRoot, now)
	if err != nil {
		return protocol.BuildContext{}, nil, err
	}
	producer, beneficiary, err := view.EstimateProducer(p.index, o.OpenTime)
	if err != nil {
		return protocol.BuildContext{}, nil, err
	}
	header, err := execution.NormalHeader(view.ExecutionChain().Config(), parent, protocol.ConsensusHeight(o.Parent.H), o.Parent.BlockID, o.ExecutionTime, beneficiary, view.ExecutionParameters())
	if err != nil {
		return protocol.BuildContext{}, nil, err
	}
	frozen := view.EstimateContext()
	frozen.Price = uint256.NewInt(view.NextDAPrice(source.publication))
	frozen.ParentProjection = source.projection
	estimate, err := view.ExecutionChain().EstimateFees(ctx, parent, header, frozen, from, tx)
	if err != nil {
		return protocol.BuildContext{}, nil, err
	}
	estimate.ProductionSource, estimate.Coinbase = producer, beneficiary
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

// Capacity separates physical geth occupancy from the Metis executable prefixes.
type Capacity struct {
	Policy                               protocol.ExecutionParameters
	Slots, PendingSlots, ExecutableSlots uint64
	Pending, Queued, LargestAccount      uint64
}

func (p *Pool) Capacity() (Capacity, error) {
	const slotBytes = 32 << 10 // geth legacypool.txSlotSize
	p.mu.Lock()
	defer p.mu.Unlock()
	view, err := p.pendingView()
	if err != nil {
		return Capacity{}, err
	}
	c := Capacity{Policy: view.policy}
	pending, queued := p.pool.Content()
	for addr, list := range pending {
		count, err := view.executablePrefix(addr, list)
		if err != nil {
			return Capacity{}, err
		}
		c.Pending += count
		c.Queued += uint64(len(list)) - count
		c.LargestAccount = max(c.LargestAccount, count)
		for i, tx := range list {
			slots := (tx.Size() + slotBytes - 1) / slotBytes
			c.PendingSlots += slots
			if uint64(i) < count {
				c.ExecutableSlots += slots
			}
		}
	}
	c.Slots = c.PendingSlots
	for _, list := range queued {
		c.Queued += uint64(len(list))
		for _, tx := range list {
			c.Slots += (tx.Size() + slotBytes - 1) / slotBytes
		}
	}
	return c, nil
}

// MonitorCapacity samples the local pool independently of signing and validation.
func (p *Pool) MonitorCapacity(ctx context.Context) {
	const sampleInterval = 15 * time.Second
	tick := time.NewTicker(sampleInterval)
	defer tick.Stop()
	var previous protocol.ExecutionParameters
	saturated := false
	for {
		c, err := p.Capacity()
		if err != nil {
			telemetry.Log(ctx, slog.LevelWarn, "transaction pool capacity unavailable", "error", err)
			saturated = false
		} else {
			full := c.Slots >= p.globalSlots+p.globalQueue || c.PendingSlots >= p.globalSlots
			// Project the observed slot cost per executable transaction.
			limit := c.Policy.MaxTransactions
			insufficient := p.globalSlots < limit || (c.Pending > 0 && float64(p.globalSlots)/float64(limit) < float64(c.ExecutableSlots)/float64(c.Pending))
			concentrated := c.Pending >= limit && c.LargestAccount > c.Pending/2
			level := slog.LevelDebug
			if c.Policy != previous {
				level = slog.LevelInfo
			}
			if insufficient || concentrated || (full && saturated) {
				level = slog.LevelWarn
			}
			telemetry.Log(ctx, level, "transaction pool capacity", "slots", c.Slots, "pending_slots", c.PendingSlots, "executable_slots", c.ExecutableSlots, "pending", c.Pending, "queued", c.Queued, "max_transactions", limit, "global_slots", p.globalSlots, "global_queue", p.globalQueue, "insufficient", insufficient, "saturated", full && saturated, "concentrated", concentrated)
			previous, saturated = c.Policy, full
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
