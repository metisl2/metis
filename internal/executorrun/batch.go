package executorrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txmanager"
)

type batchMember struct {
	candidate
	raw    []byte
	commit bridge.Commitments
}

func (round *scanRound) tryBatch(ctx context.Context, jobs []candidate) (bool, error) {
	if round.rangeMethod.Sig != scheduler.ExecuteRangeSignature {
		return false, nil
	}
	frozen := round.pending.Intent.Messages
	if len(frozen) == 1 || len(frozen) == 0 && len(jobs) < 2 {
		return false, nil
	}
	permit := round.permission
	if len(frozen) > 1 {
		reserved, err := round.restoreBatch(ctx)
		if err != nil {
			return true, err
		}
		// Keep these rows together even if a member now waits.
		err = round.resumeBatch(ctx, permit, frozen, reserved)
		if retryableIO(err) && !errors.Is(ctx.Err(), context.Canceled) {
			return true, round.queue.RetryBatch(round.nonce, round.ioRetryAt(reserved[0].Due.Failures))
		}
		return true, err
	}
	return round.planBatch(ctx, permit, jobs)
}

// The original request retains the source positions even after a fee bump or cancellation.
func (round *scanRound) restoreBatch(ctx context.Context) ([]scheduler.Reservation, error) {
	if len(round.pending.Versions) == 0 {
		return nil, errors.New("missing original batch request")
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(round.pending.Versions[0].Unsigned); err != nil {
		return nil, err
	}
	parts, err := round.executionSegments(&tx)
	if err != nil {
		return nil, err
	}
	frozen := round.pending.Intent.Messages
	messages := make([]scheduler.Message, 0, len(frozen))
	for _, part := range parts {
		stream, ok := round.streams[part.domain]
		if !ok {
			return nil, errors.New("frozen batch source unavailable")
		}
		for _, raw := range part.envelopes {
			env, ids, err := bridge.DecodeAppended(stream.source, raw)
			if err != nil {
				return nil, err
			}
			if len(messages) >= len(frozen) || ids.MessageID != frozen[len(messages)] || env.SourceNonce >= stream.root.RootGlobalCount {
				return nil, errors.New("journal batch differs from frozen intent or source")
			}
			messages = append(messages, scheduler.Message{Envelope: env, ID: ids.MessageID})
		}
	}
	if len(messages) != len(frozen) {
		return nil, errors.New("incomplete journal batch")
	}
	return round.restoreMessages(ctx, messages)
}

// Both manual and automatic recovery must settle displaced rows, including
// rows that have not reached their retry deadline or discovery page.
func (round *scanRound) restoreMessages(ctx context.Context, messages []scheduler.Message) ([]scheduler.Reservation, error) {
	rows := make([]scheduler.Reservation, len(messages))
	for i, msg := range messages {
		rows[i] = scheduler.Reservation{Domain: msg.SourceDomain, Due: scheduler.Due{Nonce: msg.SourceNonce}}
	}
	if err := round.verifyProposals(round.queue, round.index, round.nonce, rows, messageIDs(messages)); err != nil {
		return nil, err
	}
	resolve := func(i int, old scheduler.Due) (*scheduler.Settlement, error) {
		msg := messages[i]
		r, err := round.binding(old, msg.ID)
		if err != nil || r == nil {
			return nil, err
		}
		if r.Included == nil {
			return nil, txmanager.ErrBusy
		}
		return round.messageSettlement(ctx, *old.TransactionNonce, *r, msg.Envelope, msg.ID)
	}
	return rows, round.queue.RestoreBatch(rows, round.now, round.nonce, resolve)
}

func (round *scanRound) planBatch(ctx context.Context, permit scheduler.Permission, jobs []candidate) (bool, error) {
	limit := uint64(scheduler.MaxBatchMessages)
	if permit.MaxMessages != 0 {
		limit = min(limit, permit.MaxMessages)
	}
	if limit < 2 {
		return false, nil
	}
	// Leave time for independent single-message attempts if speculative batch
	// preparation stalls on one member. A reserved submission uses the full cycle.
	check := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		check, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
		defer cancel()
	}
	members, err := round.readyBatch(check, jobs, limit)
	if err != nil {
		return false, err
	}
	for width := len(members); width >= 2; width = (width + 1) / 2 {
		data, err := round.batchData(check, members[:width])
		if errors.Is(err, errWaiting) && !retryableIO(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if data == nil {
			return false, nil
		}
		sent, err := round.submitBatch(ctx, check, permit, members[:width], data)
		if err != nil || sent {
			return sent, err
		}
	}
	return false, nil
}

func (round *scanRound) resumeBatch(ctx context.Context, permit scheduler.Permission, frozen []common.Hash, reserved []scheduler.Reservation) error {
	if !reserved[0].Due.ReadyAt(round.now) || permit.MaxMessages != 0 && uint64(len(frozen)) > permit.MaxMessages {
		return nil
	}
	jobs := make([]candidate, 0, len(reserved))
	for _, entry := range reserved {
		job, ok := round.streams[entry.Domain]
		if !ok {
			return errors.New("frozen batch source unavailable")
		}
		job.item = entry.Due
		jobs = append(jobs, job)
	}
	members, err := round.readyBatch(ctx, jobs, uint64(len(jobs)))
	if err != nil || len(members) != len(frozen) {
		return err
	}
	for i, m := range members {
		if m.commit.MessageID != frozen[i] {
			return errors.New("reserved queue rows differ from frozen intent")
		}
	}
	_, err = round.submitBatch(ctx, ctx, permit, members, nil)
	return err
}

func (round *scanRound) readyBatch(ctx context.Context, jobs []candidate, limit uint64) ([]batchMember, error) {
	members := make([]batchMember, 0, min(uint64(len(jobs)), limit))
	for i, job := range jobs {
		raw, err := round.index.Envelope(job.root.SourceDomain, job.item.Nonce)
		if err != nil {
			return nil, err
		}
		env, commit, err := bridge.DecodeAppended(job.source, raw)
		if err != nil {
			return nil, err
		}
		if env.SourceNonce != job.item.Nonce {
			return nil, errors.New("indexed batch nonce mismatch")
		}
		message, _, err := scheduler.DecodeMessage(job.source, raw, env.SourceFee.ServiceGasUnits)
		if err != nil {
			return nil, err
		}
		err = round.indexedMessageReady(ctx, &jobs[i], message, commit.Leaf)
		// Keep the signed order on recovery. The dispatcher skips a terminal member.
		if job.item.TransactionNonce != nil && errors.Is(err, errTerminal) {
			err = nil
		}
		if errors.Is(err, errWaiting) && !retryableIO(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		members = append(members, batchMember{job, raw, commit})
		if uint64(len(members)) == limit {
			break
		}
	}
	return members, nil
}

func contiguous(a, b batchMember) bool {
	return a.root.SourceDomain == b.root.SourceDomain && b.item.Nonce > a.item.Nonce && b.item.Nonce-a.item.Nonce == 1 && a.item.Nonce/a.root.EpochCapacity == b.item.Nonce/b.root.EpochCapacity
}

func (round *scanRound) batchData(ctx context.Context, members []batchMember) ([]byte, error) {
	var batch scheduler.ExecutionBatch
	positions := make(map[bridge.RootIdentity]uint32)
	for i := 0; i < len(members); {
		end := i + 1
		for end < len(members) && contiguous(members[end-1], members[end]) {
			end++
		}
		if i == 0 && end == len(members) {
			return round.segmentCalldata(ctx, members)
		}
		if round.batchMethod.Sig != scheduler.ExecuteMessagesSignature {
			return nil, errWaiting
		}
		if len(batch.Ranges) == scheduler.MaxBatchRanges {
			return nil, errWaiting
		}
		root, part, err := round.buildSegment(ctx, members[i:end])
		if err != nil {
			return nil, err
		}
		index, ok := positions[root.Identity]
		if !ok {
			index = uint32(len(batch.Roots)) // #nosec G115 -- bounded by MaxBatchRanges
			positions[root.Identity] = index
			batch.Roots = append(batch.Roots, root)
		}
		part.RootIndex = index
		batch.Ranges = append(batch.Ranges, part)
		i = end
	}
	args, err := round.batchMethod.Inputs.Pack(batch)
	if err != nil {
		return nil, err
	}
	return append(round.batchMethod.ID[:4:4], args...), nil
}

func (round *scanRound) segmentCalldata(ctx context.Context, members []batchMember) ([]byte, error) {
	leaves := make([]common.Hash, len(members))
	raws := make([][]byte, len(members))
	for i, m := range members {
		raws[i], leaves[i] = m.raw, m.commit.Leaf
	}
	return round.calldata(ctx, members[0].candidate, raws, leaves)
}

func (round *scanRound) buildSegment(ctx context.Context, members []batchMember) (scheduler.RootInput, scheduler.MessageRange, error) {
	var root scheduler.RootInput
	var part scheduler.MessageRange
	part.StartNonce = members[0].item.Nonce
	leaves := make([]common.Hash, len(members))
	for i, m := range members {
		part.Envelopes = append(part.Envelopes, m.raw)
		leaves[i] = m.commit.Leaf
	}
	opening, err := round.openSegment(ctx, members[0].candidate, leaves)
	if err != nil {
		return root, part, err
	}
	root.Identity = opening.root
	if opening.proof.OriginIdentity != (common.Hash{}) {
		root.AuthenticationEvidence, err = round.method.Inputs[1:2].Pack(opening.proof)
		if err != nil {
			return root, part, err
		}
	}
	for _, node := range opening.aux {
		part.AuxiliaryHashes = append(part.AuxiliaryHashes, node)
	}
	return root, part, nil
}

func (round *scanRound) submitBatch(ctx, check context.Context, p scheduler.Permission, members []batchMember, data []byte) (bool, error) {
	ids := make([]common.Hash, len(members))
	marks := make([]scheduler.Reservation, len(members))
	for i, m := range members {
		ids[i] = m.commit.MessageID
		marks[i] = scheduler.Reservation{Domain: m.root.SourceDomain, Due: m.item}
	}
	calldata := func() ([]byte, error) {
		if data != nil {
			return data, nil
		}
		return round.batchData(check, members)
	}
	tx, err := round.executionTx(ctx, round.manager, round.view, round.nonce, p, calldata, ids, round.recovery == txmanager.Replace)
	if errors.Is(err, txmanager.ErrFeeCap) && len(round.pending.Versions) == 0 {
		// A new batch has no journal owner to drive receipt pagination.
		return false, errors.Join(err, round.queue.Defer(marks, round.retry))
	}
	if errors.Is(err, txmanager.ErrBusy) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	call := scheduler.Prepared{To: round.cfg.Dispatcher, Data: tx.Data()}
	var messages []scheduler.Message
	if bytes.HasPrefix(tx.Data(), round.rangeMethod.ID) {
		messages, err = scheduler.DecodeRange(round.rangeMethod, members[0].source, round.cfg.Dispatcher, call)
	} else {
		messages, err = scheduler.DecodeBatch(round.batchMethod, round.sources(), round.cfg.Dispatcher, call)
	}
	if err != nil {
		return false, err
	}
	if !slices.Equal(ids, messageIDs(messages)) {
		return false, errors.New("batch member intents differ from selected source")
	}
	round.indexedMessages, round.indexedData = messages, tx.Data()
	intent := txmanager.Intent{Purpose: purpose, Profile: round.cfg.ProtocolProfile, Authorization: p.Authorization, Messages: ids}
	if tx, err = round.authorizeExecution(check, round.view, p, intent, tx); errors.Is(err, errWaiting) && !retryableIO(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	hash, err := round.submitReserved(ctx, marks, intent, tx)
	if hash != (common.Hash{}) {
		_, _ = fmt.Fprintf(round.out, "messages=%d transaction nonce=%d tx=%s\n", len(ids), round.nonce, hash)
	}
	return err == nil, err
}

// A Prepared transaction may take over an interrupted Indexed reservation.
// Match retained positions against the authenticated call. Before releasing
// other positions, verify their proposals against the local source index.
func (w *worker) verifyProposals(q *scheduler.Queue, x *indexer.Index, nonce uint64, rows []scheduler.Reservation, ids []common.Hash) error {
	stored, err := q.ReservedBatch(nonce)
	if err != nil {
		return err
	}
	for _, old := range stored {
		proposal := old.Due.ProposedMessage
		if proposal == (common.Hash{}) {
			continue
		}
		i := slices.IndexFunc(rows, func(row scheduler.Reservation) bool {
			return row.Domain == old.Domain && row.Due.Nonce == old.Due.Nonce
		})
		if i >= 0 {
			if proposal != ids[i] {
				return errQueueProposal
			}
			continue
		}
		if x == nil {
			x, err = indexer.OpenReadOnly(w.cfg.Indexed.Directory)
			if err != nil {
				return err
			}
			defer func() { _ = x.Close() }()
		}
		if err = w.verifyIndexedProposal(x, old); err != nil {
			return err
		}
	}
	return nil
}

func (w *worker) verifyIndexedProposal(x *indexer.Index, old scheduler.Reservation) error {
	for _, src := range w.sources() {
		d, err := src.Hash()
		if err != nil {
			return err
		}
		if d != old.Domain {
			continue
		}
		raw, err := x.Envelope(d, old.Due.Nonce)
		if err != nil {
			return err
		}
		env, id, err := bridge.DecodeAppended(src, raw)
		if err != nil {
			return err
		}
		if env.SourceNonce != old.Due.Nonce || id.MessageID != old.Due.ProposedMessage {
			return errQueueProposal
		}
		return nil
	}
	return errors.New("reserved source domain unavailable")
}

// Bind the selected queue rows to the nonce before an uncertain signing or broadcast response.
func (round *scanRound) submitReserved(ctx context.Context, marks []scheduler.Reservation, intent txmanager.Intent, tx *types.Transaction) (common.Hash, error) {
	revisit := round.now
	if marks[0].Due.TransactionNonce != nil {
		revisit = round.retry
	}
	if len(round.pending.Intent.Messages) <= 1 {
		if err := round.verifyProposals(round.queue, round.index, round.nonce, marks, intent.Messages); err != nil {
			return common.Hash{}, err
		}
	}
	if len(round.pending.Versions) == 0 {
		for i := range marks {
			marks[i].Due.ProposedMessage = intent.Messages[i]
		}
	}
	if err := round.queue.Reserve(marks, revisit, round.nonce); err != nil {
		return common.Hash{}, err
	}
	hash, err := round.manager.Submit(ctx, round.view, intent, tx, round.recovery == txmanager.Replace)
	if err == nil {
		round.budgetBlock = nil
	}
	failures := marks[0].Due.Failures
	if retryableIO(err) && !errors.Is(ctx.Err(), context.Canceled) {
		return common.Hash{}, round.queue.RetryBatch(round.nonce, round.ioRetryAt(failures))
	}
	if err == nil && failures > 0 {
		for i := range marks {
			marks[i].Due.Failures = 0
		}
		err = round.queue.Reserve(marks, revisit, round.nonce)
	}
	return hash, err
}
