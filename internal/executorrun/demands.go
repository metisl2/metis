package executorrun

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

type readyEvidence struct {
	AcceptedID, Checkpoint common.Hash
	Height                 uint64 `json:"height,string"`
}

// Consume only pending T21 notifications. A durable cursor per source domain
// visits every still-required closed epoch when an Accepted spans several epochs.
func stageDemands(ctx context.Context, c proofConfig, image *genesis.Image, index *indexer.Index, ledger *pebble.DB) error {
	dir := filepath.Join(c.EvidenceWork, "executor-demands")
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, f.Name())
		d, err := jsonfile.Read[readyEvidence](path)
		if err == nil && f.Name() != d.AcceptedID.Hex()+"."+d.Checkpoint.Hex()+".json" {
			err = errors.New("invalid finality notification identity")
		}
		if err == nil {
			jobCtx, cancel := context.WithTimeout(ctx, c.workTimeout)
			err = stageDemand(jobCtx, c, image, index, ledger, d)
			cancel()
		}
		if err == nil {
			err = os.Remove(path)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("T21 %s: %w", f.Name(), err))
		}
	}
	return errors.Join(failures...)
}
func stageDemand(ctx context.Context, c proofConfig, image *genesis.Image, index *indexer.Index, ledger *pebble.DB, d readyEvidence) error {
	post, err := verifyDemandPostAnchor(c.EvidenceWork, image, d)
	if err != nil {
		return err
	}
	route, err := jsonfile.Read[publicationRoute](filepath.Join(c.EvidenceWork, "route.json"))
	if err != nil {
		return err
	}
	if _, err := route.registeredAnchor(ctx, d.Checkpoint, image.SourceAuthority(), registrationWait); err != nil {
		return err
	}
	s, err := demandSnapshot(ctx, c, image, index, post)
	if err != nil {
		return err
	}
	active, _, ok := image.OutboxProfile(s.Head.E)
	if !ok || !s.Checkpoint.Present {
		return nil
	}
	domains := []bridge.SourceDomain{active}
	initial, _, ok := image.OutboxProfile(0)
	if ok && initial.OutboxInstanceId != active.OutboxInstanceId {
		domains = append(domains, initial)
	}
	approved, _ := image.AcceptedRoute()
	dispatcher, _ := image.RefundDispatchers()
	client, err := ethclient.DialContext(ctx, route.Execution)
	if err != nil {
		return err
	}
	defer client.Close()
	bundle := demandBundle{
		notification: d, accepted: post, route: route, approved: approved, dispatcher: dispatcher.Proxy.Account, client: client,
	}
	for _, domain := range domains {
		if err := stageEpochs(ctx, c, index, ledger, &bundle, domain, domain.OutboxInstanceId == active.OutboxInstanceId); err != nil {
			return err
		}
	}
	return nil
}

type demandBundle struct {
	notification readyEvidence
	accepted     checkpoint.VerifiedAccepted
	route        publicationRoute
	approved     checkpoint.AcceptedRoute
	dispatcher   common.Address
	client       *ethclient.Client

	l1         contractView
	auth       publication.Authentication
	record     []byte
	outbox     common.Address
	outboxCode common.Hash
}

func (b *demandBundle) prepare(ctx context.Context, work string) error {
	if b.record != nil {
		return nil
	}
	header, err := b.client.HeaderByNumber(ctx, nil)
	if err != nil {
		return err
	}
	b.l1 = contractView{b.client.Client(), header.Hash()}
	d := b.notification
	height := common.LeftPadBytes(binary.BigEndian.AppendUint64(nil, d.Height), common.HashLength)
	raw, err := b.l1.call(ctx, b.approved.Address, "readAcceptedRecord(uint64)", height)
	if err != nil {
		return err
	}
	record := b.accepted.RecordABI(b.approved.SettlementProfile)
	if !bytes.Equal(raw, append(bytes.Clone(record), d.AcceptedID[:]...)) {
		return errors.New("live settlement record differs from authenticated Accepted")
	}
	result, err := jsonfile.Read[struct{ PublicValues, Proof hexutil.Bytes }](filepath.Join(work, "accepted-finality", d.AcceptedID.Hex()+"."+d.Checkpoint.Hex()+".result.json"))
	if err != nil {
		return err
	}
	b.auth = publication.Authentication{Height: d.Height, Accepted: d.AcceptedID, Checkpoint: d.Checkpoint,
		PublicValues: result.PublicValues, Proof: result.Proof}
	if err := b.l1.verifyFinality(ctx, b.route.FinalityVerifier, b.approved, b.auth); err != nil {
		return err
	}
	b.record = record
	return nil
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
	next, err := epochCursor(ledger, key)
	if err != nil {
		return err
	}
	last, _, err := index.DomainAt(id, d.Height)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if active && (last.RootGlobalCount != b.accepted.Outbox.Count || last.Root != b.accepted.Outbox.Root) {
		return errors.New("indexed epoch tip differs from Accepted Outbox")
	}
	stage := filepath.Join(c.EvidenceWork, "executor-objects")
	for epoch := next; epoch <= last.Epoch; epoch++ {
		r, _, err := index.EpochAt(id, epoch, d.Height)
		if err != nil {
			return err
		}
		if err := b.prepare(ctx, c.EvidenceWork); err != nil {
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
		if !final {
			break
		}
		if err = ledger.Set(key, binary.BigEndian.AppendUint64(nil, epoch+1), pebble.Sync); err != nil {
			return err
		}
	}
	return nil
}

func (b *demandBundle) openHistorical(ctx context.Context, c proofConfig, root bridge.RootIdentity, count uint64, sealed bool) (publication.OutboxOpening, error) {
	if b.outbox == (common.Address{}) {
		var err error
		b.outbox, b.outboxCode, err = b.l1.outbox(ctx, b.dispatcher)
		if err != nil {
			return publication.OutboxOpening{}, err
		}
	}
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
			opened, err = verifyOutboxOpening(b.accepted.ExecutionRoot, b.outbox, b.outboxCode, root, opening)
			if err == nil && opened == count {
				return opening, nil
			}
			if err == nil {
				err = errors.New("historical Outbox count differs from indexed history")
			}
		}
		failures = append(failures, err)
	}
	return publication.OutboxOpening{}, fmt.Errorf("historical Outbox opening unavailable: %w", errors.Join(append(failures, errors.New("no authenticated source opening"))...))
}

func loadOutboxOpening(ctx context.Context, endpoint string, outbox common.Address, keys [2]common.Hash, at rpc.BlockNumberOrHash) (publication.OutboxOpening, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	el, err := rpc.DialContext(ctx, endpoint)
	if err != nil {
		return publication.OutboxOpening{}, err
	}
	defer el.Close()
	var proof checkpoint.AccountOpening
	if err := el.CallContext(ctx, &proof, "eth_getProof", outbox, keys, at); err != nil {
		return publication.OutboxOpening{}, err
	}
	opening := publication.OutboxOpening{Account: proofBytes(proof.AccountProof)}
	for _, word := range proof.StorageProof {
		switch word.Key {
		case keys[0]:
			opening.Count = proofBytes(word.Proof)
		case keys[1]:
			opening.Root = proofBytes(word.Proof)
		}
	}
	return opening, nil
}

func proofBytes(nodes []hexutil.Bytes) [][]byte {
	out := make([][]byte, len(nodes))
	for i, n := range nodes {
		out[i] = n
	}
	return out
}

func demandSnapshot(ctx context.Context, c proofConfig, image *genesis.Image, index *indexer.Index, accepted checkpoint.VerifiedAccepted) (indexer.Snapshot, error) {
	s, err := index.At(accepted.H)
	if err == nil {
		return s, s.MatchAccepted(accepted)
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
	var empty checkpoint.VerifiedAccepted
	route, ok := image.AcceptedRoute()
	if !ok {
		return empty, errors.New("no approved Genesis settlement route")
	}
	dir := filepath.Join(work, "accepted-finality")
	reg, err := jsonfile.Read[checkpoint.Registration](filepath.Join(dir, d.Checkpoint.Hex()+".registration.json"))
	if err != nil {
		return empty, err
	}
	auth := image.SourceAuthority()
	anchor, err := reg.Anchor(d.Checkpoint, auth.GloasEpoch, auth.Preset)
	if err != nil {
		return empty, err
	}
	proof, err := jsonfile.Read[checkpoint.AcceptedEvidence](filepath.Join(dir, d.AcceptedID.Hex()+"."+d.Checkpoint.Hex()+".evidence.json"))
	if err != nil {
		return empty, err
	}
	if proof.Height != d.Height {
		return empty, errors.New("notification height differs from Accepted evidence")
	}
	return anchor.VerifyAccepted(route, d.AcceptedID, proof)
}
