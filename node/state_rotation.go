package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

const stateGenerationKey = "metis/state-generation"
const generationPrefix = "state-checkpoint-"

type stateGeneration struct {
	Directory string
	Snapshot  *durableSnapshot `json:",omitempty"`
}

func readStateGeneration(db ethdb.KeyValueReader) (stateGeneration, error) {
	g := stateGeneration{Directory: storage.InitialStateDirectory}
	key := []byte(stateGenerationKey)
	has, err := db.Has(key)
	if err != nil || !has {
		return g, err
	}
	raw, err := db.Get(key)
	if err != nil {
		return g, err
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		return g, err
	}
	if !strings.HasPrefix(g.Directory, generationPrefix) || filepath.Base(g.Directory) != g.Directory || g.Snapshot == nil {
		return g, errors.New("invalid installed state generation")
	}
	return g, nil
}

// StateAnchor is the current authenticated state recovery point.
func (n *History) StateAnchor() protocol.Head {
	if n.base != nil {
		return n.base.Head
	}
	return n.Records().GenesisHead()
}

func (n *History) StateCheckpointTrust() (chainsnapshot.Trust, bool) {
	if n.base == nil {
		return chainsnapshot.Trust{}, false
	}
	return n.base.Trust, true
}

func (n *History) VerifyStateCheckpoint(trust chainsnapshot.Trust, reg checkpoint.Registration, evidence checkpoint.AcceptedEvidence) (protocol.Head, error) {
	anchor := chainsnapshot.Base{Registration: reg, Evidence: evidence}
	accepted, err := anchor.Accepted(n.image, trust)
	if err != nil {
		return protocol.Head{}, err
	}
	h, match, err := n.MatchAnchor(accepted.StateAnchor)
	if err != nil || match != AnchorMatched {
		return protocol.Head{}, errors.Join(err, errors.New("finalized checkpoint differs from installed history"))
	}
	return h, nil
}

// StateRotation owns a private state pair until the coordinator publishes it.
type StateRotation struct {
	working  *installer
	snapshot durableSnapshot
	dir      string
	parent   protocol.Head
}

func (n *History) PrepareStateRotation(ctx context.Context, trust chainsnapshot.Trust, reg checkpoint.Registration, evidence checkpoint.AcceptedEvidence) (_ *StateRotation, err error) {
	snapshot, err := n.ExportSnapshot(ctx, trust, reg, evidence)
	if err != nil {
		return nil, err
	}
	parent := n.StateAnchor()
	if snapshot.Header.Height <= parent.H {
		return nil, errors.New("state checkpoint must advance")
	}
	dir, err := os.MkdirTemp(filepath.Dir(n.stateDir), generationPrefix)
	if err != nil {
		return nil, err
	}
	job := &StateRotation{dir: dir, snapshot: durableSnapshot{snapshot.Base, trust}, parent: parent}
	defer func() {
		if err != nil {
			err = errors.Join(err, job.Close())
		}
	}()
	db, td, err := storage.OpenPathState(dir, false)
	if err != nil {
		return nil, err
	}
	backend := *n.installedBackend
	backend.stateDB, backend.trie, backend.stateDir = db, td, dir
	backend.authentication = newHistoryCache(func() uint64 { return backend.cl.Metrics().WAL.BytesIn })
	backend.db = elstate.NewDatabase(td, n.code)
	job.working = &installer{
		installedBackend: &backend,
		frozen:           n.image.FrozenExecution(), verified: make(map[common.Hash]l1source.Anchor),
	}
	h, err := job.snapshot.Base.Accepted(n.image, trust)
	if err != nil {
		return nil, err
	}
	if err := execution.InstallPathState(db, n.el, td, h.ExecutionRoot, snapshot.Accounts); err != nil {
		return nil, err
	}
	base, err := job.working.authenticateSnapshot(&job.snapshot.Base, trust, h, false)
	if err != nil {
		return nil, err
	}
	job.working.useBase(base)
	if err := job.replay(ctx, n); err != nil {
		return nil, err
	}
	return job, nil
}

func (r *StateRotation) Close() error {
	if r.dir == "" {
		return nil
	}
	var err error
	if r.working != nil {
		err = storage.ClosePathState(r.working.stateDB, r.working.trie)
	}
	return errors.Join(err, os.RemoveAll(r.dir)) // #nosec G703 -- owned private state directory.
}

func (r *StateRotation) replay(ctx context.Context, published *History) error {
	n := r.working
	target := published.Head()
	// A retained certificate can end beyond the private execution cursor.
	// Pin its endpoint checks to the published view for this catch-up pass.
	work := n.working()
	work.verifyInstalledFinality = published.verifyInstalledFinality
	work.history = published
	work.ctx = ctx
	for n.head.H < target.H {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := n.replayStateRotationRecord(ctx, work); err != nil {
			return err
		}
	}
	if n.head != target {
		return errors.New("state rotation differs from common head")
	}
	if err := n.checkInstalled(target); err != nil {
		return err
	}
	if root := n.durablePathRoot(); root != target.ExecutionRoot {
		return fmt.Errorf("prepared Path state %s differs from common head %s", root, target.ExecutionRoot)
	}
	return n.stateDB.SyncKeyValue()
}

func (n *installer) replayStateRotationRecord(ctx context.Context, work *workingState) error {
	h := n.head.H + 1
	next, _, err := work.verifyStoredTransition(ctx, h)
	if err != nil {
		return fmt.Errorf("state rotation at %d: %w", h, err)
	}
	id, err := n.cl.Get(storage.CommitKey(h))
	if err != nil || common.BytesToHash(id) != next.head.BlockID {
		return fmt.Errorf("state rotation differs at height %d", h)
	}
	if c := next.effect.Block(); c != nil {
		if err := n.commitExecutionState(c); err != nil {
			return err
		}
	}
	if err := n.storeNative(next.native); err != nil {
		return err
	}
	next.native.Tree.EndTrace()
	work.advance(next)
	return nil
}

// PublishStateRotation commits the selected state pair in the same durable CL
// store as the head. The caller has drained public readers and holds the node
// coordinator. The returned cleanup is called after the pool refreshes.
func (n *Node) PublishStateRotation(ctx context.Context, r *StateRotation) (func() error, error) {
	if n.halted || n.StateAnchor() != r.parent {
		return nil, errors.New("state rotation base changed")
	}
	if pending, err := storage.PendingRecord(n.cl); err != nil || pending != nil {
		return nil, errors.Join(err, errors.New("common head installation must finish before state rotation"))
	}
	if err := r.replay(ctx, n.History()); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.syncDirectories(); err != nil {
		return nil, err
	}
	if err := n.verifyStateRotationCoverage(r); err != nil {
		return nil, err
	}
	saved, err := json.Marshal(stateGeneration{Directory: filepath.Base(r.dir), Snapshot: &r.snapshot})
	if err != nil {
		return nil, err
	}
	batch := n.cl.NewBatch()
	defer batch.Close()
	if err := batch.Put([]byte(stateGenerationKey), saved); err != nil {
		return nil, err
	}
	key := stateAcceptedIDKey(r.working.base.Head.H)
	if err := batch.Put(key, r.snapshot.Trust.AcceptedID[:]); err != nil {
		return nil, err
	}
	if n.afterSync != nil {
		n.afterSync("state-prepared")
	}
	if err := batch.Write(); err != nil {
		return nil, err
	}
	syncErr := n.cl.SyncKeyValue()
	if syncErr == nil && n.afterSync != nil {
		n.afterSync("state-published")
	}
	old := n.installedBackend
	n.installedBackend = r.working.installedBackend
	n.parentHead, n.parentLedger = r.working.parentHead, r.working.parentLedger
	publishErr := n.publishInstalledView()
	r.dir = ""
	cleanup := func() error {
		closeErr := storage.ClosePathState(old.stateDB, old.trie)
		if syncErr != nil || closeErr != nil {
			return closeErr
		}
		return os.RemoveAll(old.stateDir) // #nosec G703 -- retired state generation, with readers drained.
	}
	return cleanup, errors.Join(syncErr, publishErr)
}

// Sync the freezer and Pebble directory entries before making their
// directory name durable in the CL log.
func (r *StateRotation) syncDirectories() error {
	if err := filepath.WalkDir(r.dir, func(path string, d fs.DirEntry, err error) error { // #nosec G703 -- private generation created by PrepareStateRotation.
		if err == nil && d.IsDir() {
			return syncDirectory(path)
		}
		return err
	}); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(r.dir))
}

func (n *Node) verifyStateRotationCoverage(r *StateRotation) error {
	// The observer can revise DA coverage during replay. Read its current
	// projection under the coordinator and persist conflicts without re-locking.
	view := *n.History()
	backend := *view.installedBackend
	backend.settlement.onConflict = n.haltOnConflict
	view.installedBackend = &backend
	settlement, err := view.SettlementView()
	if err != nil {
		return err
	}
	anchor := r.working.base.Head
	trust := r.snapshot.Trust
	if settlement.Instance != trust.Route.Instance {
		return errors.New("waiting for settlement coverage on the checkpoint route")
	}
	var covered bool
	for _, record := range settlement.FinalizedRecords {
		if record.Head.H != anchor.H {
			continue
		}
		if record.ID != trust.AcceptedID {
			return view.haltOnSettlementConflict(*view.settlement.facts())
		}
		covered = covered || (record.RegisteredID == trust.RegisteredID && record.HistoryVersion == trust.HistoryVersion)
	}
	if !covered {
		return errors.New("waiting for the verified finalized checkpoint in the current settlement view")
	}

	return nil
}

func stateAcceptedIDKey(height uint64) []byte {
	return append([]byte("metis/state-accepted/"), storage.CommitKey(height)...)
}

func (n *Node) discardInactiveStateDirectories() {
	parent := filepath.Dir(n.stateDir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || name == filepath.Base(n.stateDir) ||
			(name != storage.InitialStateDirectory && !strings.HasPrefix(name, generationPrefix)) {
			continue
		}
		// OpenNode holds the shared CL writer lock at this point. A second
		// process cannot be staging a new generation for the same node.
		_ = os.RemoveAll(filepath.Join(parent, name)) // #nosec G703 -- known inactive store.
	}
}
