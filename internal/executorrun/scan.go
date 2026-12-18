package executorrun

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txmanager"
)

var (
	errQueueProposal           = errors.New("queue proposal differs from indexed message")
	latestOriginSelector       = abimethod.Selector("latest()")
	authenticatedRootsSelector = abimethod.Selector("authenticatedRoots(bytes32)")
)

type originProof struct {
	OriginIdentity common.Hash
	Deployment     struct{ ProxyAccount, ImplementationSlot, ImplementationAccount [][]byte }
	Tree           struct{ Count, Root [][]byte }
}

type candidate struct {
	// Batch selection already updated this queue row at the pinned head.
	deferred bool
	item     scheduler.Due
	source   bridge.SourceDomain
	root     bridge.RootIdentity
}

type scanRound struct {
	*worker
	index        *indexer.Index
	queue        *scheduler.Queue
	manager      *txmanager.Manager
	view         txmanager.View
	nonce        uint64
	pending      txmanager.Record
	permission   scheduler.Permission
	streams      map[common.Hash]candidate
	receipts     map[uint64]receiptReport
	observing    bool
	batchRetried bool
	now, retry   time.Time
	number       uint64
	originID     common.Hash
	snapshot     indexer.EthereumSnapshot
	source       *ethclient.Client
	image        *genesis.Image
}

// Check the stream permission before pagination even when the account is idle.
func (w *worker) indexedPermission() (scheduler.Permission, error) {
	if w.permit == "" {
		return scheduler.Permission{}, nil
	}
	p, err := w.readPermit()
	if err == nil && (!p.Indexed || len(p.Tasks) != 0) {
		err = errors.New("indexed submission requires an explicit indexed-stream spending permission")
	}
	return p, err
}

func (w *worker) scan(ctx context.Context, m *txmanager.Manager, view txmanager.View, nonce uint64, reconcileErr, balanceErr error, now time.Time) (result error) {
	if blocked := errors.Join(reconcileErr, balanceErr); blocked != nil {
		defer func() { result = errors.Join(blocked, result) }()
	}
	cfg := w.cfg.Indexed
	if cfg.ScanLimit == 0 || w.cfg.MaxRetrySeconds < cfg.RetrySeconds || cfg.RetrySeconds == 0 || cfg.Directory == "" || cfg.Queue == "" {
		return errors.New("invalid index or scheduling bounds")
	}
	x, err := indexer.Open(cfg.Directory)
	if err != nil {
		return err
	}
	defer func() { _ = x.Close() }()
	q, err := scheduler.OpenQueue(cfg.Queue, w.cfg.Domain)
	if err != nil {
		return err
	}
	defer func() { _ = q.Close() }()

	round := scanRound{worker: w, index: x, queue: q, manager: m, view: view, nonce: nonce, receipts: make(map[uint64]receiptReport), now: now, retry: now.Add(time.Duration(cfg.RetrySeconds) * time.Second)}
	defer func() {
		if round.source != nil {
			round.source.Close()
		}
	}()
	if err := round.resolveOrigin(ctx); err != nil {
		return err
	}
	if !round.snapshot.Deployed {
		return nil
	}
	var permitErr error
	if reconcileErr == nil {
		record, err := m.Record(nonce)
		if err != nil && !errors.Is(err, pebble.ErrNotFound) {
			return err
		}
		round.pending = record
		if balanceErr == nil {
			round.permission, permitErr = w.indexedPermission()
		}
		if balanceErr != nil || permitErr != nil || w.permit == "" {
			w.recovery = txmanager.Wait
		} else if err := w.planRecovery(view, record, round.permission); err != nil {
			return err
		}
	}
	round.observing = reconcileErr != nil || w.recovery == txmanager.Wait
	jobs, err := round.due()
	if err != nil {
		return errors.Join(permitErr, err)
	}
	jobs, err = round.reconcileDue(ctx, jobs)
	if err != nil {
		return errors.Join(permitErr, err)
	}
	if round.observing {
		// A trusted pending nonce can be included before the next scan.
		// Restore all positions from the request, even beyond this page.
		if len(round.pending.Intent.Messages) > 0 {
			_, err = round.restoreBatch(ctx)
		}
		return errors.Join(permitErr, err)
	}
	return round.schedule(ctx, jobs)
}

func (round *scanRound) schedule(ctx context.Context, jobs []candidate) error {
	if sent, err := round.tryBatch(ctx, jobs); sent || (err != nil && !retryableIO(err)) {
		return err
	}
	return round.scheduleSingles(ctx, jobs, round.process)
}

func (round *scanRound) scheduleSingles(ctx context.Context, jobs []candidate, process func(context.Context, candidate) (bool, error)) error {
	for _, job := range jobs {
		if job.deferred {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		sent, err := process(ctx, job)
		if retryableIO(err) && !errors.Is(ctx.Err(), context.Canceled) {
			if e := round.retryIO(job); e != nil {
				return e
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		if err != nil {
			return err
		}
		if sent {
			break
		}
	}
	return ctx.Err()
}

func (round *scanRound) resolveOrigin(ctx context.Context) error {
	w, view, x, cfg := round.worker, round.view, round.index, round.cfg.Indexed
	head, current, err := w.head(ctx)
	if err != nil {
		return err
	}
	if current.Block.Hash() != view.Block.Hash() {
		return errors.New("execution head advanced before scan")
	}
	var origin metisrpc.AppliedOrigin
	if err = w.client.Client().CallContext(ctx, &origin, "metis_getAppliedOrigin", hexutil.Uint64(head.H)); err != nil {
		return err
	}
	if origin.Head != head || origin.EthereumNetworkIdentity != w.cfg.Source.SourceNetworkInstanceId {
		return errors.New("applied origin does not match pinned chain identities")
	}
	number := uint64(origin.BlockNumber)
	snapshot, err := x.EthereumAt(number)

	if !w.preview && cfg.Network != "" && errors.Is(err, pebble.ErrNotFound) {
		if err = round.openEthereum(ctx); err != nil {
			return err
		}
		_, err = x.SyncEthereum(ctx, round.image, l1source.Reference{ExecutionURL: cfg.EthereumRPC, BeaconURL: cfg.BeaconURL})
		if err != nil {
			return err
		}
		snapshot, err = x.EthereumAt(number)
	}

	if err != nil {
		return err
	}
	if snapshot.BlockHash != origin.BlockHash || snapshot.StateRoot != origin.StateRoot {
		return errors.New("indexed finalized source differs from applied L1Origin")
	}
	// Compute the retained projection key through the deployed protocol's identity method.
	raw, err := w.client.CallContractAtHash(ctx, ethereum.CallMsg{To: new(genesis.OriginAddress()), Data: latestOriginSelector[:]}, view.Block.Hash())
	if err != nil {
		return err
	}
	id, err := w.readWord(ctx, genesis.OriginAddress(), originIdentitySelector, raw, view.Block.Hash())
	if err != nil {
		return err
	}
	round.snapshot, round.number, round.originID = snapshot, number, id
	return nil
}

func (round *scanRound) openEthereum(ctx context.Context) error {
	if round.image != nil {
		return nil
	}
	cfg := round.cfg.Indexed
	image, err := genesis.BuildApproved(cfg.Network, cfg.Contracts)
	if err != nil {
		return err
	}
	client, err := ethclient.DialContext(ctx, cfg.EthereumRPC)
	if err != nil {
		return err
	}
	round.image, round.source = image, client
	return nil
}

func (round *scanRound) due() ([]candidate, error) {
	w, cfg, q, now := round.worker, round.cfg.Indexed, round.queue, round.now
	// Recovery owns the whole pending batch independently of this page.
	// Even an active replay can stall on a narrower permit or retry deadline.
	pageReceipts := round.observing || len(round.pending.Intent.Messages) > 1
	if !pageReceipts {
		w.observeAfter = nil
	}
	if w.observeAfter == nil {
		w.observeThrough = now
	}
	sources := w.sources()
	var all []candidate
	round.streams = make(map[common.Hash]candidate)
	seen := map[common.Hash]bool{}
	for _, sourceDomain := range sources {
		domain, err := sourceDomain.Hash()
		if err != nil {
			return nil, err
		}
		if seen[domain] || sourceDomain.Direction != bridge.EthereumToMetis || sourceDomain.SourceNetworkInstanceId != w.cfg.Source.SourceNetworkInstanceId || sourceDomain.TargetNetworkInstanceId != w.cfg.Source.TargetNetworkInstanceId || sourceDomain.SourceChainId.Cmp(w.cfg.Source.SourceChainId) != 0 || sourceDomain.TargetChainId.Cmp(w.cfg.Domain.ChainID) != 0 {
			return nil, errors.New("invalid or duplicated Ethereum scheduler stream")
		}
		seen[domain] = true
		root, err := round.domainRoot(domain)
		if errors.Is(err, pebble.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		round.streams[domain] = candidate{source: sourceDomain, root: root}
		if err = q.Discover(domain, root.RootGlobalCount, cfg.ScanLimit, now); err != nil {
			return nil, err
		}
		rows, err := q.ReadyAfter(domain, w.observeThrough, cfg.ScanLimit, w.observeAfter)
		if err != nil {
			return nil, err
		}
		for _, item := range rows {
			all = append(all, candidate{item: item, source: sourceDomain, root: root})
		}
	}
	slices.SortStableFunc(all, func(a, b candidate) int {
		if order := cmp.Compare(a.item.At, b.item.At); order != 0 {
			return order
		}
		if order := cmp.Compare(a.item.Nonce, b.item.Nonce); order != 0 {
			return order
		}
		return a.root.SourceDomain.Cmp(b.root.SourceDomain)
	})
	jobs := all[:min(uint64(len(all)), cfg.ScanLimit)]
	w.observeAfter = nil
	if pageReceipts && uint64(len(jobs)) == cfg.ScanLimit {
		last := jobs[len(jobs)-1]
		w.observeAfter = &scheduler.Reservation{Domain: last.root.SourceDomain, Due: last.item}
	}
	return jobs, nil
}

func (round *scanRound) domainRoot(domain common.Hash) (bridge.RootIdentity, error) {
	if round.snapshot.Root.SourceDomain == domain {
		return round.snapshot.Root, nil
	}
	r, _, err := round.index.DomainAt(domain, round.number)
	return r, err
}

// A nil record means the proposal was never owned by a journal request.
func (round *scanRound) binding(item scheduler.Due, id common.Hash) (*txmanager.Record, error) {
	m := round.manager
	r, err := m.Record(*item.TransactionNonce)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return nil, err
	}
	// Prepared can take the nonce after an interrupted Indexed reservation.
	// Only detach a different local intent if the saved proposal still
	// identifies this exact source message.
	proposed := item.ProposedMessage != (common.Hash{})
	if proposed && item.ProposedMessage != id {
		return nil, errQueueProposal
	}
	member := slices.Contains(r.Intent.Messages, id)
	if len(r.Versions) == 0 || proposed && !member {
		if err != nil && *item.TransactionNonce != round.nonce {
			return nil, txmanager.ErrUnknownNonce
		}
		if frozen, e := m.Frozen(); e != nil {
			return nil, e
		} else if frozen != nil {
			return nil, txmanager.ErrUnknownNonce
		}
		return nil, nil
	}
	if !member {
		return nil, errors.New("queue member differs from nonce journal")
	}
	return &r, nil
}

func (round *scanRound) messageSettlement(ctx context.Context, nonce uint64, r txmanager.Record, env bridge.Envelope, id common.Hash) (*scheduler.Settlement, error) {
	w, m := round.worker, round.manager
	var err error
	result, ok := round.receipts[nonce]
	if !ok {
		result, err = w.queueReceipt(ctx, m, nonce, r)
		if err != nil {
			return nil, err
		}
		round.receipts[nonce] = result
	}
	earned := new(big.Int)
	if amount := result.MessageEarned[id]; amount != nil {
		earned = amount
	}
	if earned.Sign() != 0 && earned.Cmp(env.SourceFee.AmountWei) != 0 {
		return nil, errors.New("fee ledger accrual differs from authenticated source fee")
	}
	outcome, err := scheduler.MessageOutcome(env.MessageType, result.Outcomes[id])
	if err != nil {
		return nil, err
	}
	return &scheduler.Settlement{Message: id, Transaction: r.Included.Hash, Block: r.Included.Block, Outcome: outcome, ExecutionFeeWei: r.Included.ExecutionFee.String(), DAFeeWei: result.NetworkReceipt.DAFee.ToInt().String(), EarnedWei: earned.String()}, nil
}

func (round *scanRound) reconcileMessage(ctx context.Context, item *scheduler.Due, domain common.Hash, env bridge.Envelope, commit bridge.Commitments) (bool, error) {
	w, q, retry := round.worker, round.queue, round.retry
	if item.TransactionNonce == nil {
		return false, nil
	}
	r, err := round.binding(*item, commit.MessageID)
	if err != nil {
		return false, err
	}
	if r == nil {
		released, err := q.ReleaseUnsigned(domain, *item)
		if err != nil {
			return false, err
		}
		if !released {
			return true, nil
		}
		item.TransactionNonce = nil
		item.ProposedMessage = common.Hash{}
		return false, nil
	}
	if r.Included == nil {
		return false, nil
	}
	settled, err := round.messageSettlement(ctx, *item.TransactionNonce, *r, env, commit.MessageID)
	if err != nil {
		return false, err
	}
	var again *time.Time
	if settled.Outcome == scheduler.Unconsumed {
		again = &retry
	}
	if err = q.Update(domain, *item, again, nil, settled); err != nil {
		return false, err
	}
	_, _ = fmt.Fprintf(w.out, "source nonce=%d outcome=%d earned=%s executionFee=%s daFee=%s\n", item.Nonce, settled.Outcome, settled.EarnedWei, settled.ExecutionFeeWei, settled.DAFeeWei)
	return true, nil
}

type segmentOpening struct {
	root  bridge.RootIdentity
	proof originProof
	aux   []common.Hash
}

func (round *scanRound) rootAuthority(ctx context.Context, root bridge.RootIdentity) (originProof, error) {
	w, x, number, id, view, snapshot := round.worker, round.index, round.number, round.originID, round.view, round.snapshot
	domain, epoch := root.SourceDomain, root.Epoch
	rootID, err := root.ID()
	if err != nil {
		return originProof{}, err
	}
	cacheCall := append(authenticatedRootsSelector[:], rootID[:]...)
	cached, err := w.client.CallContractAtHash(ctx, ethereum.CallMsg{To: &w.cfg.Dispatcher, Data: cacheCall}, view.Block.Hash())
	if err != nil {
		return originProof{}, err
	}
	if len(cached) != 2*common.HashLength {
		return originProof{}, errors.New("invalid root cache response")
	}
	var proof originProof
	if common.Hash(cached[:32]) == (common.Hash{}) {
		opening, err := x.EthereumOpening(number, domain, epoch)
		if err != nil && (epoch != snapshot.Root.Epoch || snapshot.Root.SourceDomain != domain) && w.cfg.Indexed.Network != "" {
			if err = round.openEthereum(ctx); err != nil {
				return originProof{}, err
			}
			_, opening, err = x.HistoricalEthereumOpening(ctx, round.source, round.image, number, domain, epoch)
		}
		if err != nil {
			if retryableIO(err) {
				return originProof{}, err
			}
			return originProof{}, fmt.Errorf("%w: historical root evidence: %w", errWaiting, err)
		}
		proof.OriginIdentity = id
		proof.Deployment.ProxyAccount = opening.ProxyAccount
		proof.Deployment.ImplementationSlot = opening.ImplementationSlot
		proof.Deployment.ImplementationAccount = opening.ImplementationAccount
		proof.Tree.Count = opening.CountProof
		proof.Tree.Root = opening.RootProof
	}

	return proof, nil
}

func (round *scanRound) openSegment(ctx context.Context, job candidate, leaves []common.Hash) (segmentOpening, error) {
	x, number := round.index, round.number
	item, domain := job.item, job.root.SourceDomain
	epoch := item.Nonce / job.root.EpochCapacity
	root, _, err := x.EpochAt(domain, epoch, number)
	if err != nil {
		return segmentOpening{}, err
	}
	proof, err := round.rootAuthority(ctx, root)
	if err != nil {
		return segmentOpening{}, err
	}
	siblings, err := imt.ProofFromTiles(root.Root, common.Hash{}, root.EpochCount, item.Nonce-root.EpochStartNonce, leaves, func(t imt.Tile) ([]byte, error) {
		return x.Tile(domain, epoch, root.EpochCount, t.Level, t.Index)
	})
	if err != nil {
		return segmentOpening{}, err
	}
	return segmentOpening{root, proof, siblings}, nil
}

func (round *scanRound) calldata(ctx context.Context, job candidate, raws [][]byte, leaves []common.Hash) ([]byte, error) {
	o, err := round.openSegment(ctx, job, leaves)
	if err != nil {
		return nil, err
	}
	w := round.worker
	method := w.method
	var rawArg any = raws[0]
	if len(raws) > 1 {
		method = w.rangeMethod
		rawArg = raws
	}
	args, err := method.Inputs.Pack(o.root, o.proof, rawArg, o.aux)
	if err != nil {
		return nil, err
	}
	data := append(method.ID[:4:4], args...)
	return data, nil
}

func (round *scanRound) process(ctx context.Context, job candidate) (bool, error) {
	w, x, view, q, retry := round.worker, round.index, round.view, round.queue, round.retry
	item, domain := job.item, job.root.SourceDomain
	raw, err := x.Envelope(domain, item.Nonce)
	if err != nil {
		return false, err
	}
	env, commit, err := bridge.DecodeAppended(job.source, raw)
	if err != nil {
		return false, err
	}
	if env.SourceNonce != item.Nonce {
		return false, errors.New("indexed source nonce mismatch")
	}

	outcome, err := w.readWord(ctx, w.cfg.Dispatcher, outcomesSelector, commit.MessageID[:], view.Block.Hash())
	if err != nil {
		return false, err
	}
	state, err := scheduler.MessageOutcome(env.MessageType, outcome.Big())
	if err != nil {
		return false, err
	}
	if state != scheduler.Unconsumed && item.TransactionNonce == nil {
		if err = q.Update(domain, item, nil, nil, nil); err != nil {
			return false, err
		}
		return false, nil
	}
	p := round.permission
	if ready, err := round.singleTargetReady(ctx, &job, env, raw, commit.Leaf); !ready || err != nil {
		return false, err
	}

	calldata := func() ([]byte, error) {
		return round.calldata(ctx, job, [][]byte{raw}, []common.Hash{commit.Leaf})
	}
	tx, err := round.executionTx(ctx, round.manager, round.view, round.nonce, p, calldata, []common.Hash{commit.MessageID}, round.recovery == txmanager.Replace)
	if errors.Is(err, errWaiting) && !retryableIO(err) {
		_, _ = fmt.Fprintf(w.diagnostics, "source nonce=%d: %v\n", item.Nonce, err)
		return false, q.Update(domain, item, &retry, item.TransactionNonce, nil)
	}
	if errors.Is(err, txmanager.ErrBusy) {
		return false, q.Update(domain, item, &retry, item.TransactionNonce, nil)
	}
	if errors.Is(err, txmanager.ErrFeeCap) {
		// Preserve the nonce binding and let later receipts reach the next page.
		return false, errors.Join(err, q.Update(domain, item, &retry, item.TransactionNonce, nil))
	}
	if err != nil {
		return false, err
	}
	return round.submitMessage(ctx, item, job.source, domain, env, commit, p, tx)
}

// singleTargetReady applies the local wait policy before preparing a transaction.
func (round *scanRound) singleTargetReady(ctx context.Context, job *candidate, env bridge.Envelope, raw []byte, leaf common.Hash) (bool, error) {
	item := job.item
	if env.MessageType != bridge.GenericCallKind || !round.waitForTarget(item) {
		return true, nil
	}
	msg, _, err := scheduler.DecodeMessage(job.source, raw, env.SourceFee.ServiceGasUnits)
	if err != nil {
		return false, err
	}
	err = round.indexedMessageReady(ctx, job, msg, leaf)
	if job.deferred {
		return false, nil
	}
	if errors.Is(err, errWaiting) && !retryableIO(err) {
		return false, round.queue.Update(job.root.SourceDomain, item, &round.retry, item.TransactionNonce, nil)
	}
	return err == nil, err
}

func (round *scanRound) waitForTarget(item scheduler.Due) bool {
	return item.TransactionNonce == nil && round.cfg.Indexed.NoCodeWaitSeconds != nil
}

// indexedMessageReady applies the same pinned readiness and proof checks before either submission path.
func (round *scanRound) indexedMessageReady(ctx context.Context, job *candidate, msg scheduler.Message, leaf common.Hash) error {
	readyErr := round.messageReady(ctx, round.view, msg)
	if !errors.Is(readyErr, errNoExecutableTarget) || !round.waitForTarget(job.item) {
		return readyErr
	}
	if err := round.deployment(ctx, round.view.Block.Hash()); err != nil {
		return err
	}
	if _, err := round.openSegment(ctx, *job, []common.Hash{leaf}); err != nil {
		return err
	}
	if err := round.deferNoCode(job.root.SourceDomain, job.item, msg.ID); err != nil {
		return err
	}
	job.deferred = true
	return readyErr
}

// deferNoCode acts only on a proved, unreserved message whose target was checked at round.view.
func (round *scanRound) deferNoCode(domain common.Hash, item scheduler.Due, id common.Hash) error {
	stop, err := round.queue.ObserveNoCode(domain, item, id, round.view.Block.Hash(), round.view.Block.Time, *round.cfg.Indexed.NoCodeWaitSeconds, round.retry)
	if err == nil && stop != nil && round.diagnostics != nil {
		_, _ = fmt.Fprintf(round.diagnostics, "source domain=%s nonce=%d message=%s local-stop=%s first-observed=%d block=%s time=%d\n", domain, item.Nonce, id, stop.Reason, stop.FirstObserved, stop.Block, stop.BlockTime)
	}
	return err
}

func (round *scanRound) submitMessage(ctx context.Context, item scheduler.Due, source bridge.SourceDomain, domain common.Hash, env bridge.Envelope, commit bridge.Commitments, p scheduler.Permission, tx *types.Transaction) (bool, error) {
	w, view, q, retry, nonce := round.worker, round.view, round.queue, round.retry, round.nonce
	msg, err := scheduler.Decode(w.method, source, w.cfg.Dispatcher, scheduler.Prepared{To: w.cfg.Dispatcher, Data: tx.Data()}, env.SourceFee.ServiceGasUnits)
	if err != nil || msg.ID != commit.MessageID {
		return false, errors.New("constructed transaction does not execute the indexed message")
	}
	w.indexedMessages, w.indexedData = []scheduler.Message{msg}, tx.Data()
	intent := txmanager.Intent{Purpose: purpose, Profile: w.cfg.ProtocolProfile, Authorization: p.Authorization, Messages: []common.Hash{msg.ID}}
	if tx, err = w.authorizeExecution(ctx, view, p, intent, tx); err != nil {
		if !errors.Is(err, errWaiting) || retryableIO(err) {
			return false, err
		}
		if err = q.Update(domain, item, &retry, item.TransactionNonce, nil); err != nil {
			return false, err
		}
		return false, nil
	}
	marks := []scheduler.Reservation{{Domain: domain, Due: item}}
	hash, err := round.submitReserved(ctx, marks, intent, tx)
	if err != nil && !errors.Is(err, errWaiting) {
		return false, err
	}
	if hash != (common.Hash{}) {
		_, _ = fmt.Fprintf(w.out, "source nonce=%d transaction nonce=%d tx=%s\n", item.Nonce, nonce, hash)
	}
	if err != nil {
		return false, fmt.Errorf("reserved execution awaits a fresh check: %w", err)
	}
	return hash != (common.Hash{}), nil
}

func (round *scanRound) reconcileDue(ctx context.Context, jobs []candidate) ([]candidate, error) {
	var blocked error
	pending := jobs[:0]
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A journal batch is handled as a unit. Retrying an unsigned
		// batch also invalidates its remaining rows in this snapshot.
		if n := job.item.TransactionNonce; n != nil && *n == round.nonce && (round.batchRetried || len(round.pending.Intent.Messages) > 1) {
			continue
		}
		// Observation restores the entire request after this page, including
		// unbound single messages. Active singles need their binding here.
		if job.item.TransactionNonce != nil || !round.observing && len(round.pending.Intent.Messages) == 1 {
			done, err := round.reconcileReserved(ctx, &job)
			// Keep a frozen proposal in place without starving later receipts.
			// A mismatched proposal or journal identity still stops the scan.
			if round.observing && errors.Is(err, txmanager.ErrUnknownNonce) {
				blocked = err
				continue
			}
			if retryableIO(err) && !errors.Is(ctx.Err(), context.Canceled) {
				if e := round.retryIO(job); e != nil {
					return nil, e
				}
				continue
			}
			if err != nil {
				return nil, err
			}
			if done {
				continue
			}
		}
		pending = append(pending, job)
	}
	return pending, errors.Join(blocked, ctx.Err())
}

func (round *scanRound) reconcileReserved(ctx context.Context, job *candidate) (bool, error) {
	domain := job.root.SourceDomain
	raw, err := round.index.Envelope(domain, job.item.Nonce)
	if err != nil {
		return false, err
	}
	env, commit, err := bridge.DecodeAppended(job.source, raw)
	if err != nil {
		return false, err
	}
	// A prepared submission can predate indexed scheduling. Restore the receipt
	// association before this row can be assessed as an unsigned message.
	if job.item.TransactionNonce == nil && slices.Contains(round.pending.Intent.Messages, commit.MessageID) {
		return true, round.queue.Update(domain, job.item, &round.now, &round.nonce, nil)
	}
	return round.reconcileMessage(ctx, &job.item, domain, env, commit)
}
