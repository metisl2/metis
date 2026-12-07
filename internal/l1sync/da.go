package l1sync

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

const (
	publicationIncomplete = "publicationIncomplete"
	dataUnavailable       = "dataUnavailable"
	validationFailed      = "validationFailed"
)

type verifiedBatch struct {
	Head protocol.Head
	daEvidence
}

type daEvidence struct {
	BatchID      common.Hash
	Registration l1Event
	Publications []l1Event
}

// PollDA synchronizes official availability without installing or rolling back
// any L2 records. One caller owns the DA cursor and any pending batch.
func (s *Sync) PollDA(ctx context.Context) error {
	finalized, err := s.finalizedAnchor()
	if err != nil {
		return err
	}
	left, err := openExecution(ctx, s.primary)
	if err != nil {
		return err
	}
	defer left.Close()
	right, err := openExecution(ctx, s.independent)
	if err != nil {
		return err
	}
	defer right.Close()
	header, err := s.prepareDAView(ctx, left, right, finalized)
	if err != nil {
		return err
	}
	safe := point(header)
	if safe != s.daView && safe.Number >= s.route.FromBlock {
		if err := s.route.verify(ctx, left, header, s.node.History().Records().GenesisHead()); err != nil {
			return err
		}
	}
	if err := s.scan.seed(finalized); err != nil {
		return err
	}
	if err := s.scan.rewind(ctx, s.route, safe, left, right); err != nil {
		return err
	}
	if err := s.scan.through(ctx, left, s.route, safe); err != nil {
		return err
	}
	now := time.Now()
	if s.daRetention > 0 && s.pendingDA.seen.Before(now.Add(-s.daRetention)) {
		s.pendingDA.batch, s.pendingDA.records = common.Hash{}, nil
	}
	logs := l1LogReader{left, make(map[common.Hash]executionBlock)}
	head, next, lineage, deriveErr := s.derive(ctx, logs, safe)
	if ctx.Err() != nil || errors.Is(deriveErr, consensus.ErrSafetyHalt) {
		return errors.Join(ctx.Err(), deriveErr)
	}
	if err := s.confirmDAView(ctx, left, right, finalized, safe, lineage); err != nil {
		return err
	}
	progress := &protocol.DARecovery{SafeView: safe.Hash, Next: next}
	if head != nil {
		progress.Height = head.H
	}
	if err := s.scan.retain(s.route, l1Point{finalized.Number, finalized.Execution}, lineage, now, s.daRetention); err != nil {
		return err
	}
	return errors.Join(deriveErr, s.setDA(safe, head, progress))
}

func (s *Sync) prepareDAView(ctx context.Context, left, right *ethclient.Client, finalized l1source.Anchor) (*types.Header, error) {
	if !zeroPoint(s.daView) {
		current, err := canonicalOn(ctx, s.daView, left, right)
		if err != nil && !errors.Is(err, ethereum.NotFound) {
			return nil, err
		}
		if !current && err == nil {
			if err := s.invalidateDA(); err != nil {
				return nil, err
			}
		}
	}
	header, err := s.safeHead(ctx, left, right, finalized)
	if err != nil {
		return nil, err
	}
	safe := point(header)
	reuse, err := continuesView(ctx, s.daView, safe, left, right)
	if err != nil {
		return nil, err
	}
	if !reuse {
		if err := s.rewindDA(ctx, safe, l1Point{finalized.Number, finalized.Execution}, left, right); err != nil {
			return nil, err
		}
	}
	return header, nil
}

func (s *Sync) confirmDAView(ctx context.Context, left, right *ethclient.Client, finalized l1source.Anchor, safe l1Point, lineage []verifiedBatch) error {
	latest, err := s.safeHead(ctx, left, right, finalized)
	if err != nil {
		return err
	}
	if !zeroPoint(s.daView) {
		reuse, err := continuesView(ctx, s.daView, point(latest), left, right)
		if err != nil {
			return err
		}
		if !reuse {
			return errors.Join(l1source.ErrReferencePending, s.invalidateDA())
		}
	}
	if err := checkDALineage(ctx, lineage, safe, left, right); err != nil {
		return err
	}
	ok, err := canonicalOn(ctx, safe, left, right)
	if err != nil {
		return err
	}
	if !ok || latest.Number.Uint64() < safe.Number {
		return errors.Join(l1source.ErrReferencePending, s.invalidateDA())
	}
	return nil
}

func checkDALineage(ctx context.Context, lineage []verifiedBatch, safe l1Point, refs ...*ethclient.Client) error {
	confirmed := make(map[l1Point]bool)
	for _, batch := range lineage {
		ok, err := coveredAt(ctx, batch, safe.Number, confirmed, refs...)
		if err != nil {
			return err
		}
		if !ok {
			return l1source.ErrReferencePending
		}
	}
	return nil
}

// rewindDA preserves the consecutive batches whose official L1 coverage still
// belongs to both references and is at or below the new common Safe view.
func (s *Sync) rewindDA(ctx context.Context, safe, finalized l1Point, left, right *ethclient.Client) error {
	if err := s.invalidateDA(); err != nil {
		return err
	}
	cursor := s.scan.cursor
	if err := s.checkDAPrefix(ctx, cursor, finalized, left, right); err != nil {
		return err
	}
	confirmed := make(map[l1Point]bool)
	keep := 0
	for _, b := range cursor.Tentative {
		ok, err := coveredAt(ctx, b, safe.Number, confirmed, left, right)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		keep++
	}
	if keep < len(cursor.Tentative) {
		cursor.Tentative = cursor.Tentative[:keep]
		if err := s.scan.save(cursor, nil); err != nil {
			return err
		}
	}
	if head := cursor.head(); head != nil {
		local, err := s.node.History().Records().InstalledHeadAt(head.H)
		if err != nil || local != *head {
			return errors.Join(err, errors.New("saved DA prefix differs from installed history"))
		}
	}
	return nil
}

func (s *Sync) checkDAPrefix(ctx context.Context, cursor daCursor, finalized l1Point, refs ...*ethclient.Client) error {
	for _, anchor := range []l1Point{cursor.Origin, cursor.Floor, cursor.PrefixAt} {
		if zeroPoint(anchor) {
			continue
		}
		if anchor.Number > finalized.Number {
			return l1source.ErrReferencePending
		}
		ok, err := canonicalOn(ctx, anchor, refs...)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("saved DA anchor differs from authenticated L1 history")
		}
	}
	return nil
}

func coveredAt(ctx context.Context, b verifiedBatch, safe uint64, confirmed map[l1Point]bool, refs ...*ethclient.Client) (bool, error) {
	for _, event := range append([]l1Event{b.Registration}, b.Publications...) {
		dependency := event.l1Point
		if dependency.Number > safe {
			return false, nil
		}
		if confirmed[dependency] {
			continue
		}
		ok, err := canonicalOn(ctx, dependency, refs...)
		if err != nil || !ok {
			return false, err
		}
		confirmed[dependency] = true
	}
	return true, nil
}

func (s *Sync) setDA(at l1Point, head *protocol.Head, progress *protocol.DARecovery) error {
	if err := s.publish(func(v *protocol.SettlementView) {
		v.SafeView, v.StrictDASafe, v.OfficialDARecovery = at.Hash, head, progress
	}); err != nil {
		return err
	}
	s.daView = at
	return nil
}

func (s *Sync) derive(ctx context.Context, logs l1LogReader, safe l1Point) (*protocol.Head, protocol.DABlocker, []verifiedBatch, error) {
	items := s.scan.items
	sorted := make([]*batch, 0, len(items))
	for _, b := range items {
		sorted = append(sorted, b)
	}
	var lineage []verifiedBatch
	var blocked []protocol.DABlocker
	var unavailable error
	slices.SortFunc(sorted, compareBatches)
	head := s.scan.cursor.head()
	next := protocol.DABlocker{Height: 1}
	if head != nil {
		next.Height = head.H + 1
	}
	for _, b := range sorted {
		m := b.manifest
		if m.StartHeight > next.Height {
			break
		}
		if m.EndHeight < next.Height {
			continue
		}
		candidate := protocol.DABlocker{Height: next.Height, BatchID: &b.id, StartHeight: m.StartHeight, EndHeight: m.EndHeight}
		verified, failure, err := s.verifyBatch(ctx, logs, safe, b, candidate)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, consensus.ErrSafetyHalt) {
				return nil, protocol.DABlocker{}, nil, invalidBatch(b.id, err)
			}
			if unavailable == nil {
				unavailable = invalidBatch(b.id, err)
			}
			failure.Reason = dataUnavailable
		}
		if verified != nil {
			head, next = &verified.Head, protocol.DABlocker{Height: verified.Head.H + 1}
			lineage = append(lineage, *verified)
		} else {
			blocked = append(blocked, failure)
		}
	}
	return head, describeBlocker(next, blocked), lineage, unavailable
}

func compareBatches(a, b *batch) int {
	if c := cmp.Compare(a.manifest.StartHeight, b.manifest.StartHeight); c != 0 {
		return c
	}
	if c := cmp.Compare(b.manifest.EndHeight, a.manifest.EndHeight); c != 0 {
		return c
	}
	return bytes.Compare(a.id[:], b.id[:])
}
func describeBlocker(next protocol.DABlocker, blocked []protocol.DABlocker) protocol.DABlocker {
	for _, failure := range blocked {
		if failure.StartHeight <= next.Height && failure.EndHeight >= next.Height &&
			(next.BatchID == nil || blockerRank(failure.Reason) > blockerRank(next.Reason)) {
			failure.Height = next.Height
			next = failure
		}
	}
	return next
}

func blockerRank(reason string) int {
	switch reason {
	case publicationIncomplete:
		return 0
	case dataUnavailable, validationFailed:
		return 1
	default:
		return 2 // complete carriers waiting for P2P
	}
}

func (s *Sync) verifyBatch(ctx context.Context, logs l1LogReader, safe l1Point, b *batch, pending protocol.DABlocker) (*verifiedBatch, protocol.DABlocker, error) {
	coverage, err := b.coverage(ctx, s, logs, safe)
	if err != nil {
		return nil, pending, err
	}
	if coverage.copies == nil {
		pending.Reason, pending.BlobIndex = publicationIncomplete, coverage.missing
		return nil, pending, nil
	}
	m := b.manifest
	records, pending := s.recoverBatch(ctx, b, coverage, pending)
	if records == nil {
		return nil, pending, ctx.Err()
	}
	end, status, err := s.verifyInstalledBatch(ctx, m, records)
	if err != nil {
		return nil, pending, err
	}
	switch status {
	case batchWaiting:
		if s.pendingDA.batch != b.id {
			s.pendingDA.batch, s.pendingDA.records, s.pendingDA.seen = b.id, records, time.Now()
		}
		return nil, pending, nil
	case batchInvalid:
		pending.Reason = validationFailed
		return nil, pending, nil
	}
	if s.pendingDA.batch == b.id {
		s.pendingDA.batch, s.pendingDA.records = common.Hash{}, nil
	}
	proof := daEvidence{BatchID: b.id, Registration: eventPoint(b.registration), Publications: coverage.events}
	return &verifiedBatch{Head: end, daEvidence: proof}, pending, nil
}

func (s *Sync) recoverBatch(ctx context.Context, b *batch, coverage batchCoverage, pending protocol.DABlocker) ([][]byte, protocol.DABlocker) {
	if s.pendingDA.batch == b.id {
		return s.pendingDA.records, pending
	}
	m := b.manifest
	blobs := make([]kzg4844.Blob, len(coverage.copies))
	for i, refs := range coverage.copies {
		var reason string
		blobs[i], reason = s.blob(ctx, b.id, i, m.BlobVersionedHashes[i], refs)
		if reason != "" {
			index := uint32(i) // bounded by MaxBatchBlobs
			pending.Reason, pending.BlobIndex = reason, &index
			return nil, pending
		}
	}
	records, err := da.RecoverBatch(m, blobs, s.domain)
	if err != nil {
		pending.Reason = validationFailed
	}
	return records, pending
}

type batchStatus int

const (
	batchVerified batchStatus = iota
	batchWaiting
	batchInvalid
)

func (s *Sync) verifyInstalledBatch(ctx context.Context, m da.BatchManifest, records [][]byte) (protocol.Head, batchStatus, error) {
	history, release := s.openHistory()
	parent, _ := history.Records().InstalledHeadAt(m.StartHeight - 1)
	for i, raw := range records {
		if err := ctx.Err(); err != nil {
			release()
			return protocol.Head{}, batchWaiting, err
		}
		h := m.StartHeight + uint64(i)
		if h > history.Head().H || parent.BlockID == (common.Hash{}) {
			release()
			return protocol.Head{}, batchWaiting, nil
		}
		if _, err := history.VerifyInstalledRecord(h, raw); err != nil {
			release()
			conflict := s.node.ObserveSettlementRecord(h, raw)
			if errors.Is(conflict, consensus.ErrSafetyHalt) {
				return protocol.Head{}, batchInvalid, conflict
			}
			return protocol.Head{}, batchInvalid, nil
		}
	}
	end, err := history.Records().InstalledHeadAt(m.EndHeight)
	release()
	if err != nil {
		return protocol.Head{}, batchWaiting, err
	}
	if parent.BlockID != m.ParentBlockID || end.BlockID != m.LastBlockID {
		return protocol.Head{}, batchInvalid, nil
	}
	return end, batchVerified, nil
}

func (s *Sync) blob(ctx context.Context, id common.Hash, index int, expected common.Hash, publications []publication) (kzg4844.Blob, string) {
	var blob kzg4844.Blob
	invalid := false
	for _, publication := range publications {
		for _, ref := range []l1source.Reference{s.primary, s.independent} {
			position := publication.offset + index - int(publication.start)
			data, err := ref.SettlementBlob(ctx, s.authority, publication.header, position)
			if err != nil {
				invalid = invalid || errors.Is(err, l1source.ErrInvalidSettlementBlob)
				continue
			}
			if matchesBlob(&data, expected) {
				return data, ""
			}
			invalid = true
		}
	}
	for _, base := range s.route.Archives {
		url := fmt.Sprintf("%s/batches/%s/blobs/%d", strings.TrimRight(base, "/"), id.Hex(), index)
		data, err := archiveBlob(ctx, url)
		if err != nil {
			invalid = invalid || errors.Is(err, l1source.ErrInvalidSettlementBlob)
			continue
		}
		if matchesBlob(&data, expected) {
			return data, ""
		}
		invalid = true
	}
	if invalid {
		return blob, validationFailed
	}
	return blob, dataUnavailable
}

func matchesBlob(blob *kzg4844.Blob, want common.Hash) bool {
	commitment, err := kzg4844.BlobToCommitment(blob)
	return err == nil && kzg4844.CalcBlobHashV1(sha256.New(), &commitment) == want
}

func archiveBlob(ctx context.Context, url string) (kzg4844.Blob, error) {
	var blob kzg4844.Blob
	err := request(ctx, func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req) // #nosec G704 -- operator-configured Blob archive.
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("blob archive: %s", resp.Status)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(blob))+1))
		if err != nil {
			return err
		}
		if len(data) != len(blob) {
			return fmt.Errorf("%w: archive blob length differs", l1source.ErrInvalidSettlementBlob)
		}
		copy(blob[:], data)
		return nil
	})
	return blob, err
}
