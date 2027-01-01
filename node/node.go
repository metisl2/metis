package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	gethconsensus "github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/filtermaps"
	"github.com/ethereum/go-ethereum/core/rawdb"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

// installedState binds a CommonHead to its immutable native state. The working
// node replaces the native handle at each transition.
type installedState struct {
	head   protocol.Head
	native *state.BidState
	// One verified predecessor, without retaining a chain of prior views.
	parentHead   protocol.Head
	parentLedger *state.BidState
}

type installedBackend struct {
	authentication *historyCache
	offline        bool
	metrics        *telemetry.Node
	coordinator    *Coordinator
	collection     *l1source.Archive
	image          *genesis.Image
	config         *params.ChainConfig
	cl             *pebble.Database
	el             ethdb.Database
	trie           *triedb.Database
	stateDB        ethdb.Database
	code           *elstate.CodeDB
	db             elstate.Database
	base           *installedBase
	historyBase    *installedBase
	stateDir       string
	outboxDomain   common.Hash
	settlement     settlementBackend
	recovery       recoveredPrefix // Set only on open or in a private offline generation.
}

// History binds one published state to the node's history backend.
type History struct {
	readContext context.Context
	da          daProjection
	installedState
	*installedBackend
	logIndex         *filtermaps.FilterMaps
	publishedSource  sourceState
	lastAdvance      time.Time
	settlementSample *SettlementSample
	halted           bool
}

// The live node reuses the same readers against its private working state.
type installedView = History

type nodeRuntime struct {
	retiredPrefix       retiredPrefix // Coordinator-owned, reset on every open.
	historyWrites       func() historyWrites
	matchedAt           historyWrites // protected by the coordinator
	metrics             *telemetry.Node
	keyReveals          map[protocol.KeyRevealCommitment]QueuedKeyReveal // protected by coordinator
	keyRevealCounts     map[uint64]int
	preferredKeyReveals map[uint64]protocol.KeyRevealCommitment
	keyRevealsPrunedAt  uint64
	coordinator         *Coordinator
	published           atomic.Pointer[History]
	logIndex            atomic.Pointer[filtermaps.FilterMaps]
	logDisabled         atomic.Bool
}

// replayCursor advances with the parent. Source observations are local to a
// branch, including during a trial that never reaches the installation log.
type replayCursor struct {
	source                        sourceState
	frozen                        execution.NormalContext
	finalityRange, signatureRange retainedRange
	replaySource                  *replaySource
	verified                      map[common.Hash]l1source.Anchor
}

// workingState can execute and read history, but cannot commit, retain keys,
// compact history or prepare a state rotation. The archive check can still
// retain evidence of an authenticated conflict.
type workingState struct {
	ctx                     context.Context
	history                 *History
	checkObservation        func(l1source.Anchor, l1source.Anchor, *l1source.History, error) error
	verifyInstalledFinality func(*finalizedRangeEvidence) (bool, error)
	historyBase             *installedBase
	restoring               *recoveredPrefix
	tentative               sourceTrail
	*installedState
	*replayCursor
	image      *genesis.Image
	config     *params.ChainConfig
	cl         storage.SourceReader
	el         ethdb.Reader
	candidates execution.CandidateSource
	publicKey  func(protocol.KeyRecord) ([]byte, error)
	halted     bool
	l1Archive  interface {
		Witness(common.Hash, common.Hash) ([]byte, bool, error)
		CheckReplayWitness(common.Hash, common.Hash, *l1source.History) error
		Conflict() (*l1source.History, error)
	}
}

func (n *History) working(state *installedState, cursor *replayCursor) *workingState {
	return &workingState{ctx: n.context(), history: n,
		verifyInstalledFinality: n.verifyInstalledFinality, historyBase: n.historyBase, installedState: state, replayCursor: cursor, image: n.image, config: n.config,
		cl: n.cl, el: n.el, candidates: execution.CollectFrom(n.db, n.code), publicKey: n.PublicKey, halted: n.halted,
	}
}

// Only the installer pairs a mutable cursor with the writable databases.
type installer struct {
	installedView
	replayCursor
	l1Archive *l1source.Archive
	afterSync func(string)
}

func (n *installer) working() *workingState {
	w := n.installedView.working(&n.installedState, &n.replayCursor)
	w.checkObservation = n.checkReplayObservation
	if n.l1Archive != nil {
		w.l1Archive = n.l1Archive
	}
	return w
}

func (c *replayCursor) branchCursor() replayCursor {
	return replayCursor{source: c.source, frozen: c.frozen, verified: maps.Clone(c.verified)}
}

func (n *installer) fork() *workingState {
	state := n.installedState
	w := n.working()
	w.installedState = &state
	cursor := n.branchCursor()
	w.replayCursor = &cursor
	return w
}

// Node alone publishes the committed state and coordinates live duties.
type Node struct {
	installer
	opening          finalitySource
	runtime          *nodeRuntime
	l1AnchorMaturity time.Duration
	observed         *protocol.SignedHeader
	// OnExecutionHead receives the newly visible interval (previous, current]
	// under the coordinator, once per atomic execution advance.
	OnExecutionHead func(previous, current uint64)
}

// Coordinator is owned by the online runtime. Settlement, log indexing and
// block installation use the same critical section for a live chain.
type Coordinator struct {
	sync.Mutex
	// VerifyFinality is fixed before use. A nil verifier uses native L1
	// authentication and the release's historical program approvals.
	VerifyFinality FinalityVerifier
}

// History loads the latest published view without taking the coordinator.
func (n *Node) History() *History {
	view := *n.runtime.published.Load()
	if !n.runtime.logDisabled.Load() {
		view.logIndex = n.runtime.logIndex.Load()
	}
	return &view
}

// LastAdvance is the local time of the last published height increase in this process.
func (h *History) LastAdvance() time.Time { return h.lastAdvance }

// Record the advance at commit, including WAL recovery before the first
// in-process view. Reopening a published head and rotating stores do neither.
func (n *Node) publishAdvance() error {
	n.lastAdvance = time.Now()
	return n.publishInstalledView()
}

func (n *Node) publishInstalledView() error {
	var haltErr error
	if n.runtime != nil {
		// Archive readers can run on the coordinator's embedded History
		// or the immutable copy. Both need the same published L1 parent.
		n.publishedSource = n.source
		view := History{installedState: n.installedState, installedBackend: n.installedBackend, publishedSource: n.publishedSource, halted: n.halted}
		view.lastAdvance = n.lastAdvance
		previous := n.runtime.published.Load()
		if previous != nil {
			view.settlementSample = previous.settlementSample
			// Installation is already durable. An unavailable projection leaves
			// the observation pending for readers and the next install. Only
			// a verified conflict stops the writer at the committed height.
			if err := n.refreshSettlement(&view, previous.da); errors.Is(err, consensus.ErrSafetyHalt) {
				view.halted, haltErr = true, err
			}
		}
		n.runtime.published.Store(&view)
		if n.runtime.metrics != nil && (previous == nil || previous.head != view.head) {
			var jailUntil []uint64
			for _, index := range view.native.Registered {
				member := view.native.Members[index]
				if member.Recoverable(view.native.MinBond) {
					jailUntil = append(jailUntil, member.JailUntil)
				}
			}
			n.runtime.metrics.ObserveRoster(view.head, len(view.native.Registered), jailUntil)
		}
		if n.OnExecutionHead != nil && previous != nil && view.head.E > previous.head.E {
			n.OnExecutionHead(previous.head.E, view.head.E)
		}
		if index := n.runtime.logIndex.Load(); index != nil && !n.runtime.logDisabled.Load() &&
			(previous == nil || previous.head.ExecutionHash != view.head.ExecutionHash) {
			published := view.readView()
			if target := published.LogIndexView(); target != nil {
				index.SetTarget(target, published.LogIndexCutoff(), 0)
			}
		}
	}
	return haltErr
}

func (n *History) ExecutionHeight() uint64 { return n.head.E }

func (n *History) ExecutionChain() execution.Chain {
	return execution.NewChain(n, storage.NewExecution(n.el, n.cl), n.openExecutionStateContext, n.image.Execution.Number, n.image.Schedule)
}

func (n *History) openExecutionState(root common.Hash) (*elstate.StateDB, error) {
	return n.openExecutionStateContext(context.Background(), root)
}

func (n *History) openExecutionStateContext(ctx context.Context, root common.Hash) (*elstate.StateDB, error) {
	return execution.OpenState(ctx, root, n.db, n.code)
}

// Halted reports a durable authenticated history conflict.
func (n *History) Halted() bool { return n.halted }

func (n *installedState) Head() protocol.Head { return n.head }

// executionHeaders bounds lookups to the parent used for this round.
type executionHeaders struct {
	head    protocol.Head
	config  *params.ChainConfig
	el      ethdb.Reader
	genesis uint64
}

func (n *History) headers() executionHeaders {
	return executionHeaders{n.head, n.config, n.el, n.image.Execution.Number}
}
func (n *History) Config() *params.ChainConfig  { return n.config }
func (n *History) Engine() gethconsensus.Engine { return nil }
func (n *History) CurrentHeader() *types.Header { return n.headers().CurrentHeader() }
func (n *History) GetHeader(hash common.Hash, e uint64) *types.Header {
	return n.headers().GetHeader(hash, e)
}
func (n *History) GetHeaderByNumber(e uint64) *types.Header { return n.headers().GetHeaderByNumber(e) }
func (n *History) GetHeaderByHash(hash common.Hash) *types.Header {
	return n.headers().GetHeaderByHash(hash)
}

func (n executionHeaders) Config() *params.ChainConfig  { return n.config }
func (n executionHeaders) Engine() gethconsensus.Engine { return nil } // The authenticated candidate supplies the author.
func (n executionHeaders) CurrentHeader() *types.Header {
	return n.GetHeader(n.head.ExecutionHash, n.head.E)
}
func (n executionHeaders) GetHeader(hash common.Hash, e uint64) *types.Header {
	if e < n.genesis || e > n.head.E {
		return nil
	}
	return storage.ReadExecutionHeader(n.el, hash, e)
}
func (n executionHeaders) GetHeaderByNumber(e uint64) *types.Header {
	if e < n.genesis || e > n.head.E {
		return nil
	}
	return n.GetHeader(rawdb.ReadCanonicalHash(n.el, e), e)
}
func (n executionHeaders) GetHeaderByHash(hash common.Hash) *types.Header {
	e, ok := rawdb.ReadHeaderNumber(n.el, hash)
	if !ok {
		return nil
	}
	return n.GetHeader(hash, e)
}
func (n *Node) Close() error {
	if n.runtime != nil {
		if index := n.runtime.logIndex.Swap(nil); index != nil {
			index.Stop()
		}
	}
	return errors.Join(storage.ClosePathState(n.stateDB, n.trie), n.el.Close(), n.cl.Close())
}

// OpenNode opens an installed Genesis, then rebuilds the native working tree up to the durable common head.
func OpenNode(dir string, image *genesis.Image) (*Node, error) {
	return OpenNodeContext(context.Background(), dir, image)
}

// OpenNodeContext includes startup WAL replay in the caller's cancellation and telemetry scope.
func OpenNodeContext(ctx context.Context, dir string, image *genesis.Image) (*Node, error) {
	return new(Coordinator).Open(ctx, dir, image)
}

// Open binds this node to the runtime coordinator before WAL recovery.
func (c *Coordinator) Open(ctx context.Context, dir string, image *genesis.Image) (*Node, error) {
	return c.openNode(ctx, dir, image, false)
}

func openInstalledCL(dir string, readOnly bool) (*pebble.Database, error) {
	cl, err := pebble.New(filepath.Join(dir, "genesis", "cl"), 16, 16, "", readOnly)
	if err != nil {
		return nil, err
	}
	// Offline maintenance can open the installed node without an observer
	// lock. The installed CL lock excludes a concurrent replay handoff.
	// Only the replay owner may transfer or discard the staged generation.
	if _, halted, err := storage.InspectReplay(dir); err != nil || halted {
		if halted {
			err = consensus.ErrSafetyHalt
		}
		return nil, errors.Join(err, cl.Close())
	}
	return cl, nil
}

func (c *Coordinator) openNode(ctx context.Context, dir string, image *genesis.Image, readOnlyExecution bool) (*Node, error) {
	if err := image.VerifyBase(dir); err != nil {
		return nil, err
	}
	cl, err := openInstalledCL(dir, false)
	if err != nil {
		return nil, err
	}
	ekv, err := pebble.New(filepath.Join(dir, "genesis", "el"), 16, 16, "", readOnlyExecution)
	if err != nil {
		_ = cl.Close()
		return nil, err
	}
	el := rawdb.NewDatabase(ekv)
	generation, err := readStateGeneration(cl)
	if err != nil {
		return nil, errors.Join(err, el.Close(), cl.Close())
	}
	stateDir := filepath.Join(dir, "genesis", generation.Directory)
	if _, err := os.Stat(filepath.Join(stateDir, "kv")); err != nil { // #nosec G703 -- operator-selected data directory and validated generation basename.
		return nil, errors.Join(fmt.Errorf("path state directory unavailable, initialize a new directory from authenticated history: %w", err), el.Close(), cl.Close())
	}
	stateDB, trieDB, err := storage.OpenPathState(stateDir, false)
	if err != nil {
		return nil, errors.Join(err, el.Close(), cl.Close())
	}
	n, err := c.loadNodeState(ctx, image, cl, el, stateDB, trieDB, stateDir)
	if err == nil {
		n.runtime.historyWrites = func() historyWrites {
			return historyWrites{cl.Metrics().WAL.BytesIn, ekv.Metrics().WAL.BytesIn}
		}
		n.discardInactiveStateDirectories()
	}
	return n, err
}

func (c *Coordinator) loadNodeState(ctx context.Context, image *genesis.Image, cl *pebble.Database, el ethdb.Database, stateDB ethdb.Database, trieDB *triedb.Database, stateDir string) (*Node, error) {
	frozen := image.FrozenExecution()
	backend := &installedBackend{
		authentication: newHistoryCache(func() uint64 { return cl.Metrics().WAL.BytesIn }), metrics: telemetry.From(ctx),
		coordinator: c,
		collection:  l1source.NewArchive(cl, image.SourceAuthority()),
		cl:          cl, el: el, stateDB: stateDB, trie: trieDB, stateDir: stateDir, image: image, config: image.RuntimeChainConfig(), outboxDomain: frozen.OutboxDomain,
	}
	n := &Node{
		installedBackend: backend,
		runtime:          &nodeRuntime{coordinator: c, metrics: telemetry.From(ctx)}, frozen: frozen, verified: make(map[common.Hash]l1source.Anchor),
	}
	n.settlement = settlementBackend{
		current: new(atomic.Pointer[settlementObservation]), onConflict: n.persistSettlementConflict,
		check: new(atomic.Pointer[SettlementCheck]),
	}
	n.source = sourceState{image.Anchor(), n.image.GenesisAnchorRoot(), n.image.GenesisAnchorRoot()}
	native, err := image.BidState()
	if err != nil {
		return nil, errors.Join(err, n.Close())
	}
	n.native = &native
	n.code = elstate.NewCodeDB(n.el)
	n.db = elstate.NewDatabase(n.trie, n.code)
	if n.halted, err = storage.HasConflictEvidence(n.cl); err != nil {
		return nil, errors.Join(err, n.Close())
	}
	if err = n.restore(ctx); err != nil {
		return nil, errors.Join(err, n.Close())
	}
	if err := n.publishInstalledView(); err != nil {
		return nil, errors.Join(err, n.Close())
	}
	return n, nil
}

func (n *Node) restore(ctx context.Context) error {
	n.head = n.Records().GenesisHead()
	if parent := n.CurrentHeader(); parent == nil || parent.Root != n.head.ExecutionRoot {
		return errors.New("missing approved execution genesis")
	}
	if err := n.restoreSnapshotBase(); err != nil {
		return err
	}
	has, err := n.cl.Has([]byte(storage.CommonHeadKey))
	if err != nil {
		return err
	}
	if has {
		if err = n.restoreHead(ctx); err != nil {
			return err
		}
	}
	if n.observed, err = storage.ReadObservedHeader(n.cl); err != nil {
		return err
	}
	// Import the exact verified WAL entry after an interruption, even if one side was already installed.
	pending, err := n.cl.Has([]byte(storage.PendingRecordKey))
	if err != nil {
		return err
	}
	if pending {
		if err := n.restorePending(ctx); err != nil || n.halted {
			return err // Halted readers stay at the last published common head.
		}
	}

	if n.halted {
		if pendingRange, err := n.cl.Has([]byte(rangeIntentKey)); pendingRange || err != nil {
			return err
		}
	}
	if err := n.restoreEvidenceRange(ctx); err != nil {
		return err
	}
	if rawdb.ReadHeadBlockHash(n.el) != n.head.ExecutionHash || rawdb.ReadHeadHeaderHash(n.el) != n.head.ExecutionHash {
		return errors.New("execution installation ahead of recoverable common head")
	}

	if root := n.durablePathRoot(); root != n.head.ExecutionRoot {
		return fmt.Errorf("durable Path state %s differs from common head %s at H%d/E%d", root, n.head.ExecutionRoot, n.head.H, n.head.E)
	}
	db, err := n.openExecutionState(n.head.ExecutionRoot)
	if err != nil {
		return err
	}
	header := n.CurrentHeader()
	if header == nil {
		return storage.ErrHeaderUnavailable
	}
	if err := execution.AuditHub(db, n.frozenExecution(), n.native, n.head.H, header.Time); err != nil {
		return err
	}
	// Restore state at the verified tip without recounting old installations.
	// CL-only heights carry forward the most recent execution queue.
	if m := n.runtime.metrics; m != nil {
		m.PendingPenalty.WithLabelValues().Set(float64(n.native.Custody.PendingPenaltyGwei))
		exported, allocated, err := execution.ReadHubCursors(db, n.frozen.Hub)
		if err != nil {
			m.Logger.Warn("Hub metrics unavailable", "height", n.head.H, "error", err)
		} else {
			m.HubQueued.WithLabelValues().Set(float64(allocated - exported))
			m.HubExported.WithLabelValues().Set(float64(exported))
		}
		count, expiry, err := n.native.PendingKeyWindow()
		observePendingKeys(m, n.head.H, count, expiry, err)
	}
	return nil
}

func (n *Node) restorePending(ctx context.Context) error {
	data, err := n.cl.Get([]byte(storage.PendingRecordKey))
	if err != nil {
		return err
	}
	if err := n.checkPendingPathState(ctx, data); err != nil || n.halted {
		return err
	}
	return n.Import(ctx, data)
}

func (n *Node) checkPendingPathState(ctx context.Context, data []byte) error {
	record, err := protocol.DecodeRecord(data)
	if err != nil {
		return err
	}
	if err := n.image.Schedule.CheckProduction(record.BuildContext(), record.Open.Attempt); err != nil {
		return err
	}
	durableRoot := n.durablePathRoot()
	if durableRoot == n.head.ExecutionRoot {
		return nil
	}
	expected, err := n.cl.Get([]byte(storage.PendingExecutionRootKey))
	if err != nil {
		return err
	}
	if record.BuildContext().Parent != n.head || !bytes.Equal(expected, durableRoot[:]) {
		return errors.New("path state ahead of recoverable common head")
	}
	// Replay from the historical parent, retaining the exact durable
	// successor for commitExecutionState. Reverting the first path layer
	// would also remove the index needed to append that layer again.
	return storage.WaitPathHistory(ctx, n.trie)
}

func (n *installer) durablePathRoot() common.Hash {
	if node := rawdb.ReadAccountTrieNode(n.stateDB, nil); len(node) != 0 {
		return crypto.Keccak256Hash(node)
	}
	return types.EmptyRootHash
}

type transition struct {
	anchor l1source.Anchor
	root   common.Hash
	head   protocol.Head
	native state.BidState
	effect consensus.ExecutionEffect
}

func (n *Node) Import(ctx context.Context, data []byte) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		return err
	}
	return n.importRecord(ctx, data, r, nil)
}

func (n *Node) importRecord(ctx context.Context, data []byte, r *protocol.Record, check func(*protocol.Record, protocol.Head) error) (retErr error) {
	if r.Header.Height <= n.head.H {
		return n.checkInstalledRecord(data, r)
	}
	if n.observed != nil && r.Header != n.observed.Header {
		return n.ObserveNextHeader(protocol.SignedHeader{Header: r.Header, Signature: r.Signature}, nil)
	}
	ctx, end := telemetry.Start(ctx, "sync", "install")
	defer func() { end(telemetry.Result(retErr)) }()
	// A verified successor appends to permanent history. Carry the matched
	// prefix across this commit only if neither store changed beforehand.
	before := n.cl.Metrics().WAL.BytesIn
	carryMatches := n.settlement.current.Load() != nil && n.runtime.matchedAt == n.runtime.historyWrites()
	// A retry may only install the record which owns the outstanding commit.
	saved, err := storage.PendingRecord(n.cl)
	if err != nil {
		return err
	}
	if saved != nil && !bytes.Equal(saved, data) {
		if err := n.checkConflict(saved, data, r); err != nil {
			return err
		}
		data = saved
		r, err = protocol.DecodeRecord(saved)
		if err != nil {
			return err
		}
	}
	replayCtx, endReplay := telemetry.Start(ctx, "sync", "replay_local")
	next, err := n.verify(replayCtx, r)
	endReplay(telemetry.Result(err))
	if err != nil {
		return err
	}
	if err := n.checkRetainedResult(r); err != nil {
		return err
	}
	if check != nil {
		if err := check(r, next.head); err != nil {
			return err
		}
	}
	network := protocol.NetworkInstanceID(n.image.NetworkInstanceID())
	for _, signer := range r.SignerKeys {
		ref := signer.Record(network)
		if _, err := n.PublicKey(ref); err == nil {
			continue
		}
		if err := n.RetainPublicKey(ref, signer.PublicKey); err != nil {
			return err
		}
	}
	plan := r.BuildContext().PublicationPlan
	if err := n.prepareRecord(data, plan, next.head.ExecutionRoot); err != nil {
		return err
	}
	if n.afterSync != nil {
		n.afterSync("prepare")
	}
	if err = n.installExecution(next); err != nil {
		return err
	}
	telemetry.Height(ctx, next.head.H)
	previousPublication := n.source.parentRoot
	parentRoles := n.native
	replay, err := r.ReplayInputs()
	if err != nil {
		return err
	}
	if err = n.publish(next, plan, &replay, r); err != nil {
		return err
	}
	n.authentication.appended(before)
	if carryMatches {
		n.runtime.matchedAt = n.runtime.historyWrites()
	}
	if metrics := telemetry.From(ctx); metrics != nil {
		sampleProduction(&replay, parentRoles, next, n.frozen.Escrow, previousPublication).publish(ctx, metrics)
	}
	return nil
}

func (n *Node) prepareRecord(data []byte, plan, executionRoot common.Hash) error {
	rows := n.cl.NewBatch()
	defer rows.Close()
	if err := n.retainReplaySource(rows, plan); err != nil {
		return err
	}
	// The exact proof must survive the WAL before either chain is installed.
	return storage.PrepareRecord(n.cl, rows, data, executionRoot)
}

func (n *installer) retainReplaySource(rows ethdb.Batch, plan common.Hash) error {
	if plan == n.source.parentRoot {
		return nil
	}
	key := storage.ReplaySourceKey(n.source.parentRoot, plan)
	has, err := n.cl.Has(key)
	if err != nil || has {
		return err
	}
	h, err := n.working().sourceHistory(plan)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return rows.Put(key, raw)
}

func (n *installer) installExecution(next transition) error {
	c := next.effect.Block()
	if c == nil {
		if next.head.ExecutionHash != n.head.ExecutionHash || next.head.ExecutionRoot != n.head.ExecutionRoot {
			return errors.New("CL-only execution anchor changed")
		}
		return nil
	}
	b := c.Block
	if err := n.commitExecutionState(c); err != nil {
		return err
	}
	if n.afterSync != nil {
		n.afterSync("trie")
	}
	if err := storage.InstallBlock(n.el, b, c.Receipts); err != nil {
		return err
	}
	if n.afterSync != nil {
		n.afterSync("execution")
	}
	return nil
}

func (n *installer) commitExecutionState(c *execution.Candidate) error {
	b := c.Block
	if b.Root() != n.head.ExecutionRoot {
		// An interrupted installation can leave the signed successor's
		// state durable before its block and CL commit are published.
		if n.durablePathRoot() == b.Root() {
			return n.stateDB.SyncKeyValue()
		}
		if err := storage.WaitPathHistory(context.Background(), n.trie); err != nil {
			return err
		}
	}
	db, err := c.StateFor(n.trie)
	if err != nil {
		return err
	}
	root, err := db.Commit(n.config.Rules(b.Number(), true, b.Time()), b.NumberU64())
	if err != nil {
		return err
	}
	if root != b.Root() {
		return errors.New("committed execution root differs")
	}
	if root == n.head.ExecutionRoot {
		return nil
	}
	// The path commit persists the reference to the already written code.
	if err = n.el.SyncKeyValue(); err != nil {
		return err
	}
	if err = n.trie.Commit(root, false); err != nil {
		return err
	}
	return n.stateDB.SyncKeyValue()
}

func (n *installer) checkInstalled(h protocol.Head) error {
	b := storage.ReadExecutionHeader(n.el, h.ExecutionHash, h.E)
	if b == nil || b.Root != h.ExecutionRoot {
		return errors.New("missing installed execution header")
	}
	if rawdb.ReadCanonicalHash(n.el, h.E) != h.ExecutionHash {
		return errors.New("installed execution block is not canonical")
	}
	if h.ExecutionHash != n.image.Commitments.ExecutionBlockHash && (n.historyBase == nil || h.ExecutionHash != n.historyBase.Head.ExecutionHash) {
		height, ok := rawdb.ReadHeaderNumber(n.el, h.ExecutionHash)
		if !ok || height != h.E || !rawdb.HasBody(n.el, h.ExecutionHash, h.E) || !rawdb.HasReceipts(n.el, h.ExecutionHash, h.E) || !rawdb.HasAccessList(n.el, h.ExecutionHash, h.E) {
			return errors.New("incomplete installed execution block")
		}
	}
	if _, err := n.openExecutionState(h.ExecutionRoot); err != nil {
		return err
	}
	_, err := n.NativeAtHead(h)
	return err
}

func (n *History) NativeAtHead(h protocol.Head) (state.BidState, error) {
	if n.base != nil && h == n.base.Head {
		return copyNativeRoles(n.base.Native), nil
	}
	if n.base != nil && h.H < n.base.Head.H {
		return state.BidState{}, execution.HistoryUnavailable("CL state", "H", n.base.Head.H)
	}
	if h.H == 0 {
		return n.image.BidState()
	}
	stored, err := storage.ReadRequired(n.stateDB, storage.NativeSnapshotKey(h.ConsensusRoot))
	if err != nil {
		if errors.Is(err, storage.ErrMissingRow) {
			return state.BidState{}, &execution.MissingHistory{Kind: "native state", Unit: "H", Height: h.H}
		}
		return state.BidState{}, err
	}
	var native nativeSnapshot
	if err = rlp.DecodeBytes(stored, &native); err != nil {
		return state.BidState{}, err
	}
	return (&consensus.Witness{Parent: h, NativeValues: native.Values, Proof: native.Proof}).NativeParent(n.image)
}

func (n *installer) archiveVaultFlows(rows ethdb.KeyValueWriter, c *execution.Candidate) error {
	before, err := n.openExecutionState(n.head.ExecutionRoot)
	if err != nil {
		return err
	}
	after, err := n.openExecutionState(c.Block.Root())
	if err != nil {
		return err
	}
	flows, err := chainview.ComputeVaultFlows(n.image, before, after, c.Block, c.Receipts, n.daPrice(), n.native.Custody.PendingPenaltyGwei, c.Rewards, c.ExecutionRequests)
	if err != nil {
		return err
	}
	raw, err := rlp.EncodeToBytes(flows)
	if err != nil {
		return err
	}
	return rows.Put(storage.VaultFlowKey(c.Block.Hash()), raw)
}

func (n *installer) archiveTransition(next transition, plan common.Hash, replay *protocol.ReplayRecord, signed *protocol.Record, intent *rangeInstallIntent) error {
	var elWitness *stateless.Witness
	if c := next.effect.Executed(); c != nil {
		elWitness = c.Witness
	} else {
		elWitness = &stateless.Witness{Headers: []*types.Header{n.CurrentHeader()}}
	}
	witness, err := n.encodeWitness(elWitness, &next.native)
	if err != nil {
		return err
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	if c := next.effect.Block(); c != nil {
		if err := n.archiveKeyReveals(rows, c, next.head.H); err != nil {
			return err
		}
		if err := n.archiveVaultFlows(rows, c); err != nil {
			return err
		}
		if err := storage.ArchiveExecution(rows, c.Block, c.ExecutionRequests, n.daPrice()); err != nil {
			return err
		}
	} else if c := next.effect.Opening(); c != nil {
		// Keep the verified penalty opening in the same batch as its Witness.
		// It never enters the canonical execution database.
		opening, err := consensus.NewCandidateOpening(c)
		if err != nil {
			return err
		}
		raw, err := rlp.EncodeToBytes(opening)
		if err != nil {
			return err
		}
		if err := rows.Put(storage.CandidateKey(next.head.H), raw); err != nil {
			return err
		}
	}
	if intent == nil {
		err = storage.StoreReplay(rows, replay, signed)
	} else {
		key := storage.SignatureReplayKey(next.head.H)
		if intent.Finalized != nil {
			key = storage.FinalizedReplayKey(next.head.H)
		}
		err = storage.StoreRangeReplay(rows, replay, key, intent.Artifact)
	}
	if err != nil {
		return err
	}

	if err = n.archiveRecordSource(rows, next, plan); err != nil {
		return err
	}
	if err = storage.PutWitness(rows, next.head.H, witness); err != nil {
		return err
	}
	if err = n.storeNative(next.native); err != nil {
		return err
	}
	if err := n.stateDB.SyncKeyValue(); err != nil {
		return err
	}
	if err = rows.Write(); err != nil {
		return err
	}
	return n.cl.SyncKeyValue()
}

func (n *installer) archiveRecordSource(rows ethdb.Batch, next transition, plan common.Hash) error {
	if plan != n.source.parentRoot {
		if err := n.retainReplaySource(rows, plan); err != nil {
			return err
		}
		if err := rows.Put(storage.ArchiveSourceKey(next.head.H), storage.ReplaySourceKey(n.source.parentRoot, plan)); err != nil {
			return err
		}
	}
	if next.root != n.source.parentRoot {
		input, err := n.image.AnchorBytes(next.anchor)
		if err != nil {
			return err
		}
		if err := rows.Put(storage.SourceInputKey(next.root), input); err != nil {
			return err
		}
	}
	return nil
}

func (n *Node) publish(next transition, plan common.Hash, replay *protocol.ReplayRecord, signed *protocol.Record) error {
	if err := n.archiveTransition(next, plan, replay, signed, nil); err != nil {
		return err
	}
	if n.afterSync != nil {
		n.afterSync("consensus")
	}
	if rawdb.ReadHeadBlockHash(n.el) != next.head.ExecutionHash || rawdb.ReadHeadHeaderHash(n.el) != next.head.ExecutionHash {
		return errors.New("installed execution tip differs from successor")
	}
	if err := n.checkInstalled(next.head); err != nil {
		return err
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	if err := n.carrySource(next, rows); err != nil {
		return err
	}
	if err := storage.PublishRecord(n.cl, rows, next.head); err != nil {
		return err
	}
	n.observed = nil
	next.native.Tree.EndTrace()
	n.working().advance(next)
	err := n.publishAdvance()
	if n.afterSync != nil {
		n.afterSync("published")
	}
	return err
}

// PruneWitnesses removes only the served witness bytes at verified installed heights.
// The caller establishes archive recoverability and serializes node access.
func (n *Node) PruneWitnesses(from, to uint64) error {
	if from == 0 || from > to || to > n.head.H || n.halted || (n.historyBase != nil && from <= n.historyBase.Head.H) {
		return errors.New("cannot prune requested history")
	}
	return storage.PruneWitnesses(n.cl, from, to, nil)
}

func (n *History) Export(h uint64) (record, witness []byte, err error) {
	if h == 0 || h > n.head.H {
		return nil, nil, errors.New("height outside installed history")
	}
	record, err = n.Records().InstalledRecord(h)
	if err != nil {
		return nil, nil, err
	}
	witness, err = storage.ReadWitness(n.context(), n.cl, h)
	return record, witness, err
}

func (n *Node) PreExecuteNormal(ctx context.Context, o *protocol.Open, index uint64, input *protocol.Quote, witnesses ...protocol.KeyRevealSidecar) (*consensus.CandidateTransition, error) {
	return n.fork().round().PreExecuteNormal(ctx, o, index, input, witnesses...)
}

func (n *Node) openCandidateState(root common.Hash) (*elstate.StateDB, error) {
	db, err := elstate.New(root, n.db)
	if err != nil {
		// Restore and historical replays execute without committing.
		return n.openExecutionState(root)
	}
	return db, err
}

func (n *Node) restoreHead(ctx context.Context) error {
	data, err := n.cl.Get([]byte(storage.CommonHeadKey))
	if err != nil {
		return err
	}
	var published protocol.Head
	if err = protocol.UnmarshalSSZ(&published, data); err != nil {
		return err
	}
	// Eligibility belongs to the parent at OpenTime. The installed state
	// may already have changed the roster or jailed the last member.
	eligible := -1
	// Open commitments against the stored head before allowing unsigned
	// execution. The replay below independently reconstructs that head.
	err = n.reopenRecovery(ctx, published)
	if err != nil {
		return err
	}
	work := n.working()
	work.restoring = &n.recovery
	view := n.installedView
	view.head = published
	work.verifyInstalledFinality = view.verifyInstalledFinality
	work.history = &view
	work.ctx = ctx
	// Rotation moves the execution anchor, not the retained history floor.
	// Reopen the authorizations that replayTo will skip. An imported
	// snapshot has no retained records at or below its original anchor.
	base, _ := view.SnapshotHead()
	if err := storage.WalkUnsignedHeights(ctx, n.cl, base.H, n.head.H, func(h uint64) error {
		raw, err := work.storedReplay(h)
		if err != nil {
			return fmt.Errorf("restore height %d: %w", h, err)
		}
		if raw == nil {
			return fmt.Errorf("missing replay authentication at height %d", h)
		}
		return nil
	}); err != nil {
		return err
	}
	if err = work.replayTo(ctx, published.H, func(r *protocol.ReplayRecord, next transition) {
		if n.runtime.metrics != nil && next.head.H == published.H {
			eligible = len(n.native.ActiveSequencerIndices(r.BuildContext().OpenTime))
		}
	}); err != nil {
		return err
	}
	if err = n.checkInstalled(n.head); err != nil {
		return err
	}
	if n.head != published {
		return errors.New("stored head differs from replay")
	}
	if eligible >= 0 {
		n.runtime.metrics.LastEligible.WithLabelValues().Set(float64(eligible))
	}
	return nil
}

func (n *installer) daPrice() uint64 {
	return n.round().DAPrice()
}

func (n *Node) frozenExecution() execution.NormalContext {
	return n.round().FrozenExecution()
}

func (n *workingState) replayTo(ctx context.Context, height uint64, observe func(*protocol.ReplayRecord, transition)) error {
	n.ctx = ctx
	for n.head.H < height {
		if err := ctx.Err(); err != nil {
			return err
		}

		// Every transition opens on the execution header of its parent. The
		// chain reader gives no reason for a header it does not return, so a
		// header row that is gone is told apart here from a failed replay.
		if _, _, err := storage.RequireExecutionHeader(n.el, n.head.ExecutionHash, n.head.E); err != nil {
			return fmt.Errorf("restore height %d: %w", n.head.H+1, err)
		}
		next, r, err := n.verifyStoredTransition(ctx, n.head.H+1)
		if err != nil {
			return fmt.Errorf("restore height %d: %w", n.head.H+1, err)
		}
		next.native.Tree.EndTrace()
		if observe != nil {
			observe(r, next)
		}
		n.advance(next)
	}
	return nil
}

func (n *History) ReplayLedger(ctx context.Context, target protocol.Head) (protocol.Head, state.BidState, error) {
	if n.parentLedger != nil && target == n.parentHead {
		return target, copyNativeRoles(*n.parentLedger), nil
	}
	replay, err := n.replayedNode(ctx, target.H)
	if err != nil {
		return protocol.Head{}, state.BidState{}, err
	}
	if replay.head != target {
		return protocol.Head{}, state.BidState{}, errors.New("historical ledger head differs from installed head")
	}
	return replay.head, copyNativeRoles(*replay.native), nil
}

func copyNativeRoles(native state.BidState) state.BidState {
	native.Members = maps.Clone(native.Members)
	native.Registered = append([]uint64{}, native.Registered...)
	return native
}

func (n *History) replayedNode(ctx context.Context, height uint64) (_ *workingState, retErr error) {
	if n.base != nil && height < n.base.Head.H {
		return nil, execution.HistoryUnavailable("CL ledger", "H", n.base.Head.H)
	}
	var observe func(*protocol.ReplayRecord, transition)
	if m := telemetry.From(ctx); m != nil {
		start := time.Now()
		var verified uint64
		observe = func(*protocol.ReplayRecord, transition) { verified++ }
		defer func() {
			m.LedgerHeights.WithLabelValues().Add(float64(verified))
			m.LedgerReplay.WithLabelValues(telemetry.Result(retErr)).Observe(time.Since(start).Seconds())
		}()
	}
	native, err := n.image.BidState()
	if err != nil {
		return nil, err
	}
	replay := n.working(&installedState{head: n.Records().GenesisHead(), native: &native}, &replayCursor{
		frozen: n.image.FrozenExecution(), source: sourceState{n.image.Anchor(), n.image.GenesisAnchorRoot(), n.image.GenesisAnchorRoot()},
		verified: make(map[common.Hash]l1source.Anchor),
	})
	if n.base != nil {
		replay.useBase(n.base)
	}
	if err = replay.replayTo(ctx, height, observe); err != nil {
		return nil, err
	}
	return replay, nil
}

func (n *Node) InstalledView() *chainview.View { return n.History().readView() }

func (v *History) InstalledPublication(height uint64) (*protocol.SourcePublication, error) {
	return v.readView().InstalledPublication(height)
}

func (v *History) readView() *chainview.View {
	var base *chainview.SourceBase
	if v.base != nil {
		s := v.base.Source
		base = &chainview.SourceBase{ExecutionHash: v.base.Head.ExecutionHash, Applied: s.applied, Root: s.parentRoot, Anchor: s.parent}
		if v.historyBase != nil {
			base.HistoryRoot = v.historyBase.Source.parentRoot
		}
	}
	return chainview.New(v.Records(), v.ExecutionChain(), v, v.native, v.el, base, v.logIndex)
}

func (v *History) WitnessPrunedThrough() (uint64, error) {
	p, err := v.WitnessPruneProgress()
	return p.Through, err
}

func (v *History) rawRecords() chainview.Records {
	var base *protocol.Head
	if v.historyBase != nil {
		base = &v.historyBase.Head
	}
	return chainview.NewRecords(v.head, v.image, base, v.cl, v.image.GenesisAnchorRoot(), v.GetHeaderByHash)
}

// Inspect only the installed copy after witness recording has ended.
// A range retains only accounting values until the final CommonHead batch
// succeeds. Candidates, receipts and native state can be released per height.
type productionSample struct {
	telemetry.Production
	queued, exported, pendingKeys, expiry uint64
	queueErr                              error
	rejections                            []state.RejectionReason
	refundable, claimed                   int
}

var keyRefundClaimed = crypto.Keccak256Hash([]byte("KeyRevealFeeRefundClaimed(uint64,address,uint256)"))

func sampleProduction(r *protocol.ReplayRecord, parentRoles *state.BidState, next transition, escrow common.Address, previousPublication common.Hash) productionSample {
	production, _ := r.Auction()
	var priority, reveal float64
	if r.IsValidator() {
		c := next.effect.Block()
		var total, gas big.Int
		for i, tx := range c.Block.Transactions() {
			tip := tx.EffectiveGasTipValue(c.Header.BaseFee)
			gas.SetUint64(c.Receipts[i].GasUsed)
			total.Add(&total, gas.Mul(&gas, tip))
		}
		priority, _ = total.Float64()
		reveal, _ = c.KeyRevealTipsWei.Float64()
	}
	openTime := r.BuildContext().OpenTime
	p := productionSample{
		Height: r.Header.Height, Time: r.Header.Time, OpenTime: openTime, Kind: r.Header.Kind,
		ExecutionHeight: next.head.E, Updated: next.root != previousPublication,
		Validator: r.IsValidator(), BidIndex: production.Winner.Bid.SequencerIndex, BidAmount: production.Winner.Bid.Amount,
		Previous: parentRoles.Custody.PendingPenaltyGwei, Pending: next.native.Custody.PendingPenaltyGwei,
		Priority: priority, Reveal: reveal, Eligible: len(parentRoles.ActiveSequencerIndices(openTime)),
	}
	c := next.effect.Executed()
	if c == nil {
		return p
	}
	next.native.Tree.EndTrace()
	p.queued, p.exported = uint64(c.HubQueued), next.native.ConsumedSequence
	for _, fee := range c.KeyFees {
		if rec, ok := next.native.Request(fee.Sequence); ok && rec.Status == state.Rejected {
			p.rejections = append(p.rejections, rec.RejectionReason)
		}
		if fee.Action == state.KeyRevealFeeReject || fee.Action == state.KeyRevealFeeRefundTip {
			p.refundable++
		}
	}
	for _, receipt := range c.Receipts {
		for _, log := range receipt.Logs {
			if log.Address == escrow && len(log.Topics) > 0 && log.Topics[0] == keyRefundClaimed {
				p.claimed++
			}
		}
	}
	count, first, err := next.native.PendingKeyWindow()
	p.pendingKeys, p.expiry, p.queueErr = uint64(count), first, err
	return p
}

func (p productionSample) publish(ctx context.Context, m *telemetry.Node) {
	m.InstalledProduction(ctx, p.Production)
	if protocol.CommitResult(p.Kind) != protocol.Normal {
		return
	}
	m.HubQueued.WithLabelValues().Set(float64(p.queued))
	m.HubExported.WithLabelValues().Set(float64(p.exported))
	for _, reason := range p.rejections {
		m.KeyRejections.WithLabelValues(reason.String()).Inc()
	}
	m.KeyRefunds.WithLabelValues("refundable").Add(float64(p.refundable))
	m.KeyRefunds.WithLabelValues("claimed").Add(float64(p.claimed))
	observePendingKeys(m, p.Height, p.pendingKeys, p.expiry, p.queueErr)
}

func observePendingKeys(m *telemetry.Node, height, count, expiry uint64, err error) {
	if err != nil {
		m.Logger.Warn("pending key metrics unavailable", "height", height, "error", err)
		m.PendingKeys.DeleteLabelValues()
		m.EarliestKeyExpiry.DeleteLabelValues()
		return
	}
	m.PendingKeys.WithLabelValues().Set(float64(count))
	if expiry == 0 {
		m.EarliestKeyExpiry.DeleteLabelValues()
	} else {
		m.EarliestKeyExpiry.WithLabelValues().Set(float64(expiry))
	}
}
