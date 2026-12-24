package executorrun

import (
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
	raw      []byte
	id, leaf common.Hash
}

// Both batch methods encode canonical, word-aligned envelopes in bytes[].
// Each entry contributes its offset and length in addition to its contents.
func envelopeArrayBytes(raw []byte) uint64 {
	return uint64(len(raw)) + 2*common.HashLength
}

// Only speculative batches may drop members to fit the encoded transaction.
type batchByteExcess uint64

func (n batchByteExcess) Error() string {
	return fmt.Sprintf("candidate batch exceeds byte budget by %d bytes", n)
}

// The pool counts the entire priced transaction. A permission can impose a
// separate, tighter limit on dispatcher calldata, including its proofs.
func checkBatchBytes(tx *types.Transaction, calldataLimit uint64) error {
	var excess uint64
	if size := tx.Size(); size > unsignedTransactionLimit {
		excess = size - unsignedTransactionLimit
	}
	if size := uint64(len(tx.Data())); calldataLimit != 0 && size > calldataLimit {
		excess = max(excess, size-calldataLimit)
	}
	if excess != 0 {
		return batchByteExcess(excess)
	}
	return nil
}

// Indexed versions and their broadcast histories are append-only. A later
// failed operation must not hide an accepted attempt on an earlier version.
func broadcastCount(r txmanager.Record) int {
	n := 0
	for _, v := range r.Versions {
		n += len(v.History)
	}
	return n
}

func acceptedAfter(r txmanager.Record, skip int) bool {
	for _, v := range r.Versions {
		for _, attempt := range v.History {
			if skip > 0 {
				skip--
				continue
			}
			if attempt.Result == txmanager.Accepted || !v.LastSeen.Before(attempt.At) {
				return true
			}
		}
	}
	return false
}

func (round *scanRound) recoverPending(ctx context.Context, reserved []scheduler.Reservation) error {
	// Restoring a journal binding and importing receipts do not grant
	// permission to send from a disabled or unavailable source.
	for _, row := range reserved {
		stream, ok := round.streams[row.Domain]
		if !ok || row.Due.Nonce >= stream.root.RootGlobalCount {
			return errors.New("frozen batch source unavailable")
		}
	}
	if reserved[0].BlockedReason != "" && acceptedAfter(round.pending, reserved[0].BlockedAfter) {
		if err := round.queue.ClearSpendingBlock(round.nonce); err != nil {
			return err
		}
		reserved[0].BlockedReason, reserved[0].BlockedAfter = "", 0
	}
	round.budgetBlock = reserved[0].BlockedReason
	limit := round.permission.MaxMessages
	if round.observing || !reserved[0].Due.ReadyAt(round.now) || (limit != 0 && uint64(len(reserved)) > limit) {
		return nil
	}
	err := round.resumeBatch(ctx, reserved)
	switch {
	case retryableIO(err) && !errors.Is(ctx.Err(), context.Canceled):
		return round.queue.RetryBatch(round.nonce, round.ioRetryAt(reserved[0].Due.Failures))
	case errors.Is(err, txmanager.ErrFeeCap), errors.Is(err, txmanager.ErrBudget):
		// Persist the refusal and retry deadline together. A spending wait
		// is reported through telemetry without failing the scheduler.
		round.budgetBlock = txmanager.Reason(err)
		reserved[0].BlockedReason, reserved[0].BlockedAfter = round.budgetBlock, broadcastCount(round.pending)
		if errors.Is(err, errWaiting) {
			err = nil
		}
		return errors.Join(err, round.queue.Reserve(reserved, round.retry, round.nonce))
	case errors.Is(err, errWaiting):
		round.budgetBlock = ""
		reserved[0].BlockedReason, reserved[0].BlockedAfter = "", 0
		return round.queue.Reserve(reserved, round.retry, round.nonce)
	default:
		return err
	}
}

// The original request retains the source positions even after a fee bump or cancellation.
func (round *scanRound) restoreBatch(ctx context.Context) ([]scheduler.Reservation, error) {
	if len(round.pending.Versions) == 0 {
		return nil, errors.New("missing original batch request")
	}
	tx, err := round.pending.Versions[0].Request()
	if err != nil {
		return nil, err
	}
	frozen := round.pending.Intent.Messages
	envelopes, err := round.recordedEnvelopes(tx, frozen)
	if err != nil {
		return nil, err
	}
	messages := make([]bridge.Message, len(envelopes))
	for i, env := range envelopes {
		messages[i] = bridge.Message{Envelope: env, ID: frozen[i]}
	}
	return round.restoreMessages(ctx, messages)
}

// Both manual and automatic recovery must settle displaced rows, including
// rows that have not reached their retry deadline or discovery page.
func (round *scanRound) restoreMessages(ctx context.Context, messages []bridge.Message) ([]scheduler.Reservation, error) {
	rows := make([]scheduler.Reservation, len(messages))
	for i, msg := range messages {
		rows[i] = scheduler.Reservation{Domain: msg.SourceDomain, Due: scheduler.Due{Nonce: msg.SourceNonce}}
	}
	// Until nonce ownership is reconciled, check every proposal but leave
	// all bindings and retry deadlines untouched.
	if err := round.verifyProposals(round.queue, round.index, round.nonce, rows, messageIDs(messages)); err != nil || round.nonceBlocked {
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

func (round *scanRound) planBatch(ctx context.Context, jobs []candidate) (bool, error) {
	limit := uint64(len(jobs))
	if round.permission.MaxMessages != 0 {
		limit = min(limit, round.permission.MaxMessages)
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
	for len(members) >= 2 {
		half := (len(members) + 1) / 2
		data, err := round.batchData(check, members)
		if errors.Is(err, errWaiting) && !retryableIO(err) {
			members = members[:half]
			continue
		}
		if err != nil {
			return false, err
		}
		if data == nil {
			return false, nil
		}
		sent, err := round.submitBatch(ctx, check, members, data, nil)
		if excess, ok := errors.AsType[batchByteExcess](err); ok {
			// Dropping a range can also remove a large root proof. Try at
			// least the usual half before shrinking further, and re-encode
			// every shorter prefix with its own proof.
			for removed := uint64(0); len(members) > half && removed < uint64(excess); {
				last := len(members) - 1
				removed += envelopeArrayBytes(members[last].raw)
				members = members[:last]
			}
			continue
		}
		if err != nil || sent {
			return sent, err
		}
		members = members[:half]
	}
	return false, nil
}

func (round *scanRound) resumeBatch(ctx context.Context, reserved []scheduler.Reservation) error {
	frozen := round.pending.Intent.Messages
	jobs := make([]candidate, 0, len(reserved))
	for _, entry := range reserved {
		job := round.streams[entry.Domain]
		job.item = entry.Due
		jobs = append(jobs, job)
	}
	members, err := round.readyBatch(ctx, jobs, uint64(len(jobs)))
	if err != nil || round.recovery == txmanager.Wait {
		return err
	}
	if len(members) != len(frozen) {
		return errWaiting
	}
	for i, m := range members {
		if m.id != frozen[i] {
			return errors.New("reserved queue rows differ from frozen intent")
		}
	}
	_, err = round.submitBatch(ctx, ctx, members, nil, reserved)
	return err
}

func (round *scanRound) readyBatch(ctx context.Context, jobs []candidate, limit uint64) ([]batchMember, error) {
	var members []batchMember
	remaining := uint64(unsignedTransactionLimit)
	if n := round.permission.MaxCalldataBytes; n != 0 {
		remaining = min(remaining, n)
	}
	fresh := len(round.pending.Intent.Messages) == 0
	versions := round.pending.Versions
	signed := len(versions) > 0 && len(versions[len(versions)-1].Raw) != 0
	for i, job := range jobs {
		raw, err := round.index.Envelope(job.root.SourceDomain, job.item.Nonce)
		if err != nil {
			return nil, err
		}
		// Stop before another round of destination reads once even the
		// envelopes alone cannot fit. Skipped messages consume no bytes.
		if fresh && envelopeArrayBytes(raw) > remaining {
			break
		}
		message, leaf, err := bridge.DecodeMessage(job.source, raw)
		if err != nil {
			return nil, err
		}
		if message.SourceNonce != job.item.Nonce {
			return nil, errors.New("indexed batch nonce mismatch")
		}
		err = round.indexedMessageReady(ctx, &jobs[i], message, leaf)
		// Preserve the frozen order. Only an already signed version can
		// carry a disabled member, and it cannot be repriced.
		reserved := job.item.TransactionNonce != nil
		switch {
		case reserved && errors.Is(err, errTerminal):
			err = nil
		case reserved && signed && errors.Is(err, errDisabled):
			err = round.keepSigned(round.view, round.pending, round.permission)
			if err != nil || round.recovery == txmanager.Wait {
				return nil, err
			}
		}
		if errors.Is(err, errWaiting) && !retryableIO(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		members = append(members, batchMember{job, raw, message.ID, leaf})
		if fresh {
			remaining -= envelopeArrayBytes(raw)
		}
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
	var segments []bridge.Segment
	for i := 0; i < len(members); {
		end := i + 1
		for end < len(members) && contiguous(members[end-1], members[end]) {
			end++
		}
		if i == 0 && end == len(members) {
			return round.segmentCalldata(ctx, members)
		}
		if round.batchMethod.Sig != bridge.ExecuteMessagesSignature {
			return nil, errWaiting
		}
		if len(segments) == bridge.MaxBatchRanges {
			return nil, errWaiting
		}
		root, part, err := round.buildSegment(ctx, members[i:end])
		if err != nil {
			return nil, err
		}
		segments = append(segments, bridge.Segment{Root: root, Range: part})
		i = end
	}
	return bridge.EncodeBatch(segments)
}

func (round *scanRound) segmentCalldata(ctx context.Context, members []batchMember) ([]byte, error) {
	leaves := make([]common.Hash, len(members))
	raws := make([][]byte, len(members))
	for i, m := range members {
		raws[i], leaves[i] = m.raw, m.leaf
	}
	return round.calldata(ctx, members[0].candidate, raws, leaves)
}

func (round *scanRound) buildSegment(ctx context.Context, members []batchMember) (bridge.RootInput, bridge.MessageRange, error) {
	var root bridge.RootInput
	var part bridge.MessageRange
	part.StartNonce = members[0].item.Nonce
	leaves := make([]common.Hash, len(members))
	for i, m := range members {
		part.Envelopes = append(part.Envelopes, m.raw)
		leaves[i] = m.leaf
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

func (round *scanRound) submitBatch(ctx, check context.Context, members []batchMember, data []byte, marks []scheduler.Reservation) (bool, error) {
	// Resume with the exact reservation, including any spending wait.
	ids := round.pending.Intent.Messages
	if marks == nil {
		ids = make([]common.Hash, len(members))
		marks = make([]scheduler.Reservation, len(members))
		for i, m := range members {
			ids[i] = m.id
			marks[i] = scheduler.Reservation{Domain: m.root.SourceDomain, Due: m.item}
		}
	}
	intent := txmanager.Intent{Purpose: purpose, ProtocolVersion: round.cfg.ProtocolVersion, Authorization: round.permission.Authorization, Messages: ids}
	tx, err := round.prepareExecution(ctx, check, members, data, intent)
	if err != nil {
		// Recovery moves the entire reservation together. A speculative
		// batch may still split, while a single new message must yield.
		if len(round.pending.Intent.Messages) != 0 || retryableIO(err) {
			return false, err
		}
		if errors.Is(err, txmanager.ErrFeeCap) {
			return false, errors.Join(err, round.queue.DeferSpending(marks, round.retry, txmanager.Reason(err)))
		}
		if !errors.Is(err, errWaiting) && !errors.Is(err, txmanager.ErrBusy) {
			return false, err
		}
		if len(marks) == 1 {
			item := marks[0]
			_, _ = fmt.Fprintf(round.diagnostics, "source nonce=%d: %v\n", item.Due.Nonce, err)
			if errors.Is(err, txmanager.ErrBudget) {
				return false, round.queue.DeferSpending(marks, round.retry, txmanager.Reason(err))
			}
			return false, round.queue.Update(item.Domain, item.Due, &round.retry, nil, nil)
		}
		return false, nil
	}
	hash, err := round.submitReserved(ctx, marks, intent, tx)
	if hash != (common.Hash{}) {
		if len(marks) == 1 {
			_, _ = fmt.Fprintf(round.out, "source nonce=%d transaction nonce=%d tx=%s\n", marks[0].Due.Nonce, round.nonce, hash)
		} else {
			_, _ = fmt.Fprintf(round.out, "messages=%d transaction nonce=%d tx=%s\n", len(ids), round.nonce, hash)
		}
	}
	// A failed send can already have moved every reserved row.
	return err == nil && (len(marks) > 1 || hash != (common.Hash{})), err
}

func (round *scanRound) prepareExecution(ctx, check context.Context, members []batchMember, data []byte, intent txmanager.Intent) (*types.Transaction, error) {
	calldata := func() ([]byte, error) {
		if data != nil {
			return data, nil
		}
		return round.batchData(check, members)
	}
	tx, err := round.executionTx(ctx, round.manager, round.view, round.nonce, round.permission, calldata, intent.Messages, round.recovery == txmanager.Replace)
	if err != nil {
		return nil, err
	}
	// Check before per-message reserve reads. Never trim a frozen intent.
	if len(members) > 1 && len(round.pending.Intent.Messages) == 0 {
		if err := checkBatchBytes(tx, round.permission.MaxCalldataBytes); err != nil {
			return nil, err
		}
	}
	// A frozen single message can use any of the three dispatcher methods.
	call := scheduler.Prepared{To: round.cfg.Dispatcher, Data: tx.Data()}
	messages, err := round.decodeCall(members[0].source, call)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(intent.Messages, messageIDs(messages)) {
		return nil, errors.New("dispatcher messages differ from selected source")
	}
	round.indexedMessages, round.indexedData = messages, tx.Data()
	return round.authorizeExecution(check, round.view, round.permission, intent, tx)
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
		if err = verifyIndexedProposal(x, old); err != nil {
			return err
		}
	}
	return nil
}

func verifyIndexedProposal(x *indexer.Index, old scheduler.Reservation) error {
	raw, err := x.Envelope(old.Domain, old.Due.Nonce)
	if err != nil {
		return err
	}
	env, err := bridge.DecodeRecordedDelivery(old.Domain, old.Due.ProposedMessage, raw)
	if err != nil {
		return errors.Join(errQueueProposal, err)
	}
	if env.SourceNonce != old.Due.Nonce {
		return errQueueProposal
	}
	return nil
}

// Bind the selected queue rows to the nonce before an uncertain signing or broadcast response.
func (round *scanRound) submitReserved(ctx context.Context, marks []scheduler.Reservation, intent txmanager.Intent, tx *types.Transaction) (common.Hash, error) {
	revisit := round.now
	if marks[0].Due.TransactionNonce != nil {
		revisit = round.retry
	}
	if len(round.pending.Intent.Messages) == 0 {
		if err := round.verifyProposals(round.queue, round.index, round.nonce, marks, intent.Messages); err != nil {
			return common.Hash{}, err
		}
		for i := range marks {
			marks[i].Due.ProposedMessage = intent.Messages[i]
		}
	}
	if err := round.queue.Reserve(marks, revisit, round.nonce); err != nil {
		return common.Hash{}, err
	}
	hash, err := round.worker.submission(round.manager).Submit(ctx, round.view, intent, tx, round.recovery == txmanager.Replace)
	if err == nil {
		round.budgetBlock = ""
		round.submitted = true
	}
	failures := marks[0].Due.Failures
	if retryableIO(err) && !errors.Is(ctx.Err(), context.Canceled) {
		return common.Hash{}, round.queue.RetryBatch(round.nonce, round.ioRetryAt(failures))
	}
	if err == nil && (failures > 0 || marks[0].BlockedReason != "") {
		marks[0].BlockedReason, marks[0].BlockedAfter = "", 0
		for i := range marks {
			marks[i].Due.Failures = 0
		}
		err = round.queue.Reserve(marks, revisit, round.nonce)
	}
	return hash, err
}
