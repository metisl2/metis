package executorrun

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

// An intent survives ambiguous PUTs. Withdrawing a pointer leaves its
// immutable bundle and the verified history needed to regenerate it.
type liveIntent struct {
	Block          uint64
	Hash, Accepted common.Hash
	Task           publication.Task
	Post           checkpoint.VerifiedAccepted
	Ready          bool
}

func liveCycle(ctx context.Context, c proofConfig, image *genesis.Image, index *indexer.Index, db *pebble.DB, stores [2]publication.Store) error {
	if err := checkConflict(db); err != nil {
		return err
	}
	cut, err := l1sync.ReadCanonicalSettlement(ctx, filepath.Join(c.EvidenceWork, "route.json"), image)
	if err != nil {
		return err
	}
	el, err := ethclient.DialContext(ctx, cut.Execution)
	if err != nil {
		return err
	}
	defer el.Close()
	if err := cut.VerifyDispatcher(ctx, el, image, cut.ExecutionHead.Number.Uint64(), cut.ExecutionHead.Hash()); err != nil {
		return err
	}
	var faults []error
	if err := collectFirstProofs(ctx, cut, el, image, db, stores); err != nil {
		faults = append(faults, err)
	}
	if err := reconcileLive(ctx, cut, el, db, stores); err != nil {
		return errors.Join(err, errors.Join(faults...))
	}
	if cut.Accepted.H == 0 {
		return errors.Join(faults...)
	}
	// A live observation cannot authorize Archive catch-up.
	ready, err := installedForLive(index, cut.Accepted)
	if err != nil || !ready {
		return errors.Join(append(faults, err)...)
	}
	c.Inbox = filepath.Join(c.EvidenceWork, "executor-live", cut.AcceptedID.Hex())
	if err = publication.EnsureStagingDir(c.Inbox); err != nil {
		return err
	}
	d := readyEvidence{AcceptedID: cut.AcceptedID, Height: cut.Accepted.H}
	staged := stageEndpoint(ctx, c, image, index, db, d, cut.Accepted, true)
	faults = append(faults, staged)
	complete := staged == nil
	covered := make(map[common.Hash]uint64)
	files, err := os.ReadDir(c.Inbox)
	if err != nil {
		return err
	}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		t, err := jsonfile.Read[publication.Task](filepath.Join(c.Inbox, f.Name()))
		if err != nil {
			return err
		}
		if f.Name() != t.Manifest.RootRef.Hex()+".json" || t.Height != d.Height {
			return errors.New("live task differs from observed endpoint")
		}
		if err = publishLive(ctx, cut, t, el, image, index, db, stores); err != nil {
			faults = append(faults, err)
			complete = false
		} else if t.FinalEpoch {
			covered[t.Manifest.Tree] = max(covered[t.Manifest.Tree], t.Manifest.Epoch+1)
		}
	}
	// Only a fully published prefix can be reused at the next Accepted.
	if complete {
		for tree, next := range covered {
			if err := db.Set(liveCoverageKey(tree), binary.BigEndian.AppendUint64(nil, next), pebble.Sync); err != nil {
				return err
			}
		}
	}
	return errors.Join(faults...)
}

var liveCursor = []byte("live-cursor")

func liveCoverageKey(tree common.Hash) []byte { return append([]byte("live-covered/"), tree[:]...) }

func reconcileLive(ctx context.Context, cut l1sync.CanonicalSettlement, el *ethclient.Client, db *pebble.DB, stores [2]publication.Store) error {
	// Accepted records on an extending branch are append-only. Pin each
	// observation before publishing so a crash cannot hide an orphaned PUT.
	end := cut.ExecutionHead.Number.Uint64()
	extends, _, err := canonicalCursor(ctx, el, db, liveCursor, end)
	if err != nil {
		return err
	}
	if !extends {
		if err := rewindLive(ctx, cut, el, db, stores); err != nil {
			return err
		}
	}
	if err := cut.Canonical(ctx, el); err != nil {
		return err
	}
	point, _ := json.Marshal(scanPoint{end, cut.ExecutionHead.Hash()})
	return db.Set(liveCursor, point, pebble.Sync)
}

func rewindLive(ctx context.Context, cut l1sync.CanonicalSettlement, el *ethclient.Client, db *pebble.DB, stores [2]publication.Store) error {
	// Rebuild the contiguous prefix on this branch. Never forget immutable
	// material or the permanent archive cursor.
	for _, prefix := range []string{"live-covered", "live-staged"} {
		if err := db.DeleteRange([]byte(prefix+"/"), []byte(prefix+"0"), pebble.Sync); err != nil {
			return err
		}
	}
	check := liveGuard(ctx, db, cut, el)
	// Revisit old epochs and the predecessor tree even after a Genesis fallback.
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte("live/"), UpperBound: []byte("live0")})
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	type epoch struct {
		tree   common.Hash
		number uint64
	}
	best := map[epoch]liveIntent{}
	var withdrawn []liveIntent
	for it.First(); it.Valid(); it.Next() {
		var intent liveIntent
		if err = json.Unmarshal(it.Value(), &intent); err != nil {
			return err
		}
		valid, err := cut.Recheck(ctx, el, intent.Task.Height, intent.Accepted)
		if err != nil {
			return err
		}
		m := intent.Task.Manifest
		if valid {
			k := epoch{m.Tree, m.Epoch}
			if intent.Ready && intent.Task.Height > best[k].Task.Height {
				best[k] = intent
			}
		} else {
			withdrawn = append(withdrawn, intent)
		}
	}
	if err = it.Error(); err != nil {
		return err
	}
	// Prefer a still valid lower endpoint even when the replacement tip has
	// not been installed locally. Only replace the displaced reference.
	for _, intent := range withdrawn {
		m := intent.Task.Manifest
		var next *publication.Manifest
		if older, ok := best[epoch{m.Tree, m.Epoch}]; ok {
			next = &older.Task.Manifest
		}
		for _, s := range stores {
			if err := s.ReplaceLive(ctx, m, next, check); err != nil {
				return err
			}
		}
		if err := db.Delete(promotionKey(m.RootRef), pebble.Sync); err != nil {
			return err
		}
		if err := db.Delete([]byte("live/"+m.RootRef.Hex()), pebble.Sync); err != nil {
			return err
		}
	}
	return nil
}

func installedForLive(index *indexer.Index, post checkpoint.VerifiedAccepted) (bool, error) {
	snap, err := index.At(post.H)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err = snap.MatchAccepted(post); err != nil {
		return false, err
	}
	return true, nil
}

func publishLive(ctx context.Context, cut l1sync.CanonicalSettlement, t publication.Task, el *ethclient.Client, image *genesis.Image, index *indexer.Index, db *pebble.DB, stores [2]publication.Store) error {
	m := t.Manifest
	key := []byte("live/" + m.RootRef.Hex())
	prior, closer, err := db.Get(key)
	if err == nil {
		var prev liveIntent
		err = json.Unmarshal(prior, &prev)
		_ = closer.Close()
		if err != nil {
			return err
		}
		if prev.Ready {
			for _, s := range stores {
				if err := s.SetLive(ctx, m, &m, liveGuard(ctx, db, cut, el)); err != nil {
					return err
				}
			}
			return nil
		}
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return err
	}
	intent := liveIntent{Block: cut.ExecutionHead.Number.Uint64(), Hash: cut.ExecutionHead.Hash(), Accepted: cut.AcceptedID, Post: cut.Accepted, Task: t}
	if err = intent.save(db); err != nil {
		return err
	}
	check := liveGuard(ctx, db, cut, el)
	verify := func(ctx context.Context, f publication.FrozenEvidence) error {
		if f.Proof.AcceptedID != cut.AcceptedID {
			return errors.New("live AcceptedID changed")
		}
		if err := verifyFrozen(image, cut.Accepted, f); err != nil {
			return err
		}
		return check()
	}
	if err = publication.Upload(ctx, index, t.Height, t.Stage, m, db, stores, publication.Live, verify); err != nil {
		return err
	}
	for _, s := range stores {
		if err = s.SetLive(ctx, m, &m, check); err != nil {
			return err
		}
	}
	intent.Ready = true
	return intent.save(db)
}

// Record uncertain writes and keep the original opening through withdrawal.
// Acknowledgement changes only live status, never permanent publication.
func (intent liveIntent) save(db *pebble.DB) error {
	ref := intent.Task.Manifest.RootRef
	key := []byte("live/" + ref.Hex())
	raw, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	if intent.Ready {
		return db.Set(key, raw, pebble.Sync)
	}
	change := db.NewBatch()
	defer func() { _ = change.Close() }()
	for _, k := range [][]byte{key, []byte("material/" + ref.Hex()), promotionKey(ref)} {
		if err := change.Set(k, raw, nil); err != nil {
			return err
		}
	}
	return change.Commit(pebble.Sync)
}

var proofEventData = func() abi.Arguments {
	b, _ := abi.NewType("bytes", "", nil)
	return abi.Arguments{{Type: b}}
}()

var firstTopic = crypto.Keccak256Hash([]byte("FirstRootProof(bytes32,bytes32,bytes)"))

type scanPoint struct {
	Number uint64
	Hash   common.Hash
}

// The complete tuple in the event covers internal calls and waiting messages.
// On reorg replay branch associations, retaining bytes by digest forever.
func collectFirstProofs(ctx context.Context, cut l1sync.CanonicalSettlement, el *ethclient.Client, image *genesis.Image, db *pebble.DB, stores [2]publication.Store) error {
	end := cut.ExecutionHead.Number.Uint64()
	start := cut.FromBlock
	extends, previous, err := canonicalCursor(ctx, el, db, firstCursor, end)
	if err != nil {
		return err
	}
	if extends {
		start = previous + 1
	}
	if start > end {
		return nil
	}
	change := db.NewBatch()
	defer func() { _ = change.Close() }()
	if start == cut.FromBlock {
		if err := change.DeleteRange([]byte("first/"), []byte("first0"), nil); err != nil {
			return err
		}
	}
	dispatcher := image.ReceiverAt(end).Proxy.Account
	for from := start; from <= end; {
		to := from + min(end-from, l1sync.LogWindow-1)
		logs, err := el.FilterLogs(ctx, ethereum.FilterQuery{Addresses: []common.Address{dispatcher}, Topics: [][]common.Hash{{firstTopic}}, FromBlock: new(big.Int).SetUint64(from), ToBlock: new(big.Int).SetUint64(to)})
		if err != nil {
			return err
		}
		var checked common.Hash
		for _, log := range logs {
			if log.BlockHash != checked {
				if err := cut.VerifyDispatcher(ctx, el, image, log.BlockNumber, log.BlockHash); err != nil {
					return err
				}
				checked = log.BlockHash
			}
			if err := retainFirstProof(ctx, el, db, change, stores, cut.ExecutionHead.Hash(), log); err != nil {
				return err
			}
		}
		from = to + 1
	}
	if err = cut.Canonical(ctx, el); err != nil {
		return err
	}
	point, _ := json.Marshal(scanPoint{end, cut.ExecutionHead.Hash()})
	if err = change.Set(firstCursor, point, nil); err != nil {
		return err
	}
	return change.Commit(pebble.Sync)
}

// Retain first authentication separately from subsequent proofs for the same root.
func retainFirstProof(ctx context.Context, el *ethclient.Client, db *pebble.DB, change *pebble.Batch, stores [2]publication.Store, at common.Hash, log types.Log) error {
	if log.Removed || len(log.Topics) != 3 {
		return errors.New("inconsistent first proof event")
	}
	vals, err := proofEventData.Unpack(log.Data)
	if err != nil {
		return err
	}
	proof := vals[0].([]byte)
	id, digest := log.Topics[1], log.Topics[2]
	if _, err = bridge.DecodeRootProof(proof); err != nil || crypto.Keccak256Hash(proof) != digest {
		return errors.New("invalid first proof bytes")
	}
	input := append(crypto.Keccak256([]byte("authenticatedRoots(bytes32)"))[:4], id[:]...)
	var state hexutil.Bytes
	if err = el.Client().CallContext(ctx, &state, "eth_call", map[string]any{"to": log.Address, "data": hexutil.Bytes(input)}, rpc.BlockNumberOrHashWithHash(at, true)); err != nil {
		return err
	}
	if !bytes.Equal(state, append(common.LeftPadBytes([]byte{1}, 32), digest[:]...)) {
		return errors.New("first proof differs from canonical cache")
	}
	// A replica may accept a PUT even when its response never reaches us.
	if err = db.Set([]byte("first-bytes/"+digest.Hex()), proof, pebble.Sync); err != nil {
		return err
	}
	if err = replicateFirstProof(ctx, stores, digest, proof); err != nil {
		return err
	}
	if err = change.Set([]byte("first/"+id.Hex()), append(log.BlockHash.Bytes(), digest[:]...), nil); err != nil {
		return err
	}
	return nil
}

var firstCursor = []byte("first-cursor")

func canonicalCursor(ctx context.Context, el *ethclient.Client, db *pebble.DB, key []byte, end uint64) (bool, uint64, error) {
	raw, closer, err := db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	var point scanPoint
	err = json.Unmarshal(raw, &point)
	_ = closer.Close()
	if err != nil || point.Number > end {
		return false, 0, err
	}
	h, err := el.HeaderByNumber(ctx, new(big.Int).SetUint64(point.Number))
	if err != nil {
		return false, 0, err
	}
	return h.Hash() == point.Hash, point.Number, nil
}

func liveGuard(ctx context.Context, db *pebble.DB, cut l1sync.CanonicalSettlement, el *ethclient.Client) func() error {
	return func() error {
		if err := checkConflict(db); err != nil {
			return err
		}
		return cut.Current(ctx, el)
	}
}
