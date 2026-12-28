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
	"github.com/ethereum/go-ethereum/core/types"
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
	Directory  string
	Checkpoint *stateCheckpoint
}

// A state generation references local Anchor inputs. It cannot be used as an
// external snapshot or to satisfy an archive's native History requirement.
type stateCheckpoint struct {
	durableSnapshot
	Published common.Hash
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
	if !strings.HasPrefix(g.Directory, generationPrefix) || filepath.Base(g.Directory) != g.Directory || g.Checkpoint == nil {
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
	working    *installer
	checkpoint stateCheckpoint
	dir        string
	parent     protocol.Head
}

func (n *History) PrepareStateRotation(ctx context.Context, trust chainsnapshot.Trust, reg checkpoint.Registration, evidence checkpoint.AcceptedEvidence) (_ *StateRotation, err error) {
	state, err := n.captureState(ctx, trust, reg, evidence)
	if err != nil {
		return nil, err
	}
	parent := n.StateAnchor()
	if state.snapshot.Header.Height <= parent.H {
		return nil, errors.New("state checkpoint must advance")
	}
	dir, err := os.MkdirTemp(filepath.Dir(n.stateDir), generationPrefix)
	if err != nil {
		return nil, err
	}
	job := &StateRotation{dir: dir, parent: parent, checkpoint: stateCheckpoint{
		durableSnapshot: durableSnapshot{Base: state.snapshot.Base, Trust: trust, Applied: state.source.applied, OriginStorageRoot: state.originStorageRoot},
		Published:       state.source.parentRoot,
	}}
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
	backend.db = elstate.NewDatabase(td, n.code)
	job.working = &installer{
		installedBackend: &backend,
		frozen:           n.image.FrozenExecution(), verified: make(map[common.Hash]l1source.Anchor),
	}
	if err := execution.InstallPathState(db, n.el, td, state.accepted.ExecutionRoot, state.snapshot.Accounts); err != nil {
		return nil, err
	}
	base, err := job.working.authenticateCheckpoint(&job.checkpoint, state.accepted)
	if err != nil {
		return nil, err
	}
	job.working.useBase(base)
	if err := job.replay(ctx, n.head); err != nil {
		return nil, err
	}
	return job, nil
}

func (n *installer) authenticateCheckpoint(s *stateCheckpoint, accepted checkpoint.VerifiedAccepted) (*installedBase, error) {
	open := func(root common.Hash) (chainsnapshot.VerifiedSource, error) {
		raw, err := n.image.ReadAnchorInput(n.cl, root)
		if err != nil {
			return chainsnapshot.VerifiedSource{}, err
		}
		anchor, err := n.image.PublishedAnchor(raw, root)
		return chainsnapshot.VerifiedSource{Root: root, Anchor: anchor}, err
	}
	published, err := open(s.Published)
	if err != nil {
		return nil, err
	}
	applied, err := open(s.Applied)
	if err != nil {
		return nil, err
	}
	verified, err := s.Base.AuthenticateCheckpoint(n.image, accepted, n.ExecutionChain(), func(hash common.Hash, height uint64) *types.Header {
		return storage.ReadExecutionHeader(n.el, hash, height)
	}, published, applied)
	if err != nil {
		return nil, err
	}
	if verified.OriginStorageRoot != s.OriginStorageRoot {
		return nil, errors.New("state checkpoint L1Origin storage root mismatch")
	}
	view := n.installedView
	view.head = verified.Head
	box, err := view.InstalledOutbox(verified.Head)
	if err != nil || box != accepted.Outbox {
		return nil, errors.Join(err, errors.New("state checkpoint Outbox mismatch"))
	}
	return &installedBase{Header: s.Base.Header, Head: verified.Head, Native: verified.Native, Trust: s.Trust,
		Source: sourceState{verified.Anchor, verified.Published, verified.Applied}, OriginStorageRoot: verified.OriginStorageRoot}, nil
}

// State rotation retires the trie, not replay evidence. Reopen the retained
// associations without executing blocks whose parent states have expired.
func (n *Node) verifyCheckpointHistory(ctx context.Context, base *installedBase) error {
	view := n.installedView
	view.head = base.Head
	records := view.Records()
	parent := records.GenesisHead()
	published := n.image.GenesisAnchorRoot()
	applied := published
	if n.historyBase != nil {
		parent, published = n.historyBase.Head, n.historyBase.Source.parentRoot
		applied = n.historyBase.Source.applied
	}
	if parent.H >= base.Head.H {
		return errors.New("state checkpoint does not follow history base")
	}
	key, err := n.cl.Get(stateAcceptedIDKey(base.Head.H))
	if err != nil || len(key) != common.HashLength || common.Hash(key) != base.Trust.AcceptedID {
		return errors.Join(err, errors.New("state checkpoint Accepted identity mismatch"))
	}
	w := n.working()
	for h := parent.H + 1; h <= base.Head.H; h++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		stored, err := w.loadReplay(ctx, h)
		if err != nil {
			return fmt.Errorf("state checkpoint replay H%d: %w", h, err)
		}
		record := stored.record
		if record.BuildContext().Parent != parent {
			return errors.New("state checkpoint replay parent mismatch")
		}
		if h == base.Head.H && record.Header != base.Header {
			return errors.New("state checkpoint replay header mismatch")
		}
		if err := w.checkCheckpointInputs(stored, published); err != nil {
			return err
		}
		head, err := records.HeadAt(record.Header)
		if err != nil {
			return err
		}
		if h == w.historyEvidence.end {
			box, err := view.InstalledOutbox(head)
			if err != nil || head.Anchor(box) != w.historyEvidence.anchor {
				return errors.Join(err, errors.New("state checkpoint recovery range endpoint mismatch"))
			}
		}
		if protocol.CommitResult(record.Header.Kind) == protocol.Normal {
			applied, published = published, record.BuildContext().PublicationPlan
		}
		parent = head
	}
	if parent != base.Head || published != base.Source.parentRoot || applied != base.Source.applied {
		return errors.New("state checkpoint differs from retained history")
	}
	return nil
}

// The local state checkpoint authenticates the last header. Independently
// open each surviving replay payload and its exact source commitment.
func (n *workingState) checkCheckpointInputs(stored installedReplay, published common.Hash) error {
	if err := storage.CheckInstalledReplay(n.cl, stored.record); err != nil {
		return err
	}
	if stored.record.PublicOnly() {
		if !stored.penalties.Covers(n.image, stored.record) {
			return protocol.ErrMissingCandidate
		}
		if err := stored.record.CheckInvalidProjection(protocol.MinTransactions); err != nil {
			return err
		}
	} else if _, err := stored.record.CheckPayload(); err != nil {
		return err
	}
	if err := stored.checkSourceInput(n.image, n.cl, published); err != nil {
		return err
	}
	// Only an authenticated recovery interval can replace native History.
	// The retained link alone proves neither ancestry nor the UPDATE target.
	if update, _ := stored.record.Publication(published); update && !stored.recovered {
		if err := n.validateUpdateHistory(stored.record.BuildContext(), published, nil); err != nil {
			return fmt.Errorf("state checkpoint native UPDATE H%d: %w", stored.record.Header.Height, err)
		}
	}
	return nil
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

func (r *StateRotation) replay(ctx context.Context, target protocol.Head) error {
	n := r.working
	for n.head.H < target.H {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := n.replayStateRotationRecord(ctx); err != nil {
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

func (n *installer) replayStateRotationRecord(ctx context.Context) error {
	h := n.head.H + 1
	next, _, err := n.working().verifyStoredTransition(ctx, h)
	if err != nil {
		return fmt.Errorf("state rotation at %d: %w", h, err)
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
	return n.working().advanceStored(next)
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
	if err := r.replay(ctx, n.head); err != nil {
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
	saved, err := json.Marshal(stateGeneration{Directory: filepath.Base(r.dir), Checkpoint: &r.checkpoint})
	if err != nil {
		return nil, err
	}
	batch := n.cl.NewBatch()
	defer batch.Close()
	if err := batch.Put([]byte(stateGenerationKey), saved); err != nil {
		return nil, err
	}
	key := stateAcceptedIDKey(r.working.base.Head.H)
	if err := batch.Put(key, r.checkpoint.Trust.AcceptedID[:]); err != nil {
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
	trust := r.checkpoint.Trust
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
