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

// ReplaySourceCursor checks native bundle availability ahead of installation.
// Its tentative Published changes never enter the node's observation cache.
type ReplaySourceCursor struct {
	view   *History
	source sourceState
}

// GenesisReplaySource starts a range that overlaps an imported snapshot.
func (n *History) GenesisReplaySource() ReplaySourceCursor {
	return ReplaySourceCursor{n, sourceState{parent: n.image.Anchor(), parentRoot: n.image.GenesisAnchorRoot()}}
}

// ReplaySourceAt opens the Published value of the installed range parent.
func (n *History) ReplaySourceAt(head protocol.Head) (ReplaySourceCursor, error) {
	if head == n.Records().GenesisHead() {
		return n.GenesisReplaySource(), nil
	}
	installed, err := n.Records().InstalledHeadAt(head.H)
	if err != nil || installed != head {
		return ReplaySourceCursor{}, errors.Join(err, errors.New("history download parent unavailable"))
	}
	root, err := n.PublicationRoot(head)
	if err != nil {
		return ReplaySourceCursor{}, err
	}
	parent, err := n.working(&n.installedState, nil).sourceAnchor(root)
	return ReplaySourceCursor{n, sourceState{parent: parent, parentRoot: root}}, err
}

// Next checks the archive proof without committing a record or deciding a
// safety halt. CL-only retries must open the same parent again.
func (c ReplaySourceCursor) Next(record *protocol.ReplayRecord, raw []byte) (ReplaySourceCursor, error) {
	work := c.view.working(&c.view.installedState, &replayCursor{source: c.view.publishedSource})
	conflict := func(*l1source.History) error { return l1source.ErrFinalityConflict }
	anchor, err := work.verifyArchiveSource(c.source, record.BuildContext().PublicationPlan, raw, conflict)
	if err != nil {
		return c, err
	}
	if _, next := record.Publication(c.source.parentRoot); next != c.source.parentRoot {
		c.source.parentRoot, c.source.parent = next, anchor
	}
	return c, nil
}

// Verify the proof at the archive cursor's parent while retaining the live
// view's Published and candidates for independent finality comparisons.
func (n *workingState) verifyArchiveSource(cursor sourceState, plan common.Hash, raw []byte, halt func(*l1source.History) error) (l1source.Anchor, error) {
	if plan == cursor.parentRoot {
		if len(raw) != 0 {
			return l1source.Anchor{}, errors.New("unexpected archive source for inherited publication plan")
		}
		return cursor.parent, nil
	}
	if n.halted {
		return l1source.Anchor{}, consensus.ErrSafetyHalt
	}
	if len(raw) == 0 {
		return l1source.Anchor{}, storage.ErrPublishedSourceMissing
	}
	var history l1source.History
	if err := json.Unmarshal(raw, &history); err != nil {
		return l1source.Anchor{}, err
	}
	anchor, err := n.replaySuccessor(cursor.parent, &history)
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return l1source.Anchor{}, halt(&history)
	}
	if err != nil {
		return l1source.Anchor{}, err
	}
	return n.image.ResolveOrigin(anchor, plan)
}

func (n *workingState) prepareReplaySource(raw []byte, target common.Hash, halt func(*l1source.History) error) error {
	if target == n.source.parentRoot {
		if len(raw) != 0 {
			return errors.New("unexpected history witness for inherited plan")
		}
		return nil
	}
	if len(raw) == 0 {
		return fmt.Errorf("native UPDATE history not found: %w", storage.ErrPublishedSourceMissing)
	}
	var h l1source.History
	if err := json.Unmarshal(raw, &h); err != nil {
		return err
	}
	source, err := n.verifySourceHistory(&h, target, halt)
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
					return errors.Join(err, halt(proof))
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

// ReplaySigned installs a record by executing it once against the local parent.
// A non-nil matches function binds the decoded header to the network request
// before the record can advance the head or serve as conflict evidence.
func (n *Node) ReplaySigned(ctx context.Context, b storage.SignedReplay, matches func(protocol.ResultHeader) bool, signer *rolesigner.Signer, observed *protocol.PublicAuction, retainReceipt func(protocol.SignedHeader) error) (protocol.SignedHeader, error) {
	if n.halted {
		return protocol.SignedHeader{}, consensus.ErrSafetyHalt
	}
	r, err := protocol.DecodeRecord(b.Record)
	if err != nil {
		return protocol.SignedHeader{}, errors.Join(ErrInvalidSignedReplay, err)
	}
	if matches != nil && !matches(r.Header) {
		return protocol.SignedHeader{}, ErrInvalidSignedReplay
	}
	signed := protocol.SignedHeader{Header: r.Header, Signature: r.Signature}
	if r.Header.Height <= n.head.H {
		err := n.checkInstalledRecord(b.Record, r)
		if err == nil && retainReceipt != nil && r.Header.Height == n.head.H {
			err = retainReceipt(signed)
		}
		return signed, err
	}
	if r.Header.Height != n.head.H+1 {
		return signed, errors.New("nonconsecutive history")
	}
	if err := n.working().prepareReplaySource(b.Source, r.BuildContext().PublicationPlan, n.haltSource); err != nil {
		return signed, err
	}
	defer func() { n.replaySource = nil }()
	return signed, n.importRecord(ctx, b.Record, r, func(verified *protocol.Record, _ protocol.Head) error {
		if err := n.checkReplayAuction(verified, signer, observed); err != nil {
			return err
		}
		if retainReceipt != nil {
			return retainReceipt(signed)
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
	r, err := protocol.DecodeRecord(b.Record)
	if err != nil {
		return protocol.SignedHeader{}, err
	}
	signed := protocol.SignedHeader{Header: r.Header, Signature: r.Signature}
	if r.Header.Height <= n.head.H {
		return signed, n.importRecord(ctx, b.Record, r, nil)
	}
	if r.Header.Height != n.head.H+1 {
		return signed, errors.New("nonconsecutive history")
	}
	return signed, n.replayNext(ctx, b, r, signer, observed)
}

func (n *Node) replayNext(ctx context.Context, b storage.ReplayBundle, r *protocol.Record, signer *rolesigner.Signer, observed *protocol.PublicAuction) error {
	if err := n.working().prepareReplaySource(b.Source, r.BuildContext().PublicationPlan, n.haltSource); err != nil {
		return err
	}
	defer func() { n.replaySource = nil }()
	verifyCtx, end := telemetry.Start(ctx, "sync", "replay_verify")
	expected, err := n.verifyAuctionWitness(verifyCtx, r, b.Witness, signer, observed)
	end(telemetry.Result(err))
	if err != nil {
		return err
	}
	return n.importRecord(ctx, b.Record, r, matchReplayHead(expected))
}

func matchReplayHead(expected protocol.Head) func(*protocol.Record, protocol.Head) error {
	return func(_ *protocol.Record, actual protocol.Head) error {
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
		r, err := protocol.DecodeRecord(b.Record)
		if err != nil {
			return fmt.Errorf("record at %d: %w", h, err)
		}
		if r.Header.Height != h {
			return fmt.Errorf("archive returned height %d for %d", r.Header.Height, h)
		}
		var want common.Hash
		if installedID != nil {
			want, err = installedID(protocol.SignedHeader{Header: r.Header, Signature: r.Signature})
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
func (n *History) nativeSource(r *protocol.ReplayRecord) ([]byte, error) {
	build := r.BuildContext()
	parent, err := n.PublicationRoot(build.Parent)
	if err != nil {
		return nil, err
	}
	ref, raw, err := storage.ReadReferencedSource(n.cl, r.Header.Height)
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
		return nil, fmt.Errorf("missing UPDATE history at H%d: %w", r.Header.Height, storage.ErrPublishedSourceMissing)
	}
	return raw, nil
}

// HasNativeSource includes INHERIT, whose transport needs no History.
func (n *History) HasNativeSource(h uint64) (bool, error) {
	r, err := n.Records().InstalledReplay(h)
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
	r, digest, err := storage.LoadReplay(n.cl, h)
	if err != nil {
		return b, err
	}
	signed, err := storage.LoadSignedRecord(n.cl, r, digest)
	if err == nil {
		b.Record, err = protocol.MarshalSSZ(signed)
		if err != nil {
			return storage.SignedReplay{}, err
		}
	} else if requireSigned || !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		return b, err
	}
	b.Source, err = n.nativeSource(r)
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

// ExportReplayPart reads only the base record/source or one bounded Witness segment.
// part zero selects the base; segments are numbered from one on the wire.
func (n *Node) ExportReplayPart(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
	var b storage.ReplayBundle
	var index storage.WitnessIndex
	if h == 0 || h > n.head.H {
		return b, index, errors.New("height outside installed history")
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
func (n *History) TransitionWitness(ctx context.Context, record *protocol.ReplayRecord) (TransitionWitness, error) {
	if err := ctx.Err(); err != nil {
		return TransitionWitness{}, err
	}
	h := record.Header.Height
	local, err := n.Records().InstalledReplay(h)
	if err != nil {
		return TransitionWitness{}, fmt.Errorf("replay at H%d: %w", h, err)
	}
	if !local.EqualInputs(record) {
		return TransitionWitness{}, fmt.Errorf("replay at H%d differs from installed history", h)
	}
	return n.openTransition(ctx, &local)
}

// WriteTransition streams one conditional STF input. The decision in
// Replay selects the execution opening. An inherited EL head never supplies
// requests for a CL-only decision. Signing material is intentionally absent.
func (n *History) WriteTransition(ctx context.Context, out io.Writer, record *protocol.ReplayRecord) error {
	material, err := n.TransitionWitness(ctx, record)
	if err != nil {
		return err
	}
	raw, err := protocol.MarshalSSZ(record)
	if err != nil {
		return err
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
		Replay, Witness, Header hexutil.Bytes
		Requests                []hexutil.Bytes
		BAL                     hexutil.Bytes   `json:",omitempty"`
		Source                  json.RawMessage `json:",omitempty"`
	}{raw, material.Witness, opening.Header, requests, bal, material.Source})
}

func (n *History) openTransition(ctx context.Context, record *protocol.ReplayRecord) (out TransitionWitness, err error) {
	h := record.Header.Height
	defer func() {
		if err != nil {
			out = TransitionWitness{}
			err = fmt.Errorf("transition at H%d: %w", h, err)
		}
	}()
	out.Head, err = n.Records().HeadAt(record.Header)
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
	decision := record.Decision()
	switch {
	case protocol.CommitResult(record.Header.Kind) == protocol.Normal:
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
	raw, err := n.Records().InstalledRecord(h)
	if err != nil {
		return Archive{}, err
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		return Archive{}, err
	}
	replay, err := r.ReplayInputs()
	if err != nil {
		return Archive{}, err
	}
	m, err := n.openTransition(ctx, &replay)
	if err != nil {
		return Archive{}, err
	}
	a := Archive{Record: raw, Witness: m.Witness, Source: m.Source, Head: m.Head, GenesisBlockID: n.image.Commitments.GenesisBlockID}
	if len(r.KeyRevealWitnesses) != 0 {
		a.KeyRevealWitnesses, err = protocol.MarshalSSZ(&r.KeyRevealWitnesses)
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
