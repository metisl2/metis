package executorrun

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

func nativeHeightKey(h uint64) []byte { return []byte(fmt.Sprintf("native-height/%020d", h)) }

type readyEvidence struct {
	AcceptedID, Checkpoint common.Hash
	Height                 uint64 `json:"height,string"`
}

// The file names locate candidates only. Authenticate each pair independently,
// then stage in endpoint order, including endpoints with no new messages.
func stageDemands(ctx context.Context, c proofConfig, image *genesis.Image, index *indexer.Index, ledger *pebble.DB) error {
	dir := filepath.Join(c.EvidenceWork, "accepted-finality")
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	type candidate struct {
		d    readyEvidence
		post checkpoint.VerifiedAccepted
		key  []byte
	}
	var pending []candidate
	var failures []error
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".evidence.json") {
			continue
		}
		parts := strings.Split(f.Name(), ".")
		var d readyEvidence
		if len(parts) != 4 || d.AcceptedID.UnmarshalText([]byte(parts[0])) != nil || d.Checkpoint.UnmarshalText([]byte(parts[1])) != nil {
			continue
		}
		key := []byte("native-staged/" + f.Name())
		if _, closer, e := ledger.Get(key); e == nil {
			_ = closer.Close()
			continue
		} else if !errors.Is(e, pebble.ErrNotFound) {
			return e
		}
		post, e := verifyDemandPostAnchor(c.EvidenceWork, image, d)
		if e != nil {
			failures = append(failures, fmt.Errorf("%s: %w", f.Name(), e))
			continue
		}
		d.Height = post.H
		heightKey := nativeHeightKey(post.H)
		old, closer, e := ledger.Get(heightKey)
		if e == nil {
			conflict := !bytes.Equal(old, d.AcceptedID[:])
			_ = closer.Close()
			if conflict {
				return stopPublication(ledger, string(key), fmt.Errorf("%w at H%d: different AcceptedIDs", l1source.ErrFinalityConflict, post.H))
			}
		} else if !errors.Is(e, pebble.ErrNotFound) {
			return e
		} else if e = ledger.Set(heightKey, d.AcceptedID[:], pebble.Sync); e != nil {
			return e
		}
		pending = append(pending, candidate{d, post, key})
	}
	slices.SortFunc(pending, func(a, b candidate) int { return cmp.Compare(a.post.H, b.post.H) })
	for _, job := range pending {
		jobCtx, cancel := context.WithTimeout(ctx, c.workTimeout)
		_, err := demandSnapshot(jobCtx, c, image, index, job.post)
		if err == nil {
			err = stageEndpoint(jobCtx, c, image, index, ledger, job.d, job.post, false)
		}
		cancel()
		if errors.Is(err, l1source.ErrFinalityConflict) {
			return stopPublication(ledger, string(job.key), err)
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if err = ledger.Set(job.key, job.d.AcceptedID[:], pebble.Sync); err != nil {
			return err
		}
	}
	return errors.Join(failures...)
}

func promotionKey(ref common.Hash) []byte { return []byte("promote/" + ref.Hex()) }

// A previous endpoint may already have staged this sealed epoch. Preserve
// each published RootRef as a separate job when native evidence arrives,
// even if the live PUT result was unknown. Publish reopens that evidence.
func promoteLive(db *pebble.DB) error {
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte("promote/"), UpperBound: []byte("promote0")})
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	for it.First(); it.Valid(); it.Next() {
		var intent liveIntent
		if err := json.Unmarshal(it.Value(), &intent); err != nil {
			return err
		}
		id, closer, err := db.Get(nativeHeightKey(intent.Task.Height))
		if errors.Is(err, pebble.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		match := bytes.Equal(id, intent.Accepted[:])
		_ = closer.Close()
		if !match {
			continue
		}
		if err := publication.Promote(db, intent.Task); err != nil {
			return err
		}
		if err := db.Delete(it.Key(), pebble.Sync); err != nil {
			return err
		}
	}
	return it.Error()
}

func stageEndpoint(ctx context.Context, c proofConfig, image *genesis.Image, index *indexer.Index, ledger *pebble.DB, d readyEvidence, post checkpoint.VerifiedAccepted, live bool) error {
	active, _, ok := image.OutboxProfile(post.E)
	if !ok || !post.Outbox.Present {
		return nil
	}
	domains := []bridge.SourceDomain{active}
	if initial, _, ok := image.OutboxProfile(0); ok && initial.OutboxInstanceId != active.OutboxInstanceId {
		domains = append(domains, initial)
	}
	approved, _ := image.AcceptedRoute()
	outbox := image.FrozenExecution().Outbox
	b := demandBundle{notification: d, accepted: post, auth: publication.Authentication{Height: post.H, Accepted: d.AcceptedID}, record: post.RecordABI(approved.SettlementProfile), outbox: outbox, outboxCode: image.CodeHashes()[outbox], live: live}
	var failures []error
	for _, domain := range domains {
		if err := stageEpochs(ctx, c, index, ledger, &b, domain, domain.OutboxInstanceId == active.OutboxInstanceId); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

type demandBundle struct {
	notification readyEvidence
	accepted     checkpoint.VerifiedAccepted
	auth         publication.Authentication
	record       []byte
	outbox       common.Address
	outboxCode   common.Hash
	live         bool
}

func epochCursor(ledger *pebble.DB, key []byte) (uint64, error) {
	next := uint64(0)
	b, close, err := ledger.Get(key)
	if err == nil {
		if len(b) != 8 {
			_ = close.Close()
			return 0, errors.New("invalid staged Epoch cursor")
		}
		next = binary.BigEndian.Uint64(b)
		_ = close.Close()
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return 0, err
	}
	return next, nil
}

func stageEpochs(ctx context.Context, c proofConfig, index *indexer.Index, ledger *pebble.DB, b *demandBundle, domain bridge.SourceDomain, active bool) error {
	id, err := domain.Hash()
	if err != nil {
		return err
	}
	d := b.notification
	key := publication.StagedEpochsKey(id)
	if b.live {
		key = []byte("live-staged/" + d.AcceptedID.Hex() + "/" + id.Hex())
	}
	next, err := epochCursor(ledger, key)
	if err != nil {
		return err
	}
	last, _, err := index.DomainAt(id, d.Height)
	if errors.Is(err, pebble.ErrNotFound) && (!active || b.accepted.Outbox.Count == 0) {
		return nil
	}
	if err != nil {
		return err
	}
	if active && (last.RootGlobalCount != b.accepted.Outbox.Count || last.Root != b.accepted.Outbox.Root) {
		return errors.New("indexed epoch tip differs from Accepted Outbox")
	}
	if b.live {
		covered, err := epochCursor(ledger, liveCoverageKey(imt.TreeID(last)))
		if err != nil {
			return err
		}
		next = max(next, covered)
	}
	stage := filepath.Join(c.EvidenceWork, "executor-objects")
	for epoch := next; epoch <= last.Epoch; epoch++ {
		r, _, err := index.EpochAt(id, epoch, d.Height)
		if err != nil {
			return err
		}
		a := b.auth
		sealed := epoch < last.Epoch
		if sealed || !active {
			a.Opening, err = b.openHistorical(ctx, c, r, last.RootGlobalCount, sealed)
			if err != nil {
				return err
			}
		}
		final := sealed || !active || r.EpochCount == r.EpochCapacity
		if err := a.Stage(r, b.record, stage, c.Inbox, final); err != nil {
			return err
		}
		if !final && !b.live {
			break
		}
		if err = ledger.Set(key, binary.BigEndian.AppendUint64(nil, epoch+1), pebble.Sync); err != nil {
			return err
		}
	}
	return nil
}

func (b *demandBundle) openHistorical(ctx context.Context, c proofConfig, root bridge.RootIdentity, count uint64, sealed bool) (bridge.OutboxOpening, error) {
	keys := [2]common.Hash{bridge.OutboxTreeSlot(root.SourceDomain)}
	keys[1] = bridge.OutboxRootSlot(keys[0], root.Epoch, sealed)
	at := rpc.BlockNumberOrHashWithHash(b.accepted.ExecutionHash, true)
	var failures []error
	for _, endpoint := range []string{c.RPC, c.ArchiveRPC} {
		if endpoint == "" {
			continue
		}
		opening, err := loadOutboxOpening(ctx, endpoint, b.outbox, keys, at)
		if err == nil {
			var opened uint64
			opened, err = bridge.VerifyOutboxOpening(b.accepted.ExecutionRoot, b.outbox, b.outboxCode, root, opening)
			if err == nil && opened == count {
				return opening, nil
			}
			if err == nil {
				err = errors.New("historical Outbox count differs from indexed history")
			}
		}
		failures = append(failures, err)
	}
	return bridge.OutboxOpening{}, fmt.Errorf("historical Outbox opening unavailable: %w", errors.Join(append(failures, errors.New("no authenticated source opening"))...))
}

func loadOutboxOpening(ctx context.Context, endpoint string, outbox common.Address, keys [2]common.Hash, at rpc.BlockNumberOrHash) (bridge.OutboxOpening, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	el, err := rpc.DialContext(ctx, endpoint)
	if err != nil {
		return bridge.OutboxOpening{}, err
	}
	defer el.Close()
	var proof checkpoint.AccountOpening
	if err := el.CallContext(ctx, &proof, "eth_getProof", outbox, keys, at); err != nil {
		return bridge.OutboxOpening{}, err
	}
	opening := bridge.OutboxOpening{Account: bridge.ABIByteSlices(proof.AccountProof)}
	for _, word := range proof.StorageProof {
		switch word.Key {
		case keys[0]:
			opening.Count = bridge.ABIByteSlices(word.Proof)
		case keys[1]:
			opening.Root = bridge.ABIByteSlices(word.Proof)
		}
	}
	return opening, nil
}

func demandSnapshot(ctx context.Context, c proofConfig, image *genesis.Image, index *indexer.Index, accepted checkpoint.VerifiedAccepted) (indexer.Snapshot, error) {
	s, err := index.At(accepted.H)
	if err == nil {
		return s, s.MatchFinalized(accepted)
	}
	if !errors.Is(err, pebble.ErrNotFound) {
		return s, err
	}
	if c.ArchiveRPC == "" {
		return s, errors.New("missing Archive for Accepted above indexed history")
	}
	archive, err := rpc.DialContext(ctx, c.ArchiveRPC)
	if err != nil {
		return s, err
	}
	defer archive.Close()
	return index.SyncAccepted(ctx, image, archive, accepted)
}

func verifyDemandPostAnchor(work string, image *genesis.Image, d readyEvidence) (checkpoint.VerifiedAccepted, error) {
	post, err := l1sync.NativeAccepted(filepath.Join(work, "route.json"), filepath.Join(work, "accepted-finality"), image, d.AcceptedID, d.Checkpoint)
	if err == nil && d.Height != 0 && post.H != d.Height {
		return post, errors.New("endpoint height differs from Accepted")
	}
	return post, err
}
