package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

// Replay evidence stays scoped to verification and the WAL installation.
type replaySource struct {
	root    common.Hash
	anchor  l1source.Anchor
	history l1source.History
}

// A Validator build has attempt zero. An auction retry keeps its own
// attempt even when an earlier Open at the same height used different rules.
type replayPlan struct {
	protocol.BuildContext
	attempt uint64
}

func signedPlan(r protocol.SignedRecord) replayPlan {
	return replayPlan{r.BuildContext(), r.Attempt()}
}

func provenPlan(r *protocol.PublicReplay) replayPlan {
	return replayPlan{r.Body().BuildContext(), r.Body().Attempt()}
}

// Keep the published proof and the furthest verified candidate above it.
// A CL-only UPDATE authenticates an interval without changing Published.
// These belong to one replay branch and never enter a pruning checkpoint.
type tentativeSources struct {
	published, candidate *l1source.History
	intervals            *stagedInterval
}

// Range proofs can span many published UPDATEs. Keep only a locator per
// interval and reopen the staged proof if a delayed observation needs it.
type stagedInterval struct {
	parent l1source.Anchor
	read   func() ([]byte, error)
	prev   *stagedInterval
}

func (s *tentativeSources) index(parent l1source.Anchor, read func() ([]byte, error)) {
	s.intervals = &stagedInterval{parent, read, s.intervals}
}

// Only an authenticated endpoint older than the tentative Published anchor
// needs this lookup. Intervals are contiguous and newest first. At a shared
// boundary use the interval that authenticated the endpoint as its child.
func (s tentativeSources) olderConflict(auth l1source.Authority, child l1source.Anchor) (*l1source.History, error) {
	for interval := s.intervals; interval != nil; interval = interval.prev {
		if child.BeaconSlot <= interval.parent.BeaconSlot {
			continue
		}
		raw, err := interval.read()
		if err != nil {
			return nil, err
		}
		var prior l1source.History
		if err := json.Unmarshal(raw, &prior); err != nil {
			return nil, err
		}
		if _, err := prior.Successor(auth, interval.parent); err != nil {
			// Damage to a local staging row cannot establish a contradiction.
			return nil, errors.New("invalid staged finality interval: " + err.Error())
		}
		if _, err := prior.CheckEndpoint(child); errors.Is(err, l1source.ErrFinalityConflict) {
			return &prior, nil
		}
		break
	}
	return nil, nil
}

func (s *tentativeSources) advance(proof *l1source.History, published bool) {
	if proof == nil {
		return // INHERIT
	}
	slot := proof.FinalizedSlot()
	if published {
		s.published = proof
		if s.candidate != nil && s.candidate.FinalizedSlot() <= slot {
			s.candidate = nil
		}
	} else if s.candidate == nil || s.candidate.FinalizedSlot() < slot {
		s.candidate = proof
	}
}

// Match the exact tentative proof before comparing with the live view. The
// latter can acquire the same observation while the next reply is in flight.
func (s tentativeSources) successor(auth l1source.Authority, parent l1source.Anchor, incoming *l1source.History) (l1source.Anchor, *l1source.History, error) {
	child, err := incoming.Successor(auth, parent)
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return child, s.published, err
	}
	prior, checkErr := s.conflict(auth, parent, child, incoming, err)
	if checkErr != nil {
		return child, nil, checkErr
	}
	if prior != nil {
		return child, prior, l1source.ErrFinalityConflict
	}
	return child, nil, err
}

// Successor returns a nonzero endpoint only after authentication. A partial
// path can contradict a covered endpoint but cannot prove intermediate slots.
func (s tentativeSources) conflict(auth l1source.Authority, parent, child l1source.Anchor, incoming *l1source.History, successorErr error) (*l1source.History, error) {
	if s.intervals != nil && child.BeaconSlot < parent.BeaconSlot && child.BeaconSlot != 0 {
		return s.olderConflict(auth, child)
	}
	if s.candidate == nil || child.BeaconSlot <= parent.BeaconSlot {
		return nil, nil
	}
	var err error
	if successorErr == nil || errors.Is(successorErr, l1source.ErrNotSuccessor) {
		_, err = incoming.CompareInterval(s.candidate)
	} else {
		_, err = s.candidate.CheckEndpoint(child)
	}
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return s.candidate, nil
	}
	return nil, nil
}

type sourceHalt func(prior, incoming *l1source.History) error

// Verify the proof at the archive cursor's parent while retaining the live
// view's Published and candidates for independent finality comparisons.
func (n *workingState) verifyArchiveSource(cursor ArchiveCursor, parentRoot common.Hash, build replayPlan, raw []byte, halt sourceHalt) (l1source.Anchor, *l1source.History, error) {
	if build.PublicationPlan == parentRoot {
		if len(raw) != 0 {
			return l1source.Anchor{}, nil, errors.New("unexpected archive source for inherited publication plan")
		}
		return cursor.Published, nil, nil
	}
	anchor, proof, err := n.archiveSuccessor(cursor, raw, halt)
	if err != nil {
		return l1source.Anchor{}, nil, err
	}
	anchor, err = n.resolveReplayOrigin(anchor, build)
	return anchor, proof, err
}

// ConfirmArchiveConflict rechecks the observation under the coordinator. The
// caller supplies the authenticated L1 parent from the download cursor. No L2
// transition or publication is authorized, even if the observation now agrees.
func (n *Node) ConfirmArchiveConflict(parent ArchiveCursor, raw []byte) error {
	_, _, err := n.working().archiveSuccessor(parent, raw, n.HaltL1Source)
	if err == nil {
		return errors.New("archive finality conflict not confirmed")
	}
	return err
}

func (n *workingState) archiveSuccessor(cursor ArchiveCursor, raw []byte, halt sourceHalt) (l1source.Anchor, *l1source.History, error) {
	if n.halted {
		return l1source.Anchor{}, nil, consensus.ErrSafetyHalt
	}
	if len(raw) == 0 {
		return l1source.Anchor{}, nil, storage.ErrPublishedSourceMissing
	}
	var history l1source.History
	if err := json.Unmarshal(raw, &history); err != nil {
		return l1source.Anchor{}, nil, err
	}
	anchor, prior, err := n.replaySuccessor(cursor.Published, &history, cursor.sources)
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return l1source.Anchor{}, nil, halt(prior, &history)
	}
	return anchor, &history, err
}

func (n *workingState) prepareReplaySource(raw []byte, build replayPlan, halt sourceHalt) error {
	target := build.PublicationPlan
	if target == n.source.parentRoot {
		if len(raw) != 0 {
			return errors.New("unexpected history witness for inherited plan")
		}
		return n.image.Schedule.CheckProduction(build.BuildContext, build.attempt)
	}
	if len(raw) == 0 {
		return fmt.Errorf("native UPDATE history not found: %w", storage.ErrPublishedSourceMissing)
	}
	var h l1source.History
	if err := json.Unmarshal(raw, &h); err != nil {
		return err
	}
	source, err := n.verifySourceHistory(&h, &build, halt)
	if err != nil {
		return err
	}
	if source.beaconOnly || source.root != target {
		return errors.New("replay source differs from signed publication plan")
	}
	if n.l1Archive != nil {
		if err := n.l1Archive.CheckReplayWitness(n.source.parent, n.source.parentRoot, source.root, &h); err != nil {
			if errors.Is(err, l1source.ErrFinalityConflict) {
				proof, readErr := n.l1Archive.Conflict()
				if proof != nil {
					return errors.Join(err, halt(nil, proof))
				}
				return errors.Join(err, readErr)
			}
			return err
		}
	}
	n.replaySource = &replaySource{source.root, source.anchor, h}
	return nil
}

var ErrInvalidSignedReplay = errors.New("invalid signed replay record")

// ImportPublishedRecord binds a new signed archive row to its published
// height. Check for equivocation even when delivery or History is missing.
func (n *Node) ImportPublishedRecord(ctx context.Context, raw []byte, expected protocol.PublicReplay, readHistory func() (*l1source.History, error)) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	r, err := protocol.DecodeSignedRecord(raw)
	if err != nil {
		return err
	}
	if r.Header().Height != n.head.H+1 || r.Header().Height != expected.Header().Height {
		return errors.New("signed record differs from published replay inputs")
	}
	raw, r, err = n.selectNextRecord(raw, r)
	if err != nil {
		return err
	}
	r, err = r.Open()
	input := r.Native().Public()
	if err != nil {
		return err
	}
	if !input.Equal(expected) {
		return errors.New("signed record differs from published replay inputs")
	}
	src, err := readHistory()
	if err != nil {
		return err
	}
	if err := n.StageReplayHistory(src, &input); err != nil {
		return err
	}
	return n.importRecord(ctx, raw, r, nil)
}

// ReplaySigned installs a record by executing it once against the local parent.
// A non-nil matches function binds the decoded header to the network request
// before the record can advance the head or serve as conflict evidence.
func (n *Node) ReplaySigned(ctx context.Context, b storage.SignedReplay, matches func(protocol.ResultHeader) bool, signer *rolesigner.Signer, observed *protocol.PublicAuction, retainReceipt func(protocol.SignedHeader) error) (protocol.SignedHeader, error) {
	if n.halted {
		return protocol.SignedHeader{}, consensus.ErrSafetyHalt
	}
	r, err := protocol.DecodeSignedRecord(b.Record)
	if err != nil {
		return protocol.SignedHeader{}, errors.Join(ErrInvalidSignedReplay, err)
	}
	if matches != nil && !matches(r.Header()) {
		return protocol.SignedHeader{}, ErrInvalidSignedReplay
	}
	signed := r.SignedHeader()
	if r.Header().Height <= n.head.H {
		_, _, err := n.checkInstalledRecord(b.Record, r)
		if err == nil && retainReceipt != nil && r.Header().Height == n.head.H {
			err = retainReceipt(signed.Clone())
		}
		return signed, err
	}
	if r.Header().Height != n.head.H+1 {
		return signed, errors.New("nonconsecutive history")
	}
	b.Record, r, err = n.selectNextRecord(b.Record, r)
	if err != nil {
		return signed, err
	}
	if err := n.working().prepareReplaySource(b.Source, signedPlan(r), n.HaltL1Source); err != nil {
		return signed, err
	}
	defer func() { n.replaySource = nil }()
	return signed, n.importRecord(ctx, b.Record, r, func(verified protocol.SignedRecord, _ protocol.Head) error {
		if err := n.checkReplayAuction(verified, signer, observed); err != nil {
			return err
		}
		if retainReceipt != nil {
			return retainReceipt(signed.Clone())
		}
		return nil
	})
}

// ReplayBundle checks already installed records for signed conflicts and
// independently verifies the witness before installing a consecutive successor.
func (n *Node) ReplayBundle(ctx context.Context, b storage.ReplayBundle, signer *rolesigner.Signer, observed *protocol.PublicAuction) (protocol.SignedHeader, error) {
	if n.halted {
		return protocol.SignedHeader{}, consensus.ErrSafetyHalt
	}
	r, err := protocol.DecodeSignedRecord(b.Record)
	if err != nil {
		return protocol.SignedHeader{}, err
	}
	signed := r.SignedHeader()
	if r.Header().Height <= n.head.H {
		_, _, err = n.checkInstalledRecord(b.Record, r)
		return signed, err
	}
	if r.Header().Height != n.head.H+1 {
		return signed, errors.New("nonconsecutive history")
	}
	return signed, n.replayNext(ctx, b, r, signer, observed)
}

func (n *Node) replayNext(ctx context.Context, b storage.ReplayBundle, r protocol.SignedRecord, signer *rolesigner.Signer, observed *protocol.PublicAuction) error {
	var err error
	b.Record, r, err = n.selectNextRecord(b.Record, r)
	if err != nil {
		return err
	}
	if err := n.working().prepareReplaySource(b.Source, signedPlan(r), n.HaltL1Source); err != nil {
		return err
	}
	defer func() { n.replaySource = nil }()
	verifyCtx, end := telemetry.Start(ctx, "sync", "replay_verify")
	expected, err := n.verifyAuctionWitness(verifyCtx, &r, b.Witness, signer, observed)
	end(telemetry.Result(err))
	if err != nil {
		return err
	}
	return n.importRecord(ctx, b.Record, r, matchReplayHead(expected))
}

func matchReplayHead(expected protocol.Head) func(protocol.SignedRecord, protocol.Head) error {
	return func(_ protocol.SignedRecord, actual protocol.Head) error {
		if actual != expected {
			return errors.New("independent replay differs")
		}
		return nil
	}
}

// ReplayDirectory resumes at the installed head and binds each file to its height.
func (n *Node) ReplayDirectory(ctx context.Context, dir string, count uint64, signer *rolesigner.Signer) error {
	disk, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = disk.Close() }()
	return n.ReplayArchive(ctx, count, signer, func(h uint64) (storage.ReplayBundle, error) {
		return storage.ReadReplayBundle(disk, h)
	}, nil)
}

// ReplayArchive verifies each numbered successor from a single source. During
// prune verification, installedID authenticates its signed header against the
// original node and returns the committed ID before the witness is consumed.
func (n *Node) ReplayArchive(ctx context.Context, through uint64, signer *rolesigner.Signer, load func(uint64) (storage.ReplayBundle, error), installedID func(protocol.SignedHeader) (common.Hash, error)) error {
	for n.head.H < through {
		if n.halted {
			return consensus.ErrSafetyHalt
		}
		h := n.head.H + 1
		b, err := load(h)
		if err != nil {
			return err
		}
		r, err := protocol.DecodeSignedRecord(b.Record)
		if err != nil {
			return fmt.Errorf("record at %d: %w", h, err)
		}
		if r.Header().Height != h {
			return fmt.Errorf("archive returned height %d for %d", r.Header().Height, h)
		}
		var want common.Hash
		if installedID != nil {
			want, err = installedID(r.SignedHeader())
			if err != nil {
				return err
			}
		}
		if err = n.replayNext(ctx, b, r, signer, nil); err != nil {
			return fmt.Errorf("replay height %d: %w", h, err)
		}
		if installedID != nil && n.head.BlockID != want {
			return fmt.Errorf("archive differs at height %d", h)
		}
	}
	return nil
}

// nativeSource resolves exactly this installed record's UPDATE. A proof of
// finality or a cached preimage cannot replace the native transport object.
func (n *History) nativeSource(r *protocol.PublicReplay) ([]byte, error) {
	build := r.Body().BuildContext()
	parent, err := n.PublicationRoot(build.Parent)
	if err != nil {
		return nil, err
	}
	return n.nativeSourceAt(r, parent)
}

func (n *History) nativeSourceAt(r *protocol.PublicReplay, parent common.Hash) ([]byte, error) {
	build := r.Body().BuildContext()
	ref, raw, err := storage.ReadReferencedSource(n.cl, r.Header().Height)
	if err != nil {
		return nil, err
	}
	if update, _ := r.Publication(parent); !update {
		if ref != nil {
			return nil, errors.New("unexpected INHERIT history")
		}
		return nil, nil
	}
	if !bytes.Equal(ref, storage.ReplaySourceKey(parent, build.PublicationPlan)) {
		return nil, fmt.Errorf("missing UPDATE history at H%d: %w", r.Header().Height, storage.ErrPublishedSourceMissing)
	}
	return raw, nil
}

// HasNativeSource includes INHERIT, whose transport needs no History.
func (n *History) HasNativeSource(h uint64) (bool, error) {
	r, err := n.Records().InstalledPublicReplay(h)
	if err != nil {
		return false, err
	}
	_, err = n.nativeSource(&r)
	if errors.Is(err, storage.ErrPublishedSourceMissing) {
		return false, nil
	}
	return err == nil, err
}

func (n *History) replayMaterial(h uint64, requireSigned bool) (storage.SignedReplay, error) {
	var b storage.SignedReplay
	if h == 0 || h > n.head.H || h <= n.Records().HistoryBaseHeight() {
		return b, errors.New("height outside installed history")
	}
	row, err := n.Records().InstalledReplay(h)
	if err != nil {
		return b, err
	}
	b.Record, _, err = storage.EncodeSignedRecord(n.cl, row)
	if err != nil && (requireSigned || !errors.Is(err, storage.ErrSignedRecordUnavailable)) {
		return storage.SignedReplay{}, err
	}
	b.Source, err = n.nativeSource(new(row.Public()))
	if err != nil {
		return storage.SignedReplay{}, err
	}
	return b, nil
}

func (n *Node) ExportSignedReplay(h uint64) (storage.SignedReplay, error) {
	return n.replayMaterial(h, true)
}

func (n *History) ExportBundle(h uint64) (storage.ReplayBundle, error) {
	signed, err := n.replayMaterial(h, true)
	if err != nil {
		return storage.ReplayBundle{}, err
	}
	witness, err := storage.ReadWitness(context.Background(), n.cl, h)
	if err != nil {
		return storage.ReplayBundle{}, err
	}
	return storage.ReplayBundle{Record: signed.Record, Witness: witness, Source: signed.Source}, nil
}

// MissingCandidateWitness distinguishes a local proof of the public transition
// from the witness needed to check a separately obtained native record.
// SSZ and transaction-count faults require no private execution or reveal reads.
func (n *History) MissingCandidateWitness(h uint64) (bool, error) {
	missing, err := n.cl.Has(storage.MissingCandidateKey(h))
	if err != nil || !missing {
		return false, err
	}
	record, err := n.Records().InstalledPublicReplay(h)
	if err != nil {
		return false, err
	}
	return needsCandidateWitness(&record), nil
}

func needsCandidateWitness(r *protocol.PublicReplay) bool {
	p := r.Body().Decision().Predicate
	return r.Kind() == protocol.InvalidPayload && p != protocol.InvalidCandidateSSZPredicate && p != protocol.InvalidTransactionCountPredicate
}

// ExportReplayPart reads only the base record/source or one bounded Witness segment.
// part zero selects the base; segments are numbered from one on the wire.
func (n *Node) ExportReplayPart(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
	var b storage.ReplayBundle
	var index storage.WitnessIndex
	if h == 0 || h > n.head.H {
		return b, index, errors.New("height outside installed history")
	}
	if missing, err := n.MissingCandidateWitness(h); err != nil {
		return b, index, err
	} else if missing {
		return b, index, protocol.ErrMissingCandidate
	}
	index, err := storage.ReadWitnessIndex(n.cl, h)
	if err != nil {
		return b, index, err
	}
	if part != 0 {
		size, err := index.SizeAt(part - 1)
		if err != nil {
			return b, index, err
		}
		b.Witness, err = storage.ReadWitnessPart(n.cl, h, part-1)
		if err == nil && uint64(len(b.Witness)) != size {
			err = errors.New("incomplete stored witness")
		}
		return b, index, err
	}
	material, err := n.replayMaterial(h, false)
	if err != nil {
		return b, index, err
	}
	b.Record, b.Source = material.Record, material.Source
	if index.Length == 0 {
		b.Witness, err = storage.ReadWitness(context.Background(), n.cl, h)
		if err != nil || len(b.Witness) <= storage.WitnessSegmentBytes {
			return b, index, err
		}
		// An installed archive can predate segmented storage. Index its immutable
		// existing bytes once so subsequent chunk requests read only one row.
		rows := n.cl.NewBatch()
		if err = storage.PutWitness(rows, h, b.Witness); err != nil {
			return b, index, err
		}
		if err = rows.Write(); err != nil {
			return b, index, err
		}
		index, err = storage.ReadWitnessIndex(n.cl, h)
		b.Witness = nil
		return b, index, err
	}
	return b, index, nil
}

// TransitionWitness is independent of the detached signing archive.
// An inherited execution head does not imply a second execution at this H.
type TransitionWitness struct {
	Head            protocol.Head
	Witness, Source []byte
	Opening         ExecutionOpening
}

// A nil opening denotes a CL-only height without a candidate execution.
type ExecutionOpening interface{ executionOpening() }
type NormalOpening struct {
	consensus.CandidateOpening
	BAL []byte
}
type PenaltyOpening consensus.CandidateOpening

func (NormalOpening) executionOpening()  {}
func (PenaltyOpening) executionOpening() {}

// TransitionWitness opens a single installed record, including the source
// actually considered by the attempt, even for a rejected UPDATE.
func (n *History) TransitionWitness(ctx context.Context, record *protocol.PublicReplay) (TransitionWitness, error) {
	if err := ctx.Err(); err != nil {
		return TransitionWitness{}, err
	}
	h := record.Header().Height
	row, err := n.Records().InstalledReplay(h)
	if err != nil {
		return TransitionWitness{}, fmt.Errorf("replay at H%d: %w", h, err)
	}
	local := row.Public()
	if !local.Equal(*record) {
		return TransitionWitness{}, fmt.Errorf("replay at H%d differs from installed history", h)
	}
	if _, ok := row.Native(); !ok && needsCandidateWitness(&local) {
		return TransitionWitness{}, fmt.Errorf("transition at H%d: penalty candidate: %w", h, protocol.ErrMissingCandidate)
	}
	return n.openTransition(ctx, &local)
}

// WriteTransition streams one conditional STF input. The decision in
// Replay selects the execution opening. An inherited EL head never supplies
// requests for a CL-only decision. Signing material is intentionally absent.
func (n *History) WriteTransition(ctx context.Context, out io.Writer, record *protocol.NativeReplay) error {
	material, err := n.TransitionWitness(ctx, new(record.Public()))
	if err != nil {
		return err
	}

	raw, err := record.Public().MarshalSSZ()
	if err != nil {
		return err
	}
	var original []byte
	if protocol.CommitResult(record.Public().Header().Kind) == protocol.InvalidPayload {
		original = record.AppendOriginal(nil)
	}
	var opening consensus.CandidateOpening
	var bal hexutil.Bytes
	switch o := material.Opening.(type) {
	case NormalOpening:
		opening, bal = o.CandidateOpening, o.BAL
	case PenaltyOpening:
		opening = consensus.CandidateOpening(o)
	}
	requests := make([]hexutil.Bytes, len(opening.Requests))
	for i, b := range opening.Requests {
		requests[i] = b
	}
	return json.NewEncoder(out).Encode(struct {
		InvalidCandidate        hexutil.Bytes `json:",omitempty"`
		Replay, Witness, Header hexutil.Bytes
		Requests                []hexutil.Bytes
		BAL                     hexutil.Bytes   `json:",omitempty"`
		Source                  json.RawMessage `json:",omitempty"`
	}{original, raw, material.Witness, opening.Header, requests, bal, material.Source})
}

func (n *History) openTransition(ctx context.Context, record *protocol.PublicReplay) (out TransitionWitness, err error) {
	h := record.Header().Height
	defer func() {
		if err != nil {
			out = TransitionWitness{}
			err = fmt.Errorf("transition at H%d: %w", h, err)
		}
	}()
	out.Head, err = n.Records().HeadAt(record.Header())
	if err != nil {
		return out, err
	}
	out.Witness, err = storage.ReadWitness(ctx, n.cl, h)
	if err != nil {
		return out, fmt.Errorf("witness: %w", err)
	}
	out.Source, err = n.nativeSource(record)
	if err != nil {
		return out, fmt.Errorf("source: %w", err)
	}
	decision := record.Body().Decision()
	switch {
	case protocol.CommitResult(record.Header().Kind) == protocol.Normal:
		db := storage.NewExecution(n.el, n.cl)
		var opening NormalOpening
		opening.Header, opening.BAL, err = db.ReplayMaterial(out.Head.ExecutionHash, out.Head.E, n.head.E)
		if err != nil {
			return out, err
		}
		opening.Requests, err = db.Requests(out.Head.ExecutionHash, n.head.E)
		if err != nil {
			return out, fmt.Errorf("requests: %w", err)
		}
		if err := checkRequestOpening(opening.CandidateOpening); err != nil {
			return out, err
		}
		out.Opening = opening
	case decision.Predicate == consensus.InvalidExecutionHash || decision.Predicate == consensus.InvalidExecutionBlockSize:
		raw, err := n.cl.Get(storage.CandidateKey(h))
		if err != nil {
			return out, fmt.Errorf("penalty candidate: %w", err)
		}
		var opening PenaltyOpening
		if err := rlp.DecodeBytes(raw, &opening); err != nil {
			return out, err
		}
		if err := checkRequestOpening(consensus.CandidateOpening(opening)); err != nil {
			return out, err
		}
		out.Opening = opening
	}
	return out, nil
}

func checkRequestOpening(opening consensus.CandidateOpening) error {
	var h types.Header
	if err := rlp.DecodeBytes(opening.Header, &h); err != nil {
		return err
	}
	if h.RequestsHash == nil || *h.RequestsHash != types.CalcRequestsHash(opening.Requests) {
		return errors.New("execution requests differ from header")
	}
	return nil
}

// Archive includes the execution material used by independent clients.
type Archive struct {
	Candidate *consensus.CandidateOpening `json:",omitempty"`
	storage.ReplayBundle
	Header, BAL        []byte
	Requests           [][]byte
	Head               protocol.Head
	GenesisBlockID     common.Hash
	KeyRevealWitnesses []byte `json:",omitempty"`
}

// ExportArchive uses only the published CL and EL stores, which survive state rotation.
func (n *History) ExportArchive(ctx context.Context, h uint64) (Archive, error) {
	if err := ctx.Err(); err != nil {
		return Archive{}, err
	}
	row, err := n.Records().InstalledReplay(h)
	if err != nil {
		return Archive{}, err
	}
	raw, reveals, err := storage.EncodeSignedRecord(n.cl, row)
	if err != nil {
		return Archive{}, err
	}
	replay := row.Public()
	m, err := n.openTransition(ctx, &replay)
	if err != nil {
		return Archive{}, err
	}
	a := Archive{Record: raw, Witness: m.Witness, Source: m.Source, Head: m.Head, GenesisBlockID: n.image.Commitments.GenesisBlockID}
	if len(reveals) != 0 {
		a.KeyRevealWitnesses, err = protocol.MarshalSSZ(&reveals)
		if err != nil {
			return Archive{}, err
		}
	}
	switch opening := m.Opening.(type) {
	case NormalOpening:
		a.Header, a.Requests, a.BAL = opening.Header, opening.Requests, opening.BAL
	case PenaltyOpening:
		a.Candidate = new(consensus.CandidateOpening(opening))
	}
	return a, nil
}

// CheckSignedOverlap binds the archive request before accepting conflict
// evidence. Read the optional witness only for an installed public-only
// penalty and reuse the delivery already checked against its projection.
func (n *Node) CheckSignedOverlap(ctx context.Context, h uint64, raw []byte, expected *protocol.PublicReplay, readHistory func() (*l1source.History, error), readWitness func() ([]byte, error)) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	input, err := protocol.DecodeSignedRecord(raw)
	if err != nil {
		return err
	}
	if input.Header().Height != h {
		return fmt.Errorf("signed record differs from published replay inputs: archive returned height %d for %d", input.Header().Height, h)
	}
	row, opened, err := n.checkInstalledRecord(raw, input)
	if err != nil {
		return err
	}
	p := row.Public()
	if expected != nil && !p.Equal(*expected) {
		return errors.New("signed record differs from published replay inputs")
	}
	src, err := readHistory()
	if err != nil {
		return err
	}
	if _, ok := row.Native(); ok || p.Kind() != protocol.InvalidPayload {
		return n.ObserveReplayHistory(&p, src)
	}
	witness, err := readWitness()
	if err != nil {
		return err
	}
	bundle := storage.ReplayBundle{Witness: witness}
	if src != nil {
		bundle.Source, err = json.Marshal(src)
		if err != nil {
			return err
		}
	}
	_, err = n.verifyInstalledPenalty(ctx, row, opened, bundle)
	return err
}

// Rejudge an opened penalty against its historical parent. This does not
// install a replacement, alter coverage or restore signing privileges.
func (n *Node) verifyInstalledPenalty(ctx context.Context, installed storage.ReplayRow, r protocol.SignedRecord, b storage.ReplayBundle) (*consensus.CandidateOpening, error) {
	h := installed.Public().Header().Height
	view := n.History()
	work, err := view.replayedNode(ctx, h-1)
	if err != nil {
		return nil, err
	}
	if b.Source == nil {
		// The verified parent already includes its Published root, even across
		// consensus-only heights. Still require the installed native History.
		if work.head != r.BuildContext().Parent {
			return nil, errors.New("penalty differs from replayed parent")
		}
		b.Source, err = view.nativeSourceAt(new(installed.Public()), work.source.parentRoot)
		if err != nil {
			return nil, err
		}
	}
	var next protocol.Head
	var opening *consensus.CandidateOpening
	if b.Witness == nil {
		// A signed Batch can omit the execution witness. Execute on the
		// historical ledger, but compare finality against the full live view.
		anchor, _, err := view.archiveVerifier().verifyArchiveSource(work.archiveCursor(), work.source.parentRoot, signedPlan(r), b.Source, n.HaltL1Source)
		if err != nil {
			return nil, err
		}
		round := work.verificationRound()
		round.Planned = func(common.Hash) (l1source.Anchor, error) { return anchor, nil }
		result, _, err := round.VerifyMaterial(ctx, r)
		if err != nil {
			return nil, err
		}
		next = result.Head
		if candidate := result.Execution.Opening(); candidate != nil {
			opening, err = consensus.NewCandidateOpening(candidate)
			if err != nil {
				return nil, err
			}
		}
	} else {
		cursor, candidate, err := view.AdvanceArchiveCursor(ctx, work.archiveCursor(), r, b, nil, n.HaltL1Source)
		if err != nil {
			return nil, err
		}
		next, opening = cursor.Head, candidate
	}
	head, err := view.Records().InstalledHeadAt(h)
	if err != nil || next != head {
		return nil, errors.Join(err, errors.New("penalty differs from installed head"))
	}
	return opening, nil
}

// RestoreCandidate verifies a signed invalid decision and its isolated witness
// against the installed parent. It restores no signing or finality authority.
func (n *Node) RestoreCandidate(ctx context.Context, h uint64, b storage.ReplayBundle) error {
	if len(b.Witness) == 0 {
		return errors.New("missing native penalty witness")
	}
	b.Source = nil // Candidate repair requires the installed native History.
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	installed, err := n.Records().InstalledReplay(h)
	if err != nil {
		return err
	}
	r, err := protocol.DecodeSignedRecord(b.Record)
	if err != nil {
		return err
	}
	r, err = r.Open()
	full := r.Native()
	if err != nil || full.Public().Kind() != protocol.InvalidPayload || !installed.Public().Equal(full.Public()) {
		return errors.Join(err, errors.New("signed penalty differs from installed replay"))
	}
	opening, err := n.verifyInstalledPenalty(ctx, installed, r, b)
	if err != nil {
		return err
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	if err = storage.ReplaceWitness(rows, h, b.Witness); err != nil {
		return err
	}
	if opening != nil {
		raw, err := rlp.EncodeToBytes(opening)
		if err != nil {
			return err
		}
		if err = rows.Put(storage.CandidateKey(h), raw); err != nil {
			return err
		}
	}
	if err = rows.Put(storage.InvalidCandidateKey(h), full.AppendOriginal(nil)); err != nil {
		return err
	}
	if err = rows.Delete(storage.MissingCandidateKey(h)); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = rows.Write(); err != nil {
		return err
	}
	return n.cl.SyncKeyValue()
}
