package executorrun

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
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
	dapublication "github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

func liveCycle(ctx context.Context, c proofConfig, image *genesis.Image, index *indexer.Index, db *pebble.DB, store publication.Store) error {
	if err := publication.CheckConflict(db); err != nil {
		return err
	}
	cut, err := settlementview.Read(ctx, filepath.Join(c.EvidenceWork, "route.json"), image)
	if err != nil {
		return err
	}
	el, err := ethclient.DialContext(ctx, cut.Execution)
	if err != nil {
		return err
	}
	defer el.Close()
	pub := publication.Publisher{Image: image, Index: index, Ledger: db, Store: store}
	return publishLiveView(ctx, c, pub, cut, el)
}

func publishLiveView(ctx context.Context, c proofConfig, pub publication.Publisher, cut settlementview.View, el *ethclient.Client) (result error) {
	live, err := pub.OpenLive(ctx, cut, el)
	if err != nil {
		return err
	}
	var faults []error
	// The monitor replaces the whole live status on each pass. Keep earlier
	// faults even if a later staging, task or ledger operation stops the pass.
	defer func() { result = errors.Join(append(faults, result)...) }()
	if err := collectFirstProofs(ctx, cut, el, pub.Image, pub.Ledger, pub.Store); err != nil {
		faults = append(faults, err)
	}
	if err := reconcileLive(ctx, cut, el, pub.Ledger, live); err != nil {
		if !errors.Is(err, publication.ErrLiveRepairPending) {
			return err
		}
		// Withdrawal completed. A newly installed tip may supply the
		// missing coverage. Keep reporting the fault until rechecked.
		faults = append(faults, err)
	}
	if cut.Accepted.H == 0 {
		return nil
	}
	// A live observation cannot authorize Archive catch-up.
	ready, err := installedForLive(pub.Index, cut.Accepted)
	if err != nil || !ready {
		return err
	}
	c.Inbox = filepath.Join(c.EvidenceWork, "executor-live", cut.AcceptedID.Hex())
	if err = publication.EnsureStagingDir(c.Inbox); err != nil {
		return err
	}
	d := readyEvidence{AcceptedID: cut.AcceptedID, Height: cut.Accepted.H}
	staged := stageEndpoint(ctx, c, pub.Image, pub.Index, pub.Ledger, d, cut.Accepted, true)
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
		if err = live.Publish(ctx, t); err != nil {
			faults = append(faults, err)
			complete = false
		} else if t.FinalEpoch {
			covered[t.Manifest.Tree] = max(covered[t.Manifest.Tree], t.Manifest.Epoch+1)
		}
	}
	// Only a fully published prefix can be reused at the next Accepted.
	if complete {
		for tree, next := range covered {
			if err := pub.Ledger.Set(liveCoverageKey(tree), binary.BigEndian.AppendUint64(nil, next), pebble.Sync); err != nil {
				return err
			}
		}
	}
	return nil
}

var liveCursor = []byte("live-cursor")

func liveCoverageKey(tree common.Hash) []byte { return append([]byte("live-covered/"), tree[:]...) }

func reconcileLive(ctx context.Context, cut settlementview.View, el *ethclient.Client, db *pebble.DB, live *publication.Live) error {
	// Accepted records on an extending branch are append-only. Pin each
	// observation before publishing so a crash cannot hide an orphaned PUT.
	end := cut.ExecutionHead.Number.Uint64()
	extends, _, err := canonicalCursor(ctx, el, db, liveCursor, end)
	if err != nil {
		return err
	}
	if extends {
		err = live.RetryRepairs(ctx)
	} else {
		// An interrupted rewind must still recheck the full branch, even
		// if the old head becomes canonical again before the restart.
		if err := db.Delete(liveCursor, pebble.Sync); err != nil {
			return err
		}
		err = live.Rewind(ctx)
	}
	if err != nil && !errors.Is(err, publication.ErrLiveRepairPending) {
		return err
	}
	// Pending predecessors are durable now. Pin the branch before
	// staging new epochs so an ordinary retry keeps that progress.
	pinErr := cut.Canonical(ctx, el)
	if pinErr == nil {
		point, _ := json.Marshal(scanPoint{end, cut.ExecutionHead.Hash()})
		pinErr = db.Set(liveCursor, point, pebble.Sync)
	}
	if pinErr != nil && err != nil {
		// Keep the diagnostic without advertising permission to proceed.
		return fmt.Errorf("%w\n%s", pinErr, err.Error())
	}
	return errors.Join(pinErr, err)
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

var proofEventData = func() abi.Arguments {
	b, _ := abi.NewType("bytes", "", nil)
	return abi.Arguments{{Type: b}}
}()

var firstTopic = crypto.Keccak256Hash([]byte("RootAuthenticated(uint64,bytes32,bytes)"))

type scanPoint struct {
	Number uint64
	Hash   common.Hash
}

// The complete tuple in the event covers internal calls and waiting messages.
// On reorg replay branch associations, retaining bytes by digest forever.
func collectFirstProofs(ctx context.Context, cut settlementview.View, el *ethclient.Client, image *genesis.Image, db *pebble.DB, store publication.Store) error {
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
	receiver, _ := image.RefundDispatchers()
	dispatcher := receiver.Account
	for from := start; from <= end; {
		to := from + min(end-from, dapublication.LogWindow-1)
		logs, err := el.FilterLogs(ctx, ethereum.FilterQuery{Addresses: []common.Address{dispatcher}, Topics: [][]common.Hash{{firstTopic}}, FromBlock: new(big.Int).SetUint64(from), ToBlock: new(big.Int).SetUint64(to)})
		if err != nil {
			return err
		}
		var checked common.Hash
		for _, log := range logs {
			if log.BlockHash != checked {
				if err := cut.VerifyDispatcher(ctx, el, image, log.BlockHash); err != nil {
					return err
				}
				checked = log.BlockHash
			}
			if err := retainFirstProof(ctx, el, db, change, store, image, cut.ExecutionHead.Hash(), log); err != nil {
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
func retainFirstProof(ctx context.Context, el *ethclient.Client, db *pebble.DB, change *pebble.Batch, store publication.Store, image *genesis.Image, at common.Hash, log types.Log) error {
	if log.Removed || len(log.Topics) != 3 {
		return errors.New("inconsistent first proof event")
	}
	vals, err := proofEventData.Unpack(log.Data)
	if err != nil {
		return err
	}
	proof := vals[0].([]byte)
	canonical, err := proofEventData.Pack(proof)
	count, root := log.Topics[1].Big(), log.Topics[2]
	if err != nil || !bytes.Equal(canonical, log.Data) || !count.IsUint64() || count.Sign() == 0 {
		return errors.New("invalid first proof event")
	}
	digest := crypto.Keccak256Hash(proof)
	if _, err = bridge.DecodeRootProof(proof); err != nil {
		return err
	}
	input := bridge.RootAuthenticationCall(count.Uint64(), root)

	var state hexutil.Bytes
	if err = el.Client().CallContext(ctx, &state, "eth_call", map[string]any{"to": log.Address, "data": hexutil.Bytes(input)}, rpc.BlockNumberOrHashWithHash(at, true)); err != nil {
		return err
	}
	authenticated, first, err := bridge.DecodeRootAuthentication(state)
	if err != nil {
		return err
	}
	if !authenticated || first != digest {
		return errors.New("first proof differs from canonical cache")
	}
	// The store may accept a PUT even when its response never reaches us.
	if err = db.Set([]byte("first-bytes/"+digest.Hex()), proof, pebble.Sync); err != nil {
		return err
	}
	if err = store.PublishFirstProof(ctx, digest, proof); err != nil {
		return err
	}
	d, capacity, _ := image.OutboxProfile()
	identity, err := bridge.NewRootIdentity(d, capacity, count.Uint64(), root)
	if err != nil {
		return err
	}
	id, err := identity.ID()
	if err != nil {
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
